package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/dnshost"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

type guardNodes map[string]control.NameserverView

func (g guardNodes) Nameserver(id string) control.NameserverView { return g[id] }

// TestNameserverRemovalGuard: decommissioning, revoking, draining or
// switching off a server that is an assigned nameserver needs
// ?confirm_nameserver=true; other servers and other changes pass.
func TestNameserverRemovalGuard(t *testing.T) {
	ctx := context.Background()
	a, st := testAuth(t, t.TempDir())
	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	mk := func(name string) apiv1.NodeIdentity {
		n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: name,
			Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
			Roles: []apiv1.Role{apiv1.RoleEdge}, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Version: "1.3.0", EnrolledAt: time.Now().UTC()}
		b, _ := json.Marshal(n)
		if err := st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Create(apiv1.ResourceNode, n.ID, b, store.Change{Actor: owner})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ns, other := mk("ns-a"), mk("edge-b")
	on := apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
		apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`), apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"ns1.example.net"`)}}
	views := guardNodes{ns.ID: {Report: &apiv1.NameserverReport{Features: []string{apiv1.FeatureNameserver}, Listening: true}, Conn: apiv1.ConnOnline}}
	svc := dnshost.New(auth.Static(st), dnshost.Options{Nodes: views,
		AgentSettings: func(*store.ReadTx) (map[string]apiv1.AgentSettings, error) {
			return map[string]apiv1.AgentSettings{ns.ID: on}, nil
		},
		AgentSettingsHistory: func(_ *store.ReadTx, id string) ([]apiv1.AgentSettings, error) {
			if id != ns.ID {
				return nil, nil
			}
			r1 := on
			r1.Revision = 1
			return []apiv1.AgentSettings{{Schema: apiv1.SchemaAgentSettings, Revision: 2, Values: map[string]json.RawMessage{
				apiv1.NodeKeyNameserverEnabled: json.RawMessage(`false`)}}, r1}, nil
		},
		Reach: func(*store.ReadTx) (map[string]apiv1.NodeReach, error) {
			return map[string]apiv1.NodeReach{ns.ID: {Schema: apiv1.SchemaNodeReach, Scope: apiv1.ReachScopeNode, ID: ns.ID,
				Addresses: []apiv1.ReachAddress{{Role: apiv1.ReachRoleDNS, Public: "203.0.113.1:53"}}}}, nil
		}})
	if _, err := svc.Create(ctx, owner, apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.com",
		Backend: apiv1.DNSBackendEridian, NameserverNodeIDs: []string{ns.ID}}); err != nil {
		t.Fatal(err)
	}
	reached := 0
	inner := Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) {
		for _, p := range []string{"POST /api/v1/nodes/{id}/decommission", "POST /api/v1/nodes/{id}/revoke", "POST /api/v1/nodes/{id}/delivery",
			"POST /api/v1/fleet/actions", "PUT /api/v1/nodes/{id}/agent-settings", "POST /api/v1/nodes/{id}/agent-settings/rollback",
			"POST /api/v1/settings/node/rollback"} {
			mux.Handle(p, a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached++
				w.WriteHeader(http.StatusNoContent)
			})))
		}
	})
	api := httptest.NewServer(svc.Guard(a, inner))
	defer api.Close()
	anon := &apiCall{t: t, base: api.URL}
	token, _ := a.EnsureBootstrapToken(ctx)
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	o := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	refused := func(method, path string, body any) {
		t.Helper()
		res := o.do(method, path, body, nil)
		res.expectErr(t, 422, apiv1.CodeFailedPrecondition)
		if !strings.Contains(res.body, "nameserver_assigned") || !strings.Contains(res.body, "example.com") {
			t.Errorf("details: %s", res.body)
		}
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		if res := o.do(method, path+sep+"confirm_nameserver=true", body, nil); res.status != 204 {
			t.Errorf("confirmed %s %s: %d %s", method, path, res.status, res.body)
		}
	}
	refused("POST", "/api/v1/nodes/"+ns.ID+"/decommission", map[string]string{"schema": "x"})
	refused("POST", "/api/v1/nodes/"+ns.ID+"/revoke", map[string]string{})
	refused("POST", "/api/v1/nodes/"+ns.ID+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryDraining})
	refused("POST", "/api/v1/fleet/actions", apiv1.FleetAction{Schema: apiv1.SchemaFleetAction, Action: apiv1.FleetDecommission,
		Nodes: []apiv1.FleetActionTarget{{ID: other.ID}, {ID: ns.ID}}})
	refused("PUT", "/api/v1/nodes/"+ns.ID+"/agent-settings", apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings,
		Values: map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`false`)}})
	// Rollback to a version with nameserver.enabled false, or to nothing set
	// (revision 0: off by default), is checked like a PUT of that version.
	refused("POST", "/api/v1/nodes/"+ns.ID+"/agent-settings/rollback", apiv1.VersionRollback{Schema: apiv1.SchemaVersionRollback, Revision: 2})
	refused("POST", "/api/v1/nodes/"+ns.ID+"/agent-settings/rollback", apiv1.VersionRollback{Schema: apiv1.SchemaVersionRollback, Revision: 0})
	// Not guarded: other servers, holding, other settings, anonymous.
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/v1/nodes/" + other.ID + "/decommission", map[string]string{}},
		{"POST", "/api/v1/nodes/" + ns.ID + "/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryHeld}},
		{"POST", "/api/v1/fleet/actions", apiv1.FleetAction{Schema: apiv1.SchemaFleetAction, Action: apiv1.FleetHold, Nodes: []apiv1.FleetActionTarget{{ID: ns.ID}}}},
		{"PUT", "/api/v1/nodes/" + ns.ID + "/agent-settings", on},
		{"POST", "/api/v1/nodes/" + ns.ID + "/agent-settings/rollback", apiv1.VersionRollback{Schema: apiv1.SchemaVersionRollback, Revision: 1}},
		{"POST", "/api/v1/nodes/" + ns.ID + "/agent-settings/rollback", apiv1.VersionRollback{Schema: apiv1.SchemaVersionRollback, Revision: 99}},
		{"POST", "/api/v1/nodes/" + other.ID + "/agent-settings/rollback", apiv1.VersionRollback{Schema: apiv1.SchemaVersionRollback, Revision: 0}},
		{"POST", "/api/v1/settings/node/rollback", apiv1.VersionRollback{Schema: apiv1.SchemaVersionRollback, Revision: 0}},
	} {
		if res := o.do(c.method, c.path, c.body, nil); res.status != 204 {
			t.Errorf("%s %s: %d %s", c.method, c.path, res.status, res.body)
		}
	}
	if res := anon.do("POST", "/api/v1/nodes/"+ns.ID+"/decommission", map[string]string{}, nil); res.status != 401 || strings.Contains(res.body, "example.com") {
		t.Errorf("anonymous: %d %s", res.status, res.body)
	}
	if reached != 15 {
		t.Errorf("%d requests reached the routes, want 15", reached)
	}
}

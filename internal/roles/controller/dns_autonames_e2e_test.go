package controller

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/lifecycle"
	"eridian/internal/store"
)

// TestAutoNamesEndToEnd runs the whole controller: choosing the nameserver
// domain in the settings and switching a server's nameserver on give it its
// name at once (no waiting for the minute's pass), through the public API
// only; a missing domain is refused, the chosen one cannot be deleted.
func TestAutoNamesEndToEnd(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(store.Path(dir)), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), store.Path(dir), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: "sfo-ns", Hostname: "sfo-ns",
		Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleEdge}, Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive, Version: "1.5.0", EnrolledAt: time.Now().UTC()}
	b, _ := json.Marshal(n)
	if err := st.Update(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceNode, n.ID, b, store.Change{Actor: apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	cfg := &config.Config{DataDir: dir, Controller: &config.Controller{Listen: freeTCP(t)}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var g lifecycle.Group
	go func() { done <- g.Run(ctx, Services(cfg, slog.New(slog.DiscardHandler))...) }()
	defer func() { cancel(); <-done }()

	anon := &apiCall{t: t, base: "http://" + cfg.Controller.Listen}
	tokenFile := AuthOptions(cfg, slog.New(slog.DiscardHandler)).TokenFile
	var token string
	until(t, "the bootstrap token and the API", 20*time.Second, func() bool {
		b, err := os.ReadFile(tokenFile)
		token = strings.TrimSpace(string(b))
		return err == nil && token != "" && reachable(cfg.Controller.Listen)
	})
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	o := &apiCall{t: t, base: anon.base, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	r = o.do("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.com", Backend: apiv1.DNSBackendEridian}, nil)
	var d apiv1.DNSDomain
	if r.status != 201 || json.Unmarshal([]byte(r.body), &d) != nil {
		t.Fatalf("domain: %d %s", r.status, r.body)
	}
	setting := func(id string) apiv1.SettingsDocument {
		v, _ := json.Marshal(id)
		return apiv1.SettingsDocument{Schema: apiv1.SchemaSettingsDocument, Scope: apiv1.SettingsScopeCluster,
			Values: map[string]json.RawMessage{apiv1.SettingDNSNameserverDomain: v}}
	}
	o.do("PUT", "/api/v1/settings/cluster", setting(apiv1.NewID(apiv1.PrefixDNSDomain)), nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	if r = o.do("PUT", "/api/v1/settings/cluster", setting(d.ID), nil); r.status != 200 {
		t.Fatalf("setting: %d %s", r.status, r.body)
	}
	if r = o.do("PUT", "/api/v1/nodes/"+n.ID+"/agent-settings", apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings,
		Values: map[string]json.RawMessage{apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`)}}, nil); r.status != 200 {
		t.Fatalf("switch on: %d %s", r.status, r.body)
	}
	var l apiv1.DNSNameserverList
	until(t, "the automatic name", 15*time.Second, func() bool {
		r := o.do("GET", "/api/v1/dns/nameservers", nil, nil)
		return r.status == 200 && json.Unmarshal([]byte(r.body), &l) == nil && len(l.Items) == 1 && l.Items[0].PublicName != ""
	})
	if s := l.Items[0]; s.PublicName != "ns1.example.com" || s.PublicNameSource != apiv1.NameSourceAuto || s.Number != 1 || l.NameserverDomainID != d.ID {
		t.Fatalf("list %+v", l)
	}
	// The server has no public address, so there is nothing to take over.
	r = o.do("POST", "/api/v1/dns/nameservers/"+n.ID+"/take-over", nil, nil)
	r.expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if !strings.Contains(r.body, "no_public_address") {
		t.Fatalf("take-over: %s", r.body)
	}
	if r := anon.do("POST", "/api/v1/dns/nameservers/"+n.ID+"/take-over", nil, nil); r.status != 401 {
		t.Fatalf("anonymous take-over: %d", r.status)
	}
	r = o.do("DELETE", "/api/v1/dns/domains/"+d.ID, nil, map[string]string{"If-Match": apiv1.ETag(d.Revision)})
	r.expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if !strings.Contains(r.body, "nameserver_domain") {
		t.Fatalf("delete: %s", r.body)
	}

	// Another domain renames the nameserver: refused without the
	// confirmation (PUT and rollback), a warning on validate; dns.edit is
	// needed besides cluster.edit, only for this key.
	r = o.do("POST", "/api/v1/dns/domains", apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.net", Backend: apiv1.DNSBackendEridian}, nil)
	var d2 apiv1.DNSDomain
	if r.status != 201 || json.Unmarshal([]byte(r.body), &d2) != nil {
		t.Fatalf("second domain: %d %s", r.status, r.body)
	}
	cr := o.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest, Name: "cluster only",
		Permissions: []string{"cluster.read", "cluster.edit"}, Password: "correct horse battery"}, nil)
	var cred apiv1.APICredentialSecret
	if err := apiv1.Decode([]byte(cr.body), apiv1.SchemaAPICredentialSecret, &cred); err != nil {
		t.Fatalf("credential: %d %s", cr.status, cr.body)
	}
	match := func(rev uint64) map[string]string { return map[string]string{"If-Match": apiv1.ETag(rev)} }
	clusterOnly := func(rev uint64) map[string]string {
		return map[string]string{"If-Match": apiv1.ETag(rev), "Authorization": "Bearer " + cred.Token}
	}
	const settings, confirmed = "/api/v1/settings/cluster", "?confirm_nameserver=true"
	refused := func(r reply, want ...string) {
		t.Helper()
		r.expectErr(t, 422, apiv1.CodeFailedPrecondition)
		for _, w := range append(want, "nameserver_renamed", "ns1.example.com", "sfo-ns") {
			if !strings.Contains(r.body, w) {
				t.Fatalf("%s not in %s", w, r.body)
			}
		}
	}
	denied := func(r reply) {
		t.Helper()
		r.expectErr(t, 403, apiv1.CodePermissionDenied)
		if !strings.Contains(r.body, "dns.edit") || strings.Contains(r.body, "sfo-ns") {
			t.Fatalf("permission error: %s", r.body)
		}
	}
	refused(o.do("PUT", settings, setting(d2.ID), match(1)), "ns1.example.net")
	refused(o.do("PUT", settings, setting(""), match(1)))
	if r = o.do("POST", settings+"/validate", setting(d2.ID), nil); r.status != 200 || !strings.Contains(r.body, "get new names") {
		t.Fatalf("validate: %d %s", r.status, r.body)
	}
	denied(anon.do("PUT", settings, setting(d2.ID), clusterOnly(1)))
	denied(anon.do("PUT", settings+confirmed, setting(d2.ID), clusterOnly(1)))
	other := setting(d.ID)
	other.Values[apiv1.SettingShareUploadMaxBytes] = json.RawMessage(`2000000`)
	if r = anon.do("PUT", settings, other, clusterOnly(1)); r.status != 200 {
		t.Fatalf("another key with cluster.edit only: %d %s", r.status, r.body)
	}
	if r = o.do("PUT", settings+confirmed, setting(d2.ID), match(2)); r.status != 200 {
		t.Fatalf("confirmed: %d %s", r.status, r.body)
	}
	until(t, "the new name", 15*time.Second, func() bool {
		r := o.do("GET", "/api/v1/dns/nameservers", nil, nil)
		return r.status == 200 && json.Unmarshal([]byte(r.body), &l) == nil && len(l.Items) == 1 && l.Items[0].PublicName == "ns1.example.net"
	})
	back := apiv1.SettingsRollback{Schema: apiv1.SchemaSettingsRollback, Revision: 1}
	refused(o.do("POST", settings+"/rollback", back, match(3)), "ns1.example.net")
	denied(anon.do("POST", settings+"/rollback"+confirmed, back, clusterOnly(3)))
	if r = o.do("POST", settings+"/rollback"+confirmed, back, match(3)); r.status != 200 {
		t.Fatalf("confirmed rollback: %d %s", r.status, r.body)
	}
	if r = o.do("GET", "/api/v1/events?type=access.denied", nil, nil); r.status != 200 || strings.Count(r.body, `"dns.edit"`) < 3 {
		t.Fatalf("refusals not audited: %d %s", r.status, r.body)
	}
}

func reachable(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

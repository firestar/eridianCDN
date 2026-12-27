package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/dnshost"
	"eridian/internal/dnsports"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// TestDNSNameserverHostFirewallAdvice (card B11 gap, 1.4.1): a cloud server
// whose install recorded host_firewall eridian-nftables (OVHcloud without
// security group quota) is listed with host_firewall, and a failed port
// check advises nameserver.listen instead of the cloud security group.
// Another server without the record keeps the default advice.
func TestDNSNameserverHostFirewallAdvice(t *testing.T) {
	ctx := context.Background()
	a, st := testAuth(t, t.TempDir())

	// A free port where nothing answers (UDP and TCP both fail).
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(pc.LocalAddr().(*net.UDPAddr).Port)
	pc.Close()

	host, plain := apiv1.NewID(apiv1.PrefixNode), apiv1.NewID(apiv1.PrefixNode)
	actor := apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}
	put := func(tx *store.Tx, kind apiv1.ResourceKind, rid string, v any) {
		b, _ := json.Marshal(v)
		if _, err := tx.Create(kind, rid, b, store.Change{Actor: actor, Summary: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Update(ctx, func(tx *store.Tx) error {
		for _, n := range []struct{ id, name string }{{host, "ovh-ns1"}, {plain, "lan-ns2"}} {
			put(tx, apiv1.ResourceNode, n.id, apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: n.id, Name: n.name, Membership: apiv1.MembershipApproved,
				Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}})
			put(tx, apiv1.ResourceAgentSettings, n.id, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
				apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`), apiv1.NodeKeyNameserverListen: json.RawMessage(`"127.0.0.1:` + port + `"`),
				apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"` + n.name + `.example.com"`)}})
		}
		pid := apiv1.NewID(apiv1.PrefixCloudProvision)
		put(tx, apiv1.ResourceCloudProvision, pid, map[string]any{"schema": apiv1.SchemaCloudProvision, "id": pid, "provider": "ovh",
			"servers": []apiv1.CloudServer{{Index: 1, Name: "ovh-ns1", State: apiv1.CloudServerEnrolled, NodeID: host, HostFirewall: apiv1.HostFirewallEridian}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	nodes := reportNodes{host: {Features: []string{"nameserver"}}, plain: {Features: []string{"nameserver"}}}
	ports := dnsports.New(auth.Static(st), dnsports.Options{Interval: time.Hour, QueryTimeout: 300 * time.Millisecond,
		LastError: func(string) string { return "" }})
	svc := dnshost.New(auth.Static(st), dnshost.Options{Nodes: nodes, PortProblems: ports.Problems})
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) { svc.Routes(mux, a) }))
	defer api.Close()
	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	list := func() map[string]apiv1.DNSNameserver {
		t.Helper()
		res := owner.do("GET", "/api/v1/dns/nameservers", nil, nil)
		if res.status != 200 {
			t.Fatalf("nameservers %d %s", res.status, res.body)
		}
		var nss apiv1.DNSNameserverList
		if err := apiv1.Decode([]byte(res.body), apiv1.SchemaDNSNameserverList, &nss); err != nil {
			t.Fatal(err)
		}
		out := map[string]apiv1.DNSNameserver{}
		for _, s := range nss.Items {
			out[s.NodeID] = s
		}
		return out
	}
	deadline := time.Now().Add(10 * time.Second)
	got := list()
	for !strings.Contains(strings.Join(got[host].Problems, "\n"), "to open the port") ||
		!strings.Contains(strings.Join(got[plain].Problems, "\n"), "to open the port") {
		if time.Now().After(deadline) {
			t.Fatalf("no port check result: %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
		got = list()
	}
	if got[host].HostFirewall != apiv1.HostFirewallEridian || got[plain].HostFirewall != "" {
		t.Fatalf("host_firewall: %q / %q", got[host].HostFirewall, got[plain].HostFirewall)
	}
	hp, pp := strings.Join(got[host].Problems, "\n"), strings.Join(got[plain].Problems, "\n")
	if !strings.Contains(hp, "No cloud security group to change") || !strings.Contains(hp, "nameserver.listen") || strings.Contains(hp, "Allow inbound UDP") {
		t.Errorf("host firewall server advice: %s", hp)
	}
	if !strings.Contains(pp, "cloud security group, router or hosting panel") || strings.Contains(pp, "nftables table inet eridian") {
		t.Errorf("other server advice: %s", pp)
	}
}

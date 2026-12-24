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
	"eridian/internal/control"
	"eridian/internal/dnshost"
	"eridian/internal/dnsports"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// reportNodes is dnshost.Nodes with a fixed last nameserver report.
type reportNodes map[string]*apiv1.NameserverReport

func (n reportNodes) Nameserver(id string) control.NameserverView {
	return control.NameserverView{Report: n[id], ReportedAt: time.Now()}
}

// TestDNSNameserverPortProblems (card D5 follow-up, contract v48 section
// 12): GET /api/v1/dns/nameservers lists the port check failures of a
// server (a local nameserver answering over UDP only), the systemd-resolved
// conflict of its last report once, and the cloud firewall and fixed
// address problems, wired as in controller.go.
func TestDNSNameserverPortProblems(t *testing.T) {
	ctx := context.Background()
	a, st := testAuth(t, t.TempDir())

	// A nameserver answering REFUSED over UDP; TCP on the same port is
	// closed.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			ans := append([]byte(nil), buf[:n]...)
			ans[2], ans[3] = 0x84, 5 // QR, AA; REFUSED
			_, _ = pc.WriteTo(ans, from)
		}
	}()
	addr := pc.LocalAddr().String()
	if ln, err := net.Listen("tcp", addr); err == nil {
		ln.Close()
	} else {
		t.Skipf("tcp %s busy: %v", addr, err)
	}
	port := strconv.Itoa(pc.LocalAddr().(*net.UDPAddr).Port)

	id := apiv1.NewID(apiv1.PrefixNode)
	actor := apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}
	put := func(tx *store.Tx, kind apiv1.ResourceKind, rid string, v any) {
		b, _ := json.Marshal(v)
		if _, err := tx.Create(kind, rid, b, store.Change{Actor: actor, Summary: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Update(ctx, func(tx *store.Tx) error {
		put(tx, apiv1.ResourceNode, id, apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: id, Name: "ns1", Membership: apiv1.MembershipApproved,
			Platform: apiv1.Platform{OS: "linux", Arch: "amd64"}})
		put(tx, apiv1.ResourceAgentSettings, id, apiv1.AgentSettings{Schema: apiv1.SchemaAgentSettings, Values: map[string]json.RawMessage{
			apiv1.NodeKeyNameserverEnabled: json.RawMessage(`true`), apiv1.NodeKeyNameserverListen: json.RawMessage(`"127.0.0.1:` + port + `"`),
			apiv1.NodeKeyNameserverPublicName: json.RawMessage(`"ns1.example.com"`)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	nodes := reportNodes{id: {Features: []string{"nameserver"}, LastError: "listen udp 0.0.0.0:53: bind: address already in use"}}
	cloudProblems := []string{
		"cloud firewall: could not open UDP and TCP 53 on ns1 (aws): fake: firewall API down",
		"public address 203.0.113.9 of ns1 is not fixed: it changes when the server is stopped or replaced",
	}
	// As controller.go wires it (Cloud stands in for cloud.Service, whose
	// texts internal/cloud/nameserver_test.go checks).
	ports := dnsports.New(auth.Static(st), dnsports.Options{Interval: time.Hour, QueryTimeout: time.Second,
		Cloud: func(string) []string { return cloudProblems },
		LastError: func(id string) string {
			if v := nodes.Nameserver(id); v.Report != nil {
				return v.Report.LastError
			}
			return ""
		}})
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

	list := func() []string {
		t.Helper()
		res := owner.do("GET", "/api/v1/dns/nameservers", nil, nil)
		var nss apiv1.DNSNameserverList
		if res.status != 200 {
			t.Fatalf("nameservers %d %s", res.status, res.body)
		}
		if err := apiv1.Decode([]byte(res.body), apiv1.SchemaDNSNameserverList, &nss); err != nil {
			t.Fatal(err)
		}
		if len(nss.Items) != 1 || nss.Items[0].NodeID != id {
			t.Fatalf("items %+v", nss.Items)
		}
		return nss.Items[0].Problems
	}
	// The first read starts the check in the background (never blocks).
	start := time.Now()
	probs := list()
	if time.Since(start) > 2*time.Second {
		t.Fatalf("list blocked on the port check for %s", time.Since(start))
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(strings.Join(probs, "\n"), "does not answer over TCP") {
		if time.Now().After(deadline) {
			t.Fatalf("no port check result: %q", probs)
		}
		time.Sleep(20 * time.Millisecond)
		probs = list()
	}
	all := strings.Join(probs, "\n")
	for _, want := range []string{
		"port " + port + " at " + addr + " (lan address) does not answer over TCP",
		"to open the port: ",
		"could not open UDP and TCP 53",
		"is not fixed",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in %q", want, probs)
		}
	}
	if strings.Contains(all, "does not answer over UDP") {
		t.Errorf("UDP answered (REFUSED counts): %q", probs)
	}
	if n := strings.Count(all, "systemd-resolved"); n != 1 {
		t.Errorf("systemd-resolved conflict listed %d times, want once: %q", n, probs)
	}
}

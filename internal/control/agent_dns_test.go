package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
)

// TestFetchDNSZone (contract v48 section 7.3, node side): the agent fetches
// a domain's content over its mutual-TLS control connection, maps the
// controller's error envelope and enforces the announced size. The
// controller route belongs to card D2; a stand-in serves it here.
func TestFetchDNSZone(t *testing.T) {
	f := newFixture(t)
	c, _ := f.node("ns-01")
	id := apiv1.NewID(apiv1.PrefixDNSDomain)
	body := []byte(`{"schema":"eridian.nameserver_zone/v1"}`)
	sum := apiv1.NameserverZoneDigest(body)
	// Restart the node listener with the stand-in in front of the real
	// routes, on the same address the identity knows.
	f.stop()
	mux := http.NewServeMux()
	f.en.NodeRoutes(mux)
	var gotCert bool
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, "/node/v1/dns/zones/")
		if !ok {
			mux.ServeHTTP(w, r)
			return
		}
		gotCert = r.TLS != nil && len(r.TLS.PeerCertificates) > 0
		if rest != id+"/"+sum {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(apiv1.ErrorEnvelope{Error: apiv1.NewError(apiv1.CodePermissionDenied, "not in your snapshot")})
			return
		}
		w.Header().Set("ETag", `"`+sum+`"`)
		w.Write(body)
	})
	var ln net.Listener
	var err error
	for range 100 {
		if ln, err = net.Listen("tcp", f.addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(tlsListener(ln, f.en))
	f.stop = func() { srv.Close() }

	a := NewAgent(c, t.TempDir(), "0.0.0-test", []apiv1.Role{apiv1.RoleAgent}, nil)
	ctx := context.Background()
	var buf bytes.Buffer
	n, err := a.FetchDNSZone(ctx, id, sum, int64(len(body)), &buf)
	if err != nil || n != int64(len(body)) || !bytes.Equal(buf.Bytes(), body) || !gotCert {
		t.Fatalf("fetch: %d %v %q cert=%v", n, err, buf.String(), gotCert)
	}
	buf.Reset()
	if _, err := a.FetchDNSZone(ctx, id, strings.Repeat("b", 64), 100, &buf); apiv1.CodeOf(err) != apiv1.CodePermissionDenied {
		t.Fatalf("other digest: %v", err)
	}
	if _, err := a.FetchDNSZone(ctx, id, sum, 5, &buf); apiv1.CodeOf(err) != apiv1.CodeResourceExhausted {
		t.Fatalf("over limit: %v", err)
	}
	if _, err := a.FetchDNSZone(ctx, "dnsd_../x", sum, 5, &buf); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := a.FetchDNSZone(ctx, id, "ABC", 5, &buf); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Fatalf("bad digest: %v", err)
	}
	// Not enrolled: refused before any request.
	b := NewAgent(enroll.NewClient(t.TempDir(), f.url, nil), t.TempDir(), "0.0.0-test", []apiv1.Role{apiv1.RoleAgent}, nil)
	if _, err := b.FetchDNSZone(ctx, id, sum, 5, &buf); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("not enrolled: %v", err)
	}
}

// TestHeartbeatCarriesNameserverReport: the report function's result
// travels in Heartbeat.nameserver and the controller accepts it.
func TestHeartbeatCarriesNameserverReport(t *testing.T) {
	f := newFixture(t)
	c, n := f.node("ns-02")
	a := f.agent(c, "ns-02")
	calls := 0
	a.NameserverReport = func() *apiv1.NameserverReport {
		calls++
		return &apiv1.NameserverReport{Features: []string{apiv1.FeatureNameserver, apiv1.FeatureDNSAlias}, Listening: true, Listen: "127.0.0.1:53"}
	}
	if _, err := a.Exchange(f.ctx, 0); err != nil {
		t.Fatalf("exchange with a nameserver report: %v", err)
	}
	if calls == 0 {
		t.Fatal("report not asked for")
	}
	if h := f.health(n.ID); h.LastHeartbeatAt == nil {
		t.Fatalf("heartbeat not recorded: %+v", h)
	}
}

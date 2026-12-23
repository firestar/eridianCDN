package publish

import (
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
)

// TestOriginErrorsHaveNoVisitorData: an origin that cannot be reached, or
// that answers with a broken Location, puts neither the path nor the query
// of the visitor into the log or the health report.
func TestOriginErrorsHaveNoVisitorData(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + ln.Addr().String()
	ln.Close()
	broken := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://[bad/?"+r.URL.RawQuery)
		w.WriteHeader(302)
	})
	for name, c := range map[string]struct{ origin, says string }{"unreachable": {closed, "connection refused"}, "broken redirect": {broken.URL, "Location"}} {
		f := newProxyFixture(t, "", proxyService(1, "p.example.test", "/", policy(60), upstream("o", c.origin)),
			proxyService(2, "d.example.test", "/", nil, upstream("o", c.origin)))
		var logs syncBuffer
		f.edge.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		f.proxy.Log = f.edge.Log
		for _, host := range []string{"p.example.test", "d.example.test"} {
			if r := f.do("GET", host, "/visitorpath/x?token=visitorsecret"); r.code != 502 || strings.Contains(r.body, "visitor") {
				t.Errorf("%s, %s: %d %s", name, host, r.code, r.body)
			}
		}
		st := f.proxy.Status(&f.snap.snap)
		if len(st) != 2 {
			t.Fatalf("%s: status %+v", name, st)
		}
		for _, s := range st {
			if !strings.Contains(s.LastError, c.says) || strings.Contains(s.LastError, "visitor") {
				t.Errorf("%s: last error %q", name, s.LastError)
			}
		}
		if l := logs.String(); !strings.Contains(l, c.says) || strings.Contains(l, "visitor") {
			t.Errorf("%s: log %s", name, l)
		}
	}
}

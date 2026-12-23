package publish

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	apiv1 "eridian/api/v1"
)

// discard is a response writer that costs nothing itself.
type discard struct{ h http.Header }

func (d *discard) Header() http.Header         { return d.h }
func (d *discard) Write(p []byte) (int, error) { return len(p), nil }
func (d *discard) WriteHeader(int)             {}

// BenchmarkEdge measures the handler without a network, for services
// without edge features. "redirect" passes every step but opens no file, so
// it shows the cost of the steps alone. It uses only what earlier builds
// have, too: run it on two builds to compare them.
func BenchmarkEdge(b *testing.B) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data.bin"), []byte("0123456789abcdef"), 0o644); err != nil {
		b.Fatal(err)
	}
	o := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "body") }))
	defer o.Close()
	share := id(apiv1.PrefixShare, 1)
	snap := &fakeSnap{snap: apiv1.ClusterSnapshot{Revision: 1, GeneratedAt: t0, Shares: []apiv1.NodeShare{nodeShare(share, dir)},
		Node: apiv1.NodeIdentity{Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive},
		Services: []apiv1.NodeService{nodeService(1, share, []string{"b.example.test"}, "/files/", apiv1.ListenerHTTP),
			proxyService(2, "p.example.test", "/", policy(3600), upstream("o", o.URL))}}}
	p := &Proxy{Dir: b.TempDir(), Allow: loopback, Snapshots: snap}
	e := &Edge{Snapshots: snap, Proxy: p, LastContact: p.now, Shares: fakeShares{share: {dir, apiv1.MemberActive}}}
	h := e.Handler(apiv1.ListenerHTTP)
	for _, c := range []struct{ name, host, path string }{
		{"redirect", "b.example.test", "/files"}, {"share", "b.example.test", "/files/data.bin"}, {"cache-hit", "p.example.test", "/x"},
	} {
		b.Run(c.name, func(b *testing.B) {
			r := httptest.NewRequest("GET", c.path, nil)
			r.Host = c.host
			w := &discard{h: http.Header{}}
			h.ServeHTTP(w, r) // fill the cache and the table
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				clear(w.h)
				h.ServeHTTP(w, r)
			}
		})
	}
}

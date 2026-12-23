package publish

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestVariantWorkerShare: with work waiting all the time, the worker rests
// three quarters of it.
func TestVariantWorkerShare(t *testing.T) {
	p := &Proxy{Dir: cacheDir(t)}
	t.Cleanup(p.variants.stop)
	dir := t.TempDir()
	open := make([]*os.File, 20)
	for i := range open {
		name := filepath.Join(dir, strconv.Itoa(i))
		write(t, name, page(i, 256<<10))
		os.Chtimes(name, t0, t0)
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		open[i] = f
	}
	start := time.Now()
	for i, f := range open {
		ent := &entity{file: f, name: "x", mod: t0, size: 256 << 10, path: f.Name()}
		p.queueVariant(variantKey("s", ent.identity()+strconv.Itoa(i), codingBrotli), "s", codingBrotli, ent)
	}
	p.variants.idle(t)
	all, busy := time.Since(start), time.Duration(p.variants.busy.Load())
	share := float64(busy) / float64(all)
	t.Logf("%d bodies of 256 KiB: %v of work in %v, %.1f%% of one CPU", len(open), busy, all, share*100)
	if share > 0.26 {
		t.Errorf("the worker takes %.0f%% of a CPU", share*100)
	}
	if n, _ := p.variants.disk.Load().stats(); n != len(open) {
		t.Errorf("%d variants", n)
	}
}

// BenchmarkCompress shows time and size per coding. COMPRESS_FILES names
// more files, separated by colons.
func BenchmarkCompress(b *testing.B) {
	bodies := map[string]string{"page-100k": page(1, 100<<10)}
	for _, name := range filepath.SplitList(os.Getenv("COMPRESS_FILES")) {
		data, err := os.ReadFile(name)
		if err != nil {
			b.Fatal(err)
		}
		bodies[filepath.Base(name)] = string(data)
	}
	for name, body := range bodies {
		for _, coding := range []string{codingGzip, codingBrotli} {
			b.Run(name+"/"+coding, func(b *testing.B) {
				var enc encoders
				b.SetBytes(int64(len(body)))
				size := 0
				for range b.N {
					var out strings.Builder
					w := enc.start(coding, &out)
					io.WriteString(w, body)
					w.Close()
					size = out.Len()
				}
				b.ReportMetric(float64(len(body)), "plain-bytes")
				b.ReportMetric(float64(size), "sent-bytes")
			})
		}
	}
}

// BenchmarkFirstRequest is a request that finds no variant: with
// compression it only queues a job.
func BenchmarkFirstRequest(b *testing.B) {
	for _, mode := range []apiv1.CompressionMode{apiv1.CompressionOff, apiv1.CompressionGzipBr} {
		b.Run(string(mode), func(b *testing.B) {
			dir := b.TempDir()
			file := filepath.Join(dir, "a.js")
			if err := os.WriteFile(file, []byte(page(1, 100<<10)), 0o644); err != nil {
				b.Fatal(err)
			}
			share := id(apiv1.PrefixShare, 1)
			sv := nodeService(1, share, []string{"b.example.test"}, "/", apiv1.ListenerHTTP)
			sv.Compression = &apiv1.Compression{Mode: mode}
			snap := &fakeSnap{snap: apiv1.ClusterSnapshot{Revision: 1, GeneratedAt: t0, Shares: []apiv1.NodeShare{nodeShare(share, dir)},
				Node: apiv1.NodeIdentity{Membership: apiv1.MembershipApproved, Delivery: apiv1.DeliveryActive}, Services: []apiv1.NodeService{sv}}}
			p := &Proxy{Dir: filepath.Join(b.TempDir(), "cache"), Snapshots: snap}
			defer p.variants.stop()
			e := &Edge{Snapshots: snap, Proxy: p, LastContact: p.now, Shares: fakeShares{share: {dir, apiv1.MemberActive}}}
			h := e.Handler(apiv1.ListenerHTTP)
			r, _ := http.NewRequest("GET", "/a.js", nil)
			r.Host = "b.example.test"
			r.Header.Set("Accept-Encoding", "gzip, br")
			w := &discard{h: http.Header{}}
			for i := range b.N {
				b.StopTimer()
				at := t0.Add(time.Duration(i) * time.Second) // another body each time
				os.Chtimes(file, at, at)
				clear(w.h)
				b.StartTimer()
				h.ServeHTTP(w, r)
				if w.h.Get("Content-Encoding") != "" {
					b.Fatal("not a first request")
				}
			}
		})
	}
}

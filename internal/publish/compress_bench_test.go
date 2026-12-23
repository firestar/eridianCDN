package publish

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	apiv1 "eridian/api/v1"
)

// maxVariantMemory is what making or reading a variant may need on top of a
// server with 0.5 GiB.
const maxVariantMemory = 32 << 20

// peakHeap is how much the heap grows at most while fn runs, garbage
// included.
func peakHeap(fn func()) int64 {
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	runtime.GC()
	runtime.GC()
	base, peak := heap(), uint64(0)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			case <-time.After(2 * time.Millisecond):
				peak = max(peak, heap())
			}
		}
	}()
	fn()
	close(quit)
	<-done
	return int64(peak) - int64(base)
}

// TestVariantMemory: the worker's jobs with the largest body, several with
// the same encoders, and decoders with the largest windows.
func TestVariantMemory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "large.js")
	write(t, file, page(1, variantMaxSize))
	os.Chtimes(file, t0, t0)
	fi, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{Dir: cacheDir(t)}
	if _, err := p.openVariants(true); err != nil {
		t.Fatal(err)
	}
	for name, codings := range map[string][]string{"gzip": {codingGzip}, "br": {codingBrotli}, "gzip and br": {codingGzip, codingBrotli}} {
		n := peakHeap(func() {
			var enc encoders
			for i := range 6 {
				coding := codings[i%len(codings)]
				job := &variantJob{key: variantKey(name, strconv.Itoa(i), coding), coding: coding, size: fi.Size(), path: file, info: fi}
				if err, _ := p.makeVariant(job, &enc); err != nil {
					t.Error(err)
				}
			}
		})
		t.Logf("%s: %.1f MiB for bodies of 8 MiB", name, float64(n)/(1<<20))
		if n > maxVariantMemory {
			t.Errorf("%s: the heap grows by %d bytes", name, n)
		}
	}
	for _, win := range []int{brotliWindow, 22, 24} {
		out, err := os.Create(filepath.Join(t.TempDir(), "x.br"))
		if err != nil {
			t.Fatal(err)
		}
		w := brotli.NewWriterOptions(out, brotli.WriterOptions{Quality: 5, LGWin: win})
		for i := range 3 {
			io.WriteString(w, page(i, variantMaxSize))
		}
		w.Close()
		out.Seek(0, io.SeekStart)
		n := peakHeap(func() { io.Copy(io.Discard, brotli.NewReader(out)) })
		out.Close()
		t.Logf("decoding brotli with a window of 2^%d: %.1f MiB", win, float64(n)/(1<<20))
		if n > 1<<win*3/2+2<<20 {
			t.Errorf("window 2^%d: the heap grows by %d bytes", win, n)
		}
	}
}

// TestVariantWorkerShare: with work waiting all the time, the worker rests
// three quarters of it.
func TestVariantWorkerShare(t *testing.T) {
	p := &Proxy{Dir: cacheDir(t)}
	t.Cleanup(p.variants.stop)
	dir := t.TempDir()
	open := make([]*os.File, 20)
	for i := range open {
		name := filepath.Join(dir, strconv.Itoa(i))
		write(t, name, page(i, 1<<20))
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
		ent := &entity{file: f, name: "x", mod: t0, size: 1 << 20, path: f.Name()}
		p.queueVariant(variantKey("s", ent.identity()+strconv.Itoa(i), codingBrotli), "s", codingBrotli, ent)
	}
	p.variants.idle(t)
	all, busy := time.Since(start), time.Duration(p.variants.busy.Load())
	share := float64(busy) / float64(all)
	t.Logf("%d bodies of 1 MiB: %v of work in %v, %.1f%% of one CPU", len(open), busy, all, share*100)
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

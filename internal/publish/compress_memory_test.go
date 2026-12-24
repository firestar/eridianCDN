//go:build !race

// The race detector multiplies time and memory, so heap sizes are only
// measured without it.

package publish

import (
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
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

// TestDecoderMemory: decoders at work hold no more than they are charged,
// with streams made to need as much as they can.
func TestDecoderMemory(t *testing.T) {
	live := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	e, r := &Edge{}, httptest.NewRequest("GET", "/", nil)
	check := func(name, coding string, body []byte, want int) {
		start := func(id int) *decoding {
			d, err := e.startDecoding(r, decodeState(strconv.Itoa(id)), bytes.NewReader(body), int64(len(body)), coding, true)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return d
		}
		start(0).close() // the library's own tables
		open := make([]*decoding, 0, want)
		base := live()
		for i := range want {
			open = append(open, start(i))
		}
		held, charged := live()-base, decodeInUse.Load()
		for _, d := range open {
			d.close()
		}
		t.Logf("%s: %d bytes held per decoder, %d charged", name, held/int64(want), charged/int64(want))
		if held > charged || held < charged/2 {
			t.Errorf("%s: %d decoders hold %d bytes and are charged %d", name, want, held, charged)
		}
	}
	for _, win := range hostileWindows {
		n := 8
		if win.name == "16 MiB" {
			n = 3
		}
		check("brotli, "+win.name, "br", hostileBrotli(win.first, win.bits), n)
	}
	check("gzip", "gzip", hostileGzip(t), 100)
}

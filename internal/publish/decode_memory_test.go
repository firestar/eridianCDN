package publish

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// fillDecodeMemory leaves no decoder memory until the result is called.
func fillDecodeMemory() func() {
	add := func(n int64) {
		decodeInUse.mu.Lock()
		defer decodeInUse.mu.Unlock()
		decodeInUse.addLocked("full", n)
	}
	add(decodeMemory)
	return func() { add(-decodeMemory) }
}

// bitString is written as brotli reads it, lowest bit first.
type bitString struct {
	b []byte
	n int
}

func (s *bitString) add(v uint64, bits int) {
	for i := range bits {
		if s.n%8 == 0 {
			s.b = append(s.b, 0)
		}
		s.b[s.n/8] |= byte(v>>i&1) << (s.n % 8)
		s.n++
	}
}

// hostileBrotli is a valid stream of about 1.3 KB that decodes to 16 MiB of
// zero bytes and needs all a decoder can allocate: 256 prefix codes of each
// kind, the largest alphabets and the largest context maps (RFC 7932
// section 9.2). first and firstBits are its window.
func hostileBrotli(first uint64, firstBits int) []byte {
	var s bitString
	const size = 1 << 24
	s.add(first, firstBits)
	s.add(1, 1)       // last meta-block,
	s.add(0, 1)       // not empty,
	s.add(2, 2)       // length in 6 nibbles
	s.add(size-1, 24) //
	many := func() {  // 256 of something
		s.add(1, 1)
		s.add(7, 3)
		s.add(127, 7)
	}
	code := func(symbol uint64, bits int) { // a prefix code of one symbol
		s.add(1, 2)
		s.add(0, 2)
		s.add(symbol, bits)
	}
	for range 3 { // block types: the first block never ends
		many()
		code(0, 9)
		code(25, 5)
		s.add(1<<24-1, 24)
	}
	s.add(3, 2)  // NPOSTFIX
	s.add(15, 4) // NDIRECT
	for range 256 {
		s.add(0, 2) // context modes
	}
	for range 2 { // context maps, all 0
		many()
		s.add(0, 1)
		code(0, 8)
		s.add(0, 1)
	}
	for range 256 {
		code(0, 8)
	}
	for range 256 {
		code(504, 10) // insert length code 23, copy length code 0
	}
	for range 256 {
		code(0, 10)
	}
	s.add(size-22594, 24)
	return s.b
}

var hostileWindows = []struct {
	name  string
	first uint64
	bits  int
}{{"1 KiB", 0x21, 7}, {"64 KiB", 0, 1}, {"4 MiB", 0x0b, 4}, {"16 MiB", 0x0f, 4}}

// hostileGzip has the largest header a reader keeps.
func hostileGzip(t testing.TB) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := gzip.NewWriterLevel(&b, 9)
	if err != nil {
		t.Fatal(err)
	}
	w.Extra, w.Name, w.Comment = make([]byte, 65535), strings.Repeat("n", 500), strings.Repeat("c", 500)
	// Letters with very different frequencies get the longest codes.
	var text []byte
	for i, n := 0, 1; i < 16; i, n = i+1, 2*n {
		text = append(text, bytes.Repeat([]byte{byte(i * 7)}, n)...)
	}
	for i := range text {
		j := (i * 7919) % len(text)
		text[i], text[j] = text[j], text[i]
	}
	for range 8 {
		w.Write(text)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func decodeState(id string) *reqState {
	return &reqState{rt: &route{svc: apiv1.NodeService{ServiceID: id}, rules: &edgeRules{}}}
}

// TestHostileBrotliIsValid: the streams the bound is tested with do decode.
func TestHostileBrotliIsValid(t *testing.T) {
	for _, win := range hostileWindows {
		b := hostileBrotli(win.first, win.bits)
		if got := decode(t, "br", string(b)); len(got) != 1<<24 || strings.Trim(got, "\x00") != "" || len(b) > 1400 {
			t.Errorf("window %s: %d bytes decode to %d", win.name, len(b), len(got))
		}
	}
}

// TestDecoderBudget: one service cannot take the memory of the others, all
// together stay within the bound, and everything is given back.
func TestDecoderBudget(t *testing.T) {
	e := &Edge{}
	r := httptest.NewRequest("GET", "/", nil)
	var open []*decoding
	start := func(id, coding string, body []byte) error {
		d, err := e.startDecoding(r, decodeState(id), bytes.NewReader(body), int64(len(body)), coding, true)
		if err == nil {
			open = append(open, d)
		}
		return err
	}
	small, large, gz := hostileBrotli(0x21, 7), hostileBrotli(0x0f, 4), hostileGzip(t)
	for start("svc_a", "br", small) == nil {
	}
	t.Logf("one service: %d decoders with the smallest window, %d bytes", len(open), decodeInUse.Load())
	if n := len(open); n < 10 || decodeInUse.Load() > decodeServiceMemory {
		t.Errorf("%d decoders of one service hold %d bytes", n, decodeInUse.Load())
	}
	if err := start("svc_b", "br", large); err != nil {
		t.Errorf("another service cannot decode: %v", err)
	}
	for start("svc_c", "gzip", gz) == nil {
	}
	if decodeInUse.Load() > decodeMemory {
		t.Errorf("%d bytes in use", decodeInUse.Load())
	}
	for _, d := range open {
		d.close()
	}
	if n := decodeInUse.Load(); n != 0 || len(decodeInUse.services) != 0 {
		t.Errorf("%d bytes not given back, %v", n, decodeInUse.services)
	}
}

// TestReplayMemory: what is kept of a body until it is known to decode is
// counted, until it was sent or given up.
func TestReplayMemory(t *testing.T) {
	body := strings.Repeat("x", replayMax+100)
	in := &replayReader{r: strings.NewReader(body), mem: decodeShare{service: "svc_a"}}
	io.Copy(io.Discard, in)
	if n := decodeInUse.Load(); n != replayMax || cap(in.got) != replayMax {
		t.Errorf("%d bytes counted for %d", n, cap(in.got))
	}
	b, err := io.ReadAll(in.replay(io.NopCloser(in.r)))
	if string(b) != body || err != nil || decodeInUse.Load() != 0 {
		t.Errorf("%d bytes, %v, %d still counted", len(b), err, decodeInUse.Load())
	}
	in = &replayReader{r: strings.NewReader(body), mem: decodeShare{service: "svc_a"}}
	io.CopyN(io.Discard, in, 5000)
	in.replay(io.NopCloser(in.r)).Close()
	if decodeInUse.Load() != 0 {
		t.Error("closing the body gives nothing back")
	}
	defer fillDecodeMemory()()
	in = &replayReader{r: strings.NewReader(body), mem: decodeShare{service: "svc_a"}}
	if n, err := in.Read(make([]byte, 100)); n != 0 || err != errDecodeBusy {
		t.Errorf("without memory: %d %v", n, err)
	}
	if b, err := io.ReadAll(in.replay(io.NopCloser(in.r))); string(b) != body || err != nil {
		t.Errorf("without memory: %d bytes %v", len(b), err)
	}
}

// TestStalledClientLosesDecoder: a client that stops reading, and one that
// reads next to nothing, does not keep its decoder; its body is broken off.
func TestStalledClientLosesDecoder(t *testing.T) {
	defer func(a, b time.Duration) { decodeStall, decodeSlow = a, b }(decodeStall, decodeSlow)
	bomb := hostileBrotli(0x21, 7)
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "br")
		w.Write(bomb)
	})
	for name, cached := range map[string]*apiv1.CachePolicy{"cached": policy(60), "uncached": nil} {
		for _, limit := range []string{"stall", "slow"} {
			// The limits change only while no server runs.
			decodeStall, decodeSlow = 300*time.Millisecond, time.Hour
			if limit == "slow" {
				decodeStall, decodeSlow = time.Hour, -time.Hour
			}
			t.Run(name+", "+limit, func(t *testing.T) {
				f := newCompressFixture(t, "", proxyService(1, "p.example.test", "/", cached, upstream("o", o.URL)))
				c, err := net.Dial("tcp", f.srv.Listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				fmt.Fprintf(c, "GET /x HTTP/1.1\r\nHost: p.example.test\r\nAccept-Encoding: gzip\r\n\r\n")
				if limit == "stall" {
					for end := time.Now().Add(10 * time.Second); decodeInUse.Load() == 0; time.Sleep(time.Millisecond) {
						if time.Now().After(end) {
							t.Fatal("nothing is decoded")
						}
					}
					for end := time.Now().Add(10 * time.Second); f.edge.InFlight() > 0 || decodeInUse.Load() > 0; time.Sleep(10 * time.Millisecond) {
						if time.Now().After(end) {
							t.Fatal("the decoder is kept")
						}
					}
				}
				c.SetReadDeadline(time.Now().Add(10 * time.Second))
				b, _ := io.ReadAll(c)
				if len(b) >= 1<<24 || bytes.HasSuffix(b, []byte("\r\n0\r\n\r\n")) {
					t.Errorf("the body looks complete, %d bytes", len(b))
				}
			})
			if n := decodeInUse.Load(); n != 0 {
				t.Errorf("%s, %s: %d bytes not given back", name, limit, n)
			}
		}
	}
}

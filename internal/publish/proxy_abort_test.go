package publish

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"

	apiv1 "eridian/api/v1"
)

// cutting sends n body bytes without a length and then breaks the origin
// connection; hdr are extra response headers (name, value pairs).
func cutting(n int, hdr ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i+1 < len(hdr); i += 2 {
			w.Header().Set(hdr[i], hdr[i+1])
		}
		io.WriteString(w, strings.Repeat("x", n))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// TestProxyCutBodyAbortsClient: an uncached body the origin cuts never
// looks complete to the client over HTTP/1.1, HTTP/2 or HTTP/3; counters
// and in-flight tracking still run and nothing is logged as a crash.
func TestProxyCutBodyAbortsClient(t *testing.T) {
	const host = "x.example.test"
	o := newOrigin(t, nil)
	f := newProxyFixture(t, "", proxyService(1, host, "/", policy(60), upstream("o", o.URL)))
	logs := &lockedBuffer{}
	ca := newLocalCA(t)
	chain, key, _ := ca.issue(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), host)
	pair, err := tls.X509KeyPair([]byte(chain), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	h := f.edge.Handler(apiv1.ListenerHTTP)
	ts := httptest.NewUnstartedServer(h)
	ts.EnableHTTP2 = true
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	ts.Config.ErrorLog = log.New(logs, "", 0)
	ts.StartTLS()
	defer ts.Close()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h3 := &http3.Server{Handler: h, TLSConfig: http3.ConfigureTLSConfig(&tls.Config{Certificates: []tls.Certificate{pair}})}
	go h3.Serve(pc)
	defer pc.Close()
	defer h3.Close()

	conf := func() *tls.Config { return &tls.Config{ServerName: host, RootCAs: ca.pool} }
	t1 := &http.Transport{TLSClientConfig: conf()}
	t2 := &http.Transport{TLSClientConfig: conf(), ForceAttemptHTTP2: true}
	t3 := &http3.Transport{TLSClientConfig: conf()}
	defer t1.CloseIdleConnections()
	defer t2.CloseIdleConnections()
	defer t3.Close()
	n := uint64(0)
	for _, c := range []struct {
		proto int
		rt    http.RoundTripper
		addr  string
	}{{1, t1, ts.Listener.Addr().String()}, {2, t2, ts.Listener.Addr().String()}, {3, t3, pc.LocalAddr().String()}} {
		get := func() (int, int, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+c.addr+"/f", nil)
			req.Host = host
			res, err := c.rt.RoundTrip(req)
			if err != nil {
				return 0, 0, err
			}
			defer res.Body.Close()
			if res.ProtoMajor != c.proto {
				t.Fatalf("HTTP/%d answered as %s", c.proto, res.Proto)
			}
			b, err := io.ReadAll(res.Body)
			return res.StatusCode, len(b), err
		}
		for _, size := range []int{1000, 100000} {
			o.set(cutting(size, "Cache-Control", "no-store"))
			code, got, err := get()
			n++
			if err == nil {
				t.Errorf("HTTP/%d, cut after %d bytes: complete %d answer with %d bytes", c.proto, size, code, got)
			}
			if ctxErr := context.DeadlineExceeded; err == ctxErr {
				t.Errorf("HTTP/%d: client left hanging", c.proto)
			}
		}
		// The next request on the same client works.
		o.set(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			io.WriteString(w, "whole")
		})
		code, got, err := get()
		n++
		if code != 200 || got != 5 || err != nil {
			t.Errorf("HTTP/%d after a cut: %d, %d bytes, %v", c.proto, code, got, err)
		}
	}
	waitFor(t, "in-flight requests to end", func() bool { return f.edge.InFlight() == 0 })
	ec, _ := f.edge.Telemetry()
	finished := uint64(0)
	for _, b := range ec.LatencyBuckets {
		finished += b
	}
	if ec.Requests != n || finished != n {
		t.Errorf("%d requests, %d finished, want %d", ec.Requests, finished, n)
	}
	if strings.Contains(logs.String(), "panic") {
		t.Errorf("logged as a crash: %s", logs)
	}
}

package publish

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// halfClose sends GET path over HTTP/1.1, closes its sending side and
// reads the answer.
func (f *pfix) halfClose(host, path string) (int, int, error) {
	c, err := net.Dial("tcp", f.srv.Listener.Addr().String())
	if err != nil {
		return 0, 0, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
	c.(*net.TCPConn).CloseWrite()
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return 0, 0, err
	}
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, len(b), err
}

// TestProxyHalfClosedClient: a client that closes its sending side after
// the request still gets the whole body, and an abort, never a clean end,
// when the origin breaks off.
func TestProxyHalfClosedClient(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", map[bool]string{true: "max-age=60", false: "no-store"}[strings.HasPrefix(r.URL.Path, "/cache")])
		if strings.HasPrefix(r.URL.Path, "/late") {
			time.Sleep(200 * time.Millisecond) // the half-close arrives before any answer
		}
		io.WriteString(w, strings.Repeat("x", 1000))
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
		if strings.HasSuffix(r.URL.Path, "cut") {
			panic(http.ErrAbortHandler)
		}
		io.WriteString(w, strings.Repeat("x", 1000))
	})
	f := newProxyFixture(t, "", proxyService(1, "a.example.test", "/", policy(60), upstream("o", o.URL)),
		proxyService(2, "b.example.test", "/", nil, upstream("o", o.URL)))
	for _, host := range []string{"a.example.test", "b.example.test"} {
		for _, p := range []string{"/x", "/late", "/cache"} {
			if code, n, err := f.halfClose(host, p); code != 200 || n != 2000 || err != nil {
				t.Errorf("%s%s: %d, %d of 2000 bytes, %v", host, p, code, n, err)
			}
		}
		if code, n, err := f.halfClose(host, "/cut"); err == nil {
			t.Errorf("%s: cut body looked complete: %d, %d bytes", host, code, n)
		}
	}
	// Several sharing one fill.
	n := o.count()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if code, n, err := f.halfClose("a.example.test", "/cache/shared"); code != 200 || n != 2000 || err != nil {
				t.Errorf("shared fill: %d, %d of 2000 bytes, %v", code, n, err)
			}
		})
	}
	wg.Wait()
	if o.count() != n+1 {
		t.Errorf("%d origin requests for one fill", o.count()-n)
	}
}

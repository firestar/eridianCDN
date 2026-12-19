package httpapi

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestAllowPlainServesBoth: one port answers TLS and plain HTTP, handlers
// can tell them apart, and a silent client does not block others.
func TestAllowPlainServesBoth(t *testing.T) {
	ts := httptest.NewUnstartedServer(nil) // only for its test certificate
	ts.StartTLS()
	cert := ts.TLS.Certificates[0]
	ts.Close()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			io.WriteString(w, "tls")
		} else {
			io.WriteString(w, "plain")
		}
	})
	s := &Server{Label: "sniff", Addr: "127.0.0.1:0", Handler: h, AllowPlain: true,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	for s.BoundAddr() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	addr := s.BoundAddr().String()
	// A client that connects and says nothing.
	idle, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	get := func(c *http.Client, u string) string {
		t.Helper()
		var res *http.Response
		var err error
		for i := 0; i < 50; i++ { // Run may still be starting
			if res, err = c.Get(u); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	if got := get(http.DefaultClient, "http://"+addr+"/"); got != "plain" {
		t.Errorf("plain: %q", got)
	}
	tc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	if got := get(tc, "https://"+addr+"/"); got != "tls" {
		t.Errorf("tls: %q", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

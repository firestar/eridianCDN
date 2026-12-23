package listenslot

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"eridian/internal/httpapi"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func accepts(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// start runs a slot serving tmpl on a first address and adds a second.
func start(t *testing.T, tmpl *httpapi.Server) (*Slot, string) {
	t.Helper()
	tmpl.Logger = slog.New(slog.DiscardHandler)
	s := HTTP(tmpl)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, freeAddr(t)) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-s.Started():
	case <-time.After(10 * time.Second):
		t.Fatal("slot did not start")
	}
	addr := freeAddr(t)
	if _, err := s.Add(addr); err != nil {
		t.Fatal(err)
	}
	return s, addr
}

// TestRemoveStopsAccepting: when Remove returns the address refuses
// connections and can be bound again at once, for every listener wrapper.
func TestRemoveStopsAccepting(t *testing.T) {
	for _, c := range []struct {
		name string
		tmpl *httpapi.Server
	}{
		{"plain", &httpapi.Server{}},
		{"tls", &httpapi.Server{TLSConfig: &tls.Config{}}},
		{"tls and plain", &httpapi.Server{TLSConfig: &tls.Config{}, AllowPlain: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.tmpl.Label, c.tmpl.Handler = c.name, http.NotFoundHandler()
			s, addr := start(t, c.tmpl)
			for i := range 100 {
				if !accepts(addr) {
					t.Fatalf("round %d: not accepting after Add", i)
				}
				s.Remove(addr)
				if accepts(addr) {
					t.Fatalf("round %d: still accepting after Remove", i)
				}
				if _, err := s.Add(addr); err != nil {
					t.Fatalf("round %d: add again: %v", i, err)
				}
			}
		})
	}
}

// TestRemoveFromHandler: a request may remove the listener serving it. It
// does not wait for itself or for other requests, and still gets its answer.
func TestRemoveFromHandler(t *testing.T) {
	var s *Slot
	var addr string
	hold, holding, took := make(chan struct{}), make(chan struct{}), make(chan time.Duration, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/hold", func(w http.ResponseWriter, r *http.Request) { close(holding); <-hold })
	mux.HandleFunc("/remove", func(w http.ResponseWriter, r *http.Request) {
		t0 := time.Now()
		s.Remove(addr)
		took <- time.Since(t0)
		if accepts(addr) {
			http.Error(w, "still accepting", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, "removed")
	})
	s, addr = start(t, &httpapi.Server{Label: "t", Handler: mux})
	held := make(chan error, 1)
	go func() {
		res, err := http.Get("http://" + addr + "/hold")
		if err == nil {
			res.Body.Close()
		}
		held <- err
	}()
	<-holding
	res, err := http.Get("http://" + addr + "/remove")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if d := <-took; d >= removeWait || res.StatusCode != 200 || string(b) != "removed" {
		t.Fatalf("Remove took %v, answer %d %q", d, res.StatusCode, b)
	}
	// The address is free while the other request still drains.
	if _, err := s.Add(addr); err != nil {
		t.Fatalf("add again during the drain: %v", err)
	}
	close(hold)
	if err := <-held; err != nil {
		t.Fatalf("request in flight: %v", err)
	}
}

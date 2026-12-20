package publish

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go/http3"
)

// H3 serves Handler over HTTP/3 (QUIC, UDP) on Addr for names with an
// http3 service (card 27; EdgeTLS.QUICConfig refuses other names). The
// edge advertises it with Alt-Svc on HTTPS responses.
type H3 struct {
	Addr    string
	TLS     *EdgeTLS
	Handler http.Handler
	Log     *slog.Logger
	// Bound, when set, is called once the UDP address is bound (card ST5).
	Bound func(net.Addr)

	bound atomic.Value // net.Addr
}

// BoundAddr is the UDP address actually bound (nil before Run listens).
func (h *H3) BoundAddr() net.Addr {
	a, _ := h.bound.Load().(net.Addr)
	return a
}

// Run listens and serves until ctx ends, then closes gracefully (bounded).
func (h *H3) Run(ctx context.Context) error {
	pc, err := net.ListenPacket("udp", h.Addr)
	if err != nil {
		return err
	}
	h.bound.Store(pc.LocalAddr())
	if h.Bound != nil {
		h.Bound(pc.LocalAddr())
	}
	srv := &http3.Server{Handler: h.Handler, TLSConfig: h.TLS.QUICConfig(), IdleTimeout: 120 * time.Second,
		ReadHeaderTimeout: 10 * time.Second, Logger: h.Log}
	if h.Log != nil {
		h.Log.Info("listening", "listener", "edge.http3", "addr", pc.LocalAddr().String())
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(pc) }()
	select {
	case err := <-errc:
		pc.Close()
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	srv.Close()
	pc.Close()
	if serr := <-errc; serr != nil && !errors.Is(serr, http.ErrServerClosed) && !errors.Is(serr, net.ErrClosed) && err == nil {
		err = serr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = nil
	}
	return err
}

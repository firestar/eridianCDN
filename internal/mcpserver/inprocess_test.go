package mcpserver

import (
	"context"
	"net/http"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestInProcessRawAndAborted: bytes and headers pass as they are, and a
// handler that cuts its answer off fails the call instead of the process.
func TestInProcessRawAndAborted(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/raw", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Test", "yes")
		_, _ = w.Write([]byte{0, 1, 2})
	})
	mux.HandleFunc("GET /api/v1/cut", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("half"))
		panic(http.ErrAbortHandler)
	})
	h := &HandlerController{API: mux, Attach: func(ctx context.Context) (context.Context, error) { return ctx, nil }}
	var raw RawAnswer
	if err := h.Call(context.Background(), Request{Path: "/api/v1/raw"}, &raw); err != nil || string(raw.Body) != "\x00\x01\x02" || raw.Header.Get("X-Test") != "yes" {
		t.Fatalf("raw %+v %v", raw, err)
	}
	raw = RawAnswer{}
	if err := h.Call(context.Background(), Request{Path: "/api/v1/cut"}, &raw); !IsCode(err, apiv1.CodeUnavailable) || raw.Body != nil {
		t.Fatalf("aborted %+v %v", raw, err)
	}
}

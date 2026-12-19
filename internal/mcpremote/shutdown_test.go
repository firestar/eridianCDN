package mcpremote_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"eridian/internal/mcpremote"
)

// TestBeginShutdownEndsEventStream: BeginShutdown ends an open standalone
// event stream (GET /mcp) at once, new GETs get 503 with Retry-After, and
// the call is idempotent and nil-safe.
func TestBeginShutdownEndsEventStream(t *testing.T) {
	// Nil-safe: controllers without remote MCP register a nil service.
	var none *mcpremote.Service
	none.BeginShutdown()

	f := newFixture(t, nil)
	ag := f.connect(f.owner(), "cluster.read")
	access, _ := ag.token(t)

	// A raw session of our own, so the stream below is the only GET on it.
	res, body := f.rawMCP(access, "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}`)
	sid := res.Header.Get("Mcp-Session-Id")
	if res.StatusCode != 200 || sid == "" {
		t.Fatalf("initialize: %d %s", res.StatusCode, body)
	}
	if res, body := f.rawMCP(access, sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); res.StatusCode != http.StatusAccepted {
		t.Fatalf("initialized: %d %s", res.StatusCode, body)
	}

	get := func(ctx context.Context) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+"/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		req.Header.Set("Mcp-Session-Id", sid)
		return f.srv.Client().Do(req)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != 200 {
		b, _ := io.ReadAll(stream.Body)
		t.Fatalf("event stream: %d %s", stream.StatusCode, b)
	}
	ended := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stream.Body)
		close(ended)
	}()
	select {
	case <-ended:
		t.Fatal("event stream ended before shutdown")
	case <-time.After(300 * time.Millisecond):
	}

	f.rm.BeginShutdown()
	f.rm.BeginShutdown() // idempotent
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("event stream still open after BeginShutdown")
	}

	again, err := get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again.Body.Close()
	if again.StatusCode != http.StatusServiceUnavailable || again.Header.Get("Retry-After") == "" {
		t.Fatalf("GET after shutdown: %d retry-after=%q", again.StatusCode, again.Header.Get("Retry-After"))
	}
	// POSTs (in-flight and new tool calls) are not cut off.
	if res, body := f.rawMCP(access, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); res.StatusCode != 200 {
		t.Fatalf("POST after shutdown: %d %s", res.StatusCode, body)
	}
}

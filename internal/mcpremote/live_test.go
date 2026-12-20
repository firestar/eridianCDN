package mcpremote

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"eridian/internal/config"
)

// TestLiveToggle (card ST2): with a Live source the routes are always
// mounted; they answer 404 while mcp.enabled is off and work once it is
// turned on, without a restart; turning it off closes the stream gate.
func TestLiveToggle(t *testing.T) {
	cur := &config.MCP{}
	s := New(Options{Live: func() *config.MCP { return cur }, PublicURL: "https://ctl.example.com"})
	if s == nil {
		t.Fatal("service missing with a live source")
	}
	mux := http.NewServeMux()
	s.Mount(mux, http.NotFoundHandler())
	get := func() int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ASMetadataPath, nil))
		return rec.Code
	}
	if c := get(); c != http.StatusNotFound {
		t.Fatalf("off: %d", c)
	}
	cur = &config.MCP{Enabled: true, AllowedOrigins: []string{"https://agent.example"}}
	s.Reconfigured()
	if c := get(); c != http.StatusOK {
		t.Fatalf("on: %d", c)
	}
	r := httptest.NewRequest(http.MethodPost, TokenPath, nil)
	r.Header.Set("Origin", "https://agent.example")
	if !s.originAllowed(r) {
		t.Fatal("live allowed origin refused")
	}
	off := s.offChan()
	cur = &config.MCP{}
	s.Reconfigured()
	select {
	case <-off:
	default:
		t.Fatal("turning MCP off did not end open streams")
	}
	if c := get(); c != http.StatusNotFound {
		t.Fatalf("off again: %d", c)
	}
	// Without Live and disabled, no service (unchanged behavior).
	if New(Options{Config: &config.MCP{}}) != nil {
		t.Fatal("static disabled service created")
	}
}

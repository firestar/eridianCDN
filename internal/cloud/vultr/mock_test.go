package vultr

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"eridian/internal/cloud"
	"eridian/internal/cloud/vultr/vultrmock"
)

// mockVultr wraps the shared Vultr API mock (also for tools/cloudfixture
// -mock-apis) with the test server it is served on. Nothing reaches Vultr.
type mockVultr struct {
	*vultrmock.Server
	srv *httptest.Server
	log *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newMock(t *testing.T) *mockVultr {
	t.Helper()
	s := vultrmock.New()
	m := &mockVultr{Server: s, srv: httptest.NewServer(s), log: &syncBuffer{}}
	t.Cleanup(m.srv.Close)
	return m
}

// provider returns an adapter on the mock with instant retries; its log
// goes to m.log (checked for secrets).
func (m *mockVultr) provider() *Provider {
	return New(Options{BaseURL: m.srv.URL + "/v2", HTTPClient: m.srv.Client(), Backoff: time.Millisecond,
		Sleep:  func(context.Context, time.Duration) error { return nil },
		Logger: slog.New(slog.NewTextHandler(m.log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
}

func testCred() cloud.Credential {
	return cloud.Credential{Ref: "vultr-test", Data: []byte(`{"api_token":"` + vultrmock.Key + `"}`)}
}

// The mock checks requests against its own copies of these API facts.
func TestMockMatchesAdapter(t *testing.T) {
	if vultrmock.TokenTag != TokenTag {
		t.Errorf("vultrmock token tag %q != adapter %q", vultrmock.TokenTag, TokenTag)
	}
}

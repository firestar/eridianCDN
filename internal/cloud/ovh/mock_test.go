package ovh

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"eridian/internal/cloud"
	"eridian/internal/cloud/ovh/ovhmock"
)

// mockOVH wraps the shared OVHcloud API mock (ovhmock, also meant for
// tools/cloudfixture -mock-apis) with the test server it is served on.
// Nothing reaches OVHcloud.
type mockOVH struct {
	*ovhmock.Server
	srv *httptest.Server
	log *syncBuf
}

type mockFail = ovhmock.Fail

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newMock(t *testing.T) *mockOVH {
	s := ovhmock.New()
	m := &mockOVH{Server: s, srv: httptest.NewServer(s), log: &syncBuf{}}
	s.URL = m.srv.URL
	t.Cleanup(m.srv.Close)
	return m
}

func fastSleep(ctx context.Context, d time.Duration) error {
	if d > 5*time.Millisecond {
		d = 5 * time.Millisecond // Retry-After and polls in tests
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// provider returns an adapter wired to the mock with fast retries and
// polls; it logs into m.log.
func (m *mockOVH) provider() *Provider {
	return New(Options{AuthURL: ovhmock.AuthURL(m.srv.URL), AllowLoopback: true, PriceBaseURL: ovhmock.PriceBaseURL(m.srv.URL),
		HTTPClient: m.srv.Client(), Backoff: time.Millisecond, Poll: time.Millisecond, CreateWait: 2 * time.Second, Sleep: fastSleep,
		Logger: slog.New(slog.NewTextHandler(m.log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
}

func (m *mockOVH) set(fn func(m *mockOVH)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

func credFor(user, subsidiary string) cloud.Credential {
	data := `{"user_name":"` + user + `","password":"` + ovhmock.Password + `","project_id":"` + ovhmock.ProjectID + `"`
	if subsidiary != "" {
		data += `,"subsidiary":"` + subsidiary + `"`
	}
	return cloud.Credential{Ref: "ovh-test", Data: []byte(data + "}")}
}

var goodCred = credFor(ovhmock.User, "IE")

// The mock checks requests against its own copies of these API facts.
func TestMockMatchesAdapter(t *testing.T) {
	for _, c := range [][2]any{{ovhmock.TokenKey, TokenKey}, {ovhmock.LockPrefix, LockPrefix}, {ovhmock.ManagedMarker, ManagedMarker},
		{ovhmock.UserDataLimit, UserDataLimit}, {ovhmock.DefaultGroup, DefaultGroup}, {ovhmock.CatalogPath, CatalogPath}} {
		if c[0] != c[1] {
			t.Errorf("ovhmock %v != adapter %v", c[0], c[1])
		}
	}
	for _, tok := range []string{"cprv_01J9ZK3Q5W7X8Y9A0B1C2D3E4F-1", "cprv_x-2-g3", "A_B..c", "cprv_" + string(make([]byte, 80))} {
		if n := lockName(tok); len(n) > 255 || !nameRe.MatchString(serverName(tok)) {
			t.Errorf("names of %q: %q %q", tok, serverName(tok), n)
		}
	}
}

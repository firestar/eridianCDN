package hetzner

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"eridian/internal/cloud"
	"eridian/internal/cloud/hetzner/hetznermock"
)

// mockHZ wraps the shared Hetzner Cloud API mock (hetznermock, also meant
// for tools/cloudfixture -mock-apis) with the test server it is served on.
// Nothing reaches Hetzner.
type mockHZ struct {
	*hetznermock.Server
	srv *httptest.Server
}

type mockFail = hetznermock.Fail

func newMock(t *testing.T) *mockHZ {
	s := hetznermock.New()
	m := &mockHZ{Server: s, srv: httptest.NewServer(s)}
	t.Cleanup(m.srv.Close)
	return m
}

// provider returns an adapter wired to the mock with fast retries and
// action polls.
func (m *mockHZ) provider() *Provider {
	return New(Options{BaseURL: hetznermock.Endpoint(m.srv.URL), HTTPClient: m.srv.Client(), Backoff: time.Millisecond,
		ActionPoll: time.Millisecond, ActionTimeout: 2 * time.Second,
		Sleep: func(ctx context.Context, d time.Duration) error {
			if d > 5*time.Millisecond {
				d = 5 * time.Millisecond // Retry-After in tests
			}
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}})
}

func (m *mockHZ) set(fn func(m *mockHZ)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

func testCred(token string) cloud.Credential {
	return cloud.Credential{Ref: "hz-test", Data: []byte(`{"api_token":"` + token + `"}`)}
}

var goodCred = testCred(hetznermock.Token)

// The mock checks requests against its own copies of these API facts.
func TestMockMatchesAdapter(t *testing.T) {
	for _, c := range [][2]any{{hetznermock.TokenLabel, TokenLabel}, {hetznermock.HeldLabel, HeldLabel}, {hetznermock.ManagedLabel, ManagedLabel},
		{hetznermock.NoLoginKeyName, NoLoginKeyName}, {hetznermock.UserDataLimit, UserDataLimit}} {
		if c[0] != c[1] {
			t.Errorf("hetznermock %v != adapter %v", c[0], c[1])
		}
	}
	for _, tok := range []string{"cprv_01J9ZK3Q5W7X8Y9A0B1C2D3E4F-1", "cprv_x-2-g3", "A_B..c", "cprv_" + string(make([]byte, 80))} {
		n := serverName(tok)
		if n != "" && !hetznermock.ValidServerName(n) {
			t.Errorf("server name %q of %q refused by the mock", n, tok)
		}
	}
	if !tokenRe.MatchString(hetznermock.Token) || !tokenRe.MatchString(hetznermock.ReadOnlyToken) {
		t.Error("mock tokens do not have the Hetzner token shape")
	}
}

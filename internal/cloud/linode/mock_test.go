package linode

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"eridian/internal/cloud"
	"eridian/internal/cloud/linode/linodemock"
)

// mockLinode wraps the shared in-process Linode API mock
// (internal/cloud/linode/linodemock, also for tools/cloudfixture
// -mock-apis) with the test server it is served on. Nothing reaches
// Akamai.
type mockLinode struct {
	*linodemock.Server
	srv *httptest.Server
}

type mockFail = linodemock.Fail

func newMock(t *testing.T) *mockLinode {
	t.Helper()
	s := linodemock.New()
	m := &mockLinode{Server: s, srv: httptest.NewServer(s)}
	t.Cleanup(m.srv.Close)
	return m
}

// provider returns an adapter wired to the mock with instant retries.
func (m *mockLinode) provider() *Provider {
	return New(Options{BaseURL: m.srv.URL + "/v4", HTTPClient: m.srv.Client(), Backoff: time.Millisecond,
		Sleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() }})
}

func (m *mockLinode) set(fn func(m *linodemock.Server)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m.Server)
}

func credFor(token string) cloud.Credential {
	return cloud.Credential{Ref: "linode-test", Data: []byte(`{"api_token":"` + token + `"}`)}
}

func testCred() cloud.Credential { return credFor(linodemock.FixtureToken) }

// The mock enforces its own copies of the documented API facts.
func TestMockMatchesAdapter(t *testing.T) {
	if linodemock.MaxUserData != MaxUserData || linodemock.MaxRuleAddresses != MaxRuleAddresses {
		t.Fatalf("limits: mock %d/%d adapter %d/%d", linodemock.MaxUserData, linodemock.MaxRuleAddresses, MaxUserData, MaxRuleAddresses)
	}
	for _, l := range []string{"usc-cloud-1-0a1b2c3d", "a", "ab", "abc", "-abc", "abc-", "a--b", "a__b", "a..b", "a.b_c-d",
		"x" + string(make([]byte, 0)) + "0123456789012345678901234567890123456789012345678901234567890123"} {
		if a, b := ValidLabel(l), linodemock.ValidLinodeLabel(l); a != b {
			t.Errorf("label %q: adapter %v, mock %v", l, a, b)
		}
	}
	for _, tok := range []string{"cp_01-1", "cp_0123456789abcdef-12-g3", ""} {
		if l := FirewallLabel(tok); !linodemock.ValidFirewallLabel(l) {
			t.Errorf("firewall label %q invalid", l)
		}
		if l := Label("node-1", tok); !linodemock.ValidLinodeLabel(l) {
			t.Errorf("linode label %q invalid", l)
		}
	}
}

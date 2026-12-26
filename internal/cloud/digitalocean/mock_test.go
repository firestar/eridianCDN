package digitalocean

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"eridian/internal/cloud"
	"eridian/internal/cloud/digitalocean/digitaloceanmock"
)

// mockDO serves the shared DigitalOcean API mock (also used by
// tools/cloudfixture -mock-apis) on a test server. Nothing reaches
// DigitalOcean.
type mockDO struct {
	*digitaloceanmock.Server
	srv *httptest.Server
}

type mockFail = digitaloceanmock.Fail

func newMock(t *testing.T) *mockDO {
	s := digitaloceanmock.New()
	m := &mockDO{Server: s, srv: httptest.NewServer(s)}
	t.Cleanup(m.srv.Close)
	return m
}

func noSleep(context.Context, time.Duration) error { return nil }

// provider returns an adapter wired to the mock without retry waits.
func (m *mockDO) provider() *Provider {
	return New(Options{BaseURL: m.srv.URL + "/v2", HTTPClient: m.srv.Client(), Backoff: time.Millisecond, Sleep: noSleep})
}

func testCred() cloud.Credential {
	return cloud.Credential{Ref: "do-test", Data: []byte(`{"api_token":"` + digitaloceanmock.Token + `"}`)}
}

// The mock checks requests against its own copies of these API facts.
func TestMockMatchesAdapter(t *testing.T) {
	for _, c := range [][2]string{{digitaloceanmock.TokenTagPrefix, TokenTagPrefix}, {digitaloceanmock.NodeTag, NodeTag},
		{digitaloceanmock.LockoutKeyName, LockoutKeyName}} {
		if c[0] != c[1] {
			t.Errorf("mock %q != adapter %q", c[0], c[1])
		}
	}
	if digitaloceanmock.MaxUserData != MaxUserData {
		t.Errorf("user data limit: mock %d adapter %d", digitaloceanmock.MaxUserData, MaxUserData)
	}
	for _, tok := range []string{"cprv_01J9ZK3-1", "a b/c?d", "x", string(make([]byte, 300))} {
		if tag := tokenTag(tok); !digitaloceanmock.ValidTag(tag) {
			t.Errorf("token tag %q is not a valid tag", tag)
		}
	}
	for _, n := range []string{"usc-cloud-1", "node_one", "-x-", "a.b"} {
		if name := dropletName(n, "tok"); !digitaloceanmock.ValidName(name) {
			t.Errorf("droplet name %q (from %q) is invalid", name, n)
		}
	}
	// Every scope an endpoint the adapter calls needs is listed (required
	// or optional), and every listed scope is needed by some endpoint.
	listed := append(RequiredScopes(), OptionalScopes()...)
	used := map[string]bool{}
	var all []string
	for _, scopes := range digitaloceanmock.Scope {
		all = append(all, scopes...)
	}
	for _, fields := range digitaloceanmock.Conditional {
		for _, s := range fields {
			all = append(all, s)
		}
	}
	for _, s := range all {
		used[s] = true
		if !slices.Contains(listed, s) {
			t.Errorf("mock endpoint scope %s missing from the adapter's lists", s)
		}
	}
	for _, s := range listed {
		if !used[s] {
			t.Errorf("scope %s is listed but no endpoint needs it", s)
		}
	}
}

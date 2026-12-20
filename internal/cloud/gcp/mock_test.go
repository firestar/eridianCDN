package gcp

import (
	"crypto/rsa"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"eridian/internal/cloud"
	"eridian/internal/cloud/gcp/gcpmock"
)

// mockGCP wraps the shared in-process OAuth / Compute Engine / Resource
// Manager / Billing Catalog mock (internal/cloud/gcp/gcpmock, also used by
// tools/cloudfixture -mock-apis) with the test server it is served on.
// Nothing reaches Google.
type mockGCP struct {
	*gcpmock.Server
	srv *httptest.Server
}

type (
	mockInst     = gcpmock.Inst
	mockFail     = gcpmock.Fail
	mockFirewall = gcpmock.Firewall
)

const (
	mockProject        = gcpmock.Project
	mockEmail          = gcpmock.Email
	mockKeyID          = gcpmock.KeyID
	mockPrivateProject = gcpmock.PrivateProject
)

var (
	mockSKU  = gcpmock.SKU
	mockSKUs = gcpmock.SKUs
	americas = gcpmock.Americas
)

func mockKey() (*rsa.PrivateKey, string) { return gcpmock.Key() }

// testCredJSON is a service account key file (fixture key generated per
// test run) with extra fields merged in.
func testCredJSON(extra map[string]any) []byte { return gcpmock.CredentialJSON(extra) }

func testCred(extra map[string]any) cloud.Credential {
	return cloud.Credential{Ref: "gcp-test", Data: testCredJSON(extra)}
}

func newMock(t *testing.T) *mockGCP {
	s := gcpmock.New()
	m := &mockGCP{Server: s, srv: httptest.NewServer(s)}
	s.URL = m.srv.URL
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockGCP) endpoint(service string) string { return gcpmock.Endpoint(m.srv.URL)(service) }

// provider returns an adapter wired to the mock with fast retries.
func (m *mockGCP) provider() *Provider {
	return New(Options{Endpoint: m.endpoint, Backoff: time.Millisecond, OpPoll: time.Millisecond, HTTPClient: m.srv.Client()})
}

func (m *mockGCP) count(action string) int             { return m.Count(action) }
func (m *mockGCP) instances() []mockInst               { return m.Instances() }
func (m *mockGCP) setStatus(zone, name, status string) { m.SetStatus(zone, name, status) }

func (m *mockGCP) set(fn func(m *mockGCP)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

// The mock checks requests against its own copies of these API facts.
func TestMockMatchesAdapter(t *testing.T) {
	for _, c := range [][2]string{{gcpmock.CloudPlatformScope, cloudPlatformScope}, {gcpmock.JWTBearerGrant, jwtBearerGrant},
		{gcpmock.ComputeServiceID, computeServiceID}, {gcpmock.ImageLabel, ImageLabel}} {
		if c[0] != c[1] {
			t.Errorf("gcpmock %q != adapter %q", c[0], c[1])
		}
	}
	if !slices.Equal(gcpmock.PublicProjects, PublicImageProjects()) {
		t.Errorf("gcpmock public projects %v != adapter %v", gcpmock.PublicProjects, PublicImageProjects())
	}
	for _, n := range []string{"eridian-peer-default", "a", "Bad", "x-"} {
		if a, b := gcpmock.ValidName(n), nameRe.MatchString(n); a != b {
			t.Errorf("name %q: gcpmock %v, adapter %v", n, a, b)
		}
	}
}

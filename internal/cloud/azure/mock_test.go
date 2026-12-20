package azure

import (
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"eridian/internal/cloud"
	"eridian/internal/cloud/azure/azuremock"
)

// mockAzure wraps the shared in-process Entra ID / ARM / Retail Prices
// mock (internal/cloud/azure/azuremock, also used by tools/cloudfixture
// -mock-apis) with the test server it is served on. Nothing reaches Azure.
type mockAzure struct {
	*azuremock.Server
	srv *httptest.Server
}

type (
	mockFail       = azuremock.Fail
	mockDeployment = azuremock.Deployment
)

const (
	mockTenant   = azuremock.Tenant
	mockClient   = azuremock.Client
	mockSecret   = azuremock.Secret
	mockSub      = azuremock.Sub
	mockSub2     = azuremock.Sub2
	mockRG       = azuremock.RG
	mockAccess   = azuremock.AccessToken
	ubuntuURN    = azuremock.UbuntuURN
	armURN       = azuremock.ArmURN
	windowsURN   = azuremock.WindowsURN
	netWE        = azuremock.NetWE
	galleryID    = azuremock.GalleryID
	galleryDefID = azuremock.GalleryDefID
)

func testCred(extra string) cloud.Credential {
	return cloud.Credential{Ref: "azure-test", Data: azuremock.CredentialJSON(extra)}
}

func newMock(t *testing.T) *mockAzure {
	s := azuremock.New()
	s.Errorf = t.Errorf
	m := &mockAzure{Server: s, srv: httptest.NewServer(s)}
	s.URL = m.srv.URL
	t.Cleanup(m.srv.Close)
	return m
}

var testKey = func() ssh.PublicKey {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEFvVXxSFnUjOXdvFB8I1pSW7Hy2Pr7dgUiEZFJ6aPgp eridian-test"))
	if err != nil {
		panic(err)
	}
	return k
}()

// provider returns an adapter wired to the mock with fast retries and
// polling.
func (m *mockAzure) provider() *Provider {
	return New(Options{LoginURL: m.srv.URL + "/login", ManagementURL: m.srv.URL + "/arm", PricesURL: m.srv.URL + "/prices",
		HTTPClient: m.srv.Client(), Backoff: time.Millisecond, PollInterval: time.Millisecond, MaxPoll: 5 * time.Millisecond,
		GenerateKey: func() (ssh.PublicKey, error) { return testKey, nil }})
}

func (m *mockAzure) set(fn func(m *mockAzure)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

func (m *mockAzure) count(op string) int                    { return m.Count(op) }
func (m *mockAzure) deployment(name string) *mockDeployment { return m.Deployment(name) }
func (m *mockAzure) resourceNames() []string                { return m.ResourceNames() }
func (m *mockAzure) rgPath() string                         { return m.RGPath() }
func (m *mockAzure) resPath(typ, name string) string        { return m.ResPath(typ, name) }

// The mock checks token requests against its own copy of the scope.
func TestMockMatchesAdapter(t *testing.T) {
	if azuremock.ManagementScope != managementScope {
		t.Fatalf("azuremock scope %q != adapter %q", azuremock.ManagementScope, managementScope)
	}
}

package aws

import (
	"net/http/httptest"
	"testing"
	"time"

	"eridian/internal/cloud/aws/awsmock"
)

// mockAWS wraps the shared in-process EC2/STS/SSM/Price List mock
// (internal/cloud/aws/awsmock, also used by tools/cloudfixture
// -mock-apis) with the test server it is served on. Nothing reaches AWS.
type mockAWS struct {
	*awsmock.Server
	srv *httptest.Server
}

type (
	mockInst = awsmock.Inst
	mockFail = awsmock.Fail
)

const (
	mockAccessKey = awsmock.AccessKey
	mockSecret    = awsmock.Secret
	mockAccount   = awsmock.Account
	mockOther     = awsmock.OtherAccount

	amiOld      = awsmock.AMIOld
	amiUbuntu   = awsmock.AMIUbuntu
	amiArm      = awsmock.AMIArm
	amiJammy    = awsmock.AMIJammy
	amiDebian   = awsmock.AMIDebian
	amiDebArm   = awsmock.AMIDebArm
	amiAL2023   = awsmock.AMIAL2023
	amiAL2023A  = awsmock.AMIAL2023A
	amiRHEL     = awsmock.AMIRHEL
	amiRocky    = awsmock.AMIRocky
	amiAlma     = awsmock.AMIAlma
	amiSLES     = awsmock.AMISLES
	amiSLESBYOS = awsmock.AMISLESBYOS
	amiWindows  = awsmock.AMIWindows
	amiSelf     = awsmock.AMISelf
	amiSelfRaw  = awsmock.AMISelfRaw
	amiShared   = awsmock.AMIShared
	amiMarket   = awsmock.AMIMarket
	amiI386     = awsmock.AMII386
	subnetUSE   = awsmock.SubnetUSE
	subnetNAT   = awsmock.SubnetNAT
	subnetIso   = awsmock.SubnetIso
	subnetFRA   = awsmock.SubnetFRA
	vpcUSE      = awsmock.VPCUSE
	vpcFRA      = awsmock.VPCFRA
)

func winAMI(year, edition string) string { return awsmock.WinAMI(year, edition) }

func newMock(t *testing.T) *mockAWS {
	s := awsmock.New()
	m := &mockAWS{Server: s, srv: httptest.NewServer(s)}
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockAWS) endpoint(service, region string) string {
	return awsmock.Endpoint(m.srv.URL)(service, region)
}

// provider returns an adapter wired to the mock with fast retries.
func (m *mockAWS) provider() *Provider {
	return New(Options{Endpoint: m.endpoint, Backoff: time.Millisecond, HTTPClient: m.srv.Client()})
}

func (m *mockAWS) count(action string) int               { return m.Count(action) }
func (m *mockAWS) instances() []mockInst                 { return m.Instances() }
func (m *mockAWS) setState(id, state string)             { m.SetState(id, state) }
func (m *mockAWS) group(vpc, name string) *awsmock.Group { return m.Group(vpc, name) }
func (m *mockAWS) addGroup(region, vpc, name string, ports []int) *awsmock.Group {
	return m.AddGroup(region, vpc, name, ports)
}

func (m *mockAWS) set(fn func(m *mockAWS)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

// The mock checks requests against its own copies of these API facts.
func TestMockMatchesAdapter(t *testing.T) {
	for _, c := range [][2]string{{awsmock.EC2Version, ec2Version}, {awsmock.STSVersion, stsVersion},
		{awsmock.ProbeImageParam, probeImageParam}, {awsmock.ImageTag, ImageTag},
		{awsmock.OwnerCanonical, ownerCanonical}, {awsmock.OwnerDebian, ownerDebian}, {awsmock.OwnerAmazon, ownerAmazon},
		{awsmock.OwnerRedHat, ownerRedHat}, {awsmock.OwnerRocky, ownerRocky}, {awsmock.OwnerAlma, ownerAlma}, {awsmock.OwnerSUSE, ownerSUSE}} {
		if c[0] != c[1] {
			t.Errorf("awsmock %q != adapter %q", c[0], c[1])
		}
	}
}

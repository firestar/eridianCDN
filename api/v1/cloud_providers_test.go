package v1

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// Contract v49: one registry describes every provider.
func TestCloudProviderRegistry(t *testing.T) {
	// 1.4.0 (card B7): every budget adapter is built and offered.
	for _, p := range []CloudProvider{CloudHetzner, CloudDigitalOcean, CloudVultr, CloudLinode, CloudOVH} {
		if s, _ := CloudProviderSpecOf(p); !s.Built {
			t.Errorf("%s is not built", p)
		}
	}
	want := []CloudProvider{CloudAWS, CloudAzure, CloudGCP, CloudHetzner, CloudDigitalOcean, CloudVultr, CloudLinode, CloudOVH, CloudFake}
	var got []CloudProvider
	for _, s := range CloudProviderSpecs() {
		got = append(got, s.ID)
		if s.Label == "" || s.Region == "" || s.Regions == "" || s.Caps.HostKey == "" || s.Caps.Currency == "" {
			t.Errorf("%s: incomplete spec %+v", s.ID, s)
		}
		if !s.Test && (s.CredentialKind != "cloud."+string(s.ID) || s.NewSecret == nil) {
			t.Errorf("%s: kind %q secret %v", s.ID, s.CredentialKind, s.NewSecret != nil)
		}
		if s.Caps.FirewallKind != "" && !s.Caps.FirewallKind.Valid() {
			t.Errorf("%s: firewall kind %q", s.ID, s.Caps.FirewallKind)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("registry order %v, want %v", got, want)
	}
	// Budget adapters are offered, with a kind, only once their card set
	// Built (B0: none; B1 onwards: one per finished adapter).
	wantOffered := []CloudProvider{CloudAWS, CloudAzure, CloudGCP}
	for _, p := range []CloudProvider{CloudHetzner, CloudDigitalOcean, CloudVultr, CloudLinode, CloudOVH} {
		if s, _ := CloudProviderSpecOf(p); s.Built {
			wantOffered = append(wantOffered, p)
		}
	}
	if off := OfferedCloudProviders(false); !slices.Equal(off, wantOffered) {
		t.Fatalf("offered %v, want %v", off, wantOffered)
	}
	if off := OfferedCloudProviders(true); off[len(off)-1] != CloudFake {
		t.Fatalf("tests should offer fake: %v", off)
	}
	for _, p := range []CloudProvider{CloudHetzner, CloudDigitalOcean, CloudVultr, CloudLinode, CloudOVH} {
		s, _ := CloudProviderSpecOf(p)
		if s.Caps.Windows || !s.Caps.IncludedDisk {
			t.Errorf("%s: windows=%v included=%v", p, s.Caps.Windows, s.Caps.IncludedDisk)
		}
		kind, ok := CloudProviderOfKind("cloud." + string(p))
		if s.Built != (CloudCredentialKind(p) == "cloud."+string(p)) || s.Built != ok || (ok && kind != p) {
			t.Errorf("%s: built=%v kind=%q resolves=%v", p, s.Built, CloudCredentialKind(p), ok)
		}
	}
	wasBuilt := slices.Contains(wantOffered, CloudHetzner)
	restore := OverrideCloudProviderBuilt(CloudHetzner, false)
	if CloudCredentialKind(CloudHetzner) != "" || slices.Contains(OfferedCloudProviders(false), CloudHetzner) {
		t.Fatal("unbuilt flag not honoured")
	}
	restore()
	restore = OverrideCloudProviderBuilt(CloudHetzner, true)
	if CloudCredentialKind(CloudHetzner) != CredentialKindHetzner || !slices.Contains(OfferedCloudProviders(false), CloudHetzner) {
		t.Fatal("built flag not honoured")
	}
	if p, ok := CloudProviderOfKind(CredentialKindHetzner); !ok || p != CloudHetzner {
		t.Fatal("kind does not resolve once built")
	}
	restore()
	if (CloudCredentialKind(CloudHetzner) != "") != wasBuilt {
		t.Fatal("restore failed")
	}
	// Words and kinds of the existing providers are unchanged.
	for p, w := range map[CloudProvider]string{CloudAWS: "regions", CloudAzure: "locations", CloudGCP: "zones", CloudHetzner: "locations"} {
		if _, got := CloudRegionWords(p); got != w {
			t.Errorf("%s: %s", p, got)
		}
	}
	for p, k := range map[CloudProvider]string{CloudAWS: CredentialKindAWS, CloudAzure: CredentialKindAzure, CloudGCP: CredentialKindGCP, CloudFake: ""} {
		if CloudCredentialKind(p) != k {
			t.Errorf("%s kind %q", p, CloudCredentialKind(p))
		}
	}
	// Host key modes: console for AWS/GCP (unchanged), first_use for
	// Azure (decided in v49), generated where no console can be read.
	for p, m := range map[CloudProvider]string{CloudAWS: HostKeyConsole, CloudGCP: HostKeyConsole, CloudAzure: HostKeyFirstUse,
		CloudHetzner: HostKeyGenerated, CloudDigitalOcean: HostKeyGenerated, CloudVultr: HostKeyGenerated, CloudLinode: HostKeyGenerated, CloudOVH: HostKeyConsole} {
		if s, _ := CloudProviderSpecOf(p); s.Caps.HostKey != m {
			t.Errorf("%s host key %s, want %s", p, s.Caps.HostKey, m)
		}
	}
}

func TestCloudTokenSecrets(t *testing.T) {
	good := map[CloudProvider]string{
		CloudHetzner:      strings.Repeat("aB3", 21) + "x",
		CloudDigitalOcean: "dop_v1_" + strings.Repeat("0a", 32),
		CloudVultr:        strings.Repeat("A1", 18),
		CloudLinode:       strings.Repeat("f0", 32),
	}
	for p, tok := range good {
		s := NewCloudSecret(p)
		if err := json.Unmarshal([]byte(`{"api_token":"  `+tok+` "}`), s); err != nil {
			t.Fatal(err)
		}
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", p, err)
		}
		if s.(*CloudTokenSecret).APIToken != tok {
			t.Errorf("%s: token not trimmed", p)
		}
		for _, bad := range []string{"", "short", tok + " x", strings.Repeat("z", MaxCloudAPIToken+1)} {
			b := NewCloudTokenSecret(p)
			b.APIToken = bad
			err := b.Validate()
			if CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != "data.api_token" {
				t.Errorf("%s %q: %v", p, bad, err)
			}
			if bad != "" && len(bad) > 6 && strings.Contains(err.Error(), bad) {
				t.Errorf("%s: error carries the token", p)
			}
		}
	}
	// Another provider's token shape is refused with that provider's hint.
	b := NewCloudTokenSecret(CloudVultr)
	b.APIToken = good[CloudLinode]
	if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "Vultr API key") {
		t.Fatalf("vultr took a linode token: %v", err)
	}
}

func TestCloudOVHSecret(t *testing.T) {
	ok := func() *CloudOVHSecret {
		return &CloudOVHSecret{UserName: "user-AbCdEf123456", Password: "correct horse battery", ProjectID: strings.Repeat("ab", 16)}
	}
	s := ok()
	if err := s.Validate(); err != nil || s.AuthEndpoint() != DefaultOVHAuthURL {
		t.Fatalf("%v %s", err, s.AuthEndpoint())
	}
	s = ok()
	s.AuthURL = DefaultOVHAuthURL + "/"
	if err := s.Validate(); err != nil || s.AuthURL != "" {
		t.Fatalf("default auth URL must be stored empty: %v %q", err, s.AuthURL)
	}
	s = ok()
	s.AuthURL = "https://auth.cloud.ovh.us/v3"
	if err := s.Validate(); err != nil || s.AuthEndpoint() != "https://auth.cloud.ovh.us/v3" {
		t.Fatalf("US auth URL: %v", err)
	}
	// The password can only go to an OVHcloud Keystone host.
	for _, u := range []string{"http://auth.cloud.ovh.net/v3", "https://auth.cloud.ovh.net.evil.example/v3", "https://evil.example/v3",
		"https://auth.cloud.ovh.net@evil.example/v3", "https://auth.cloud.ovh.net/v3?x=1", "https://AUTH.cloud.ovh.net/v2.0"} {
		s := ok()
		s.AuthURL = u
		if err := s.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != "data.auth_url" {
			t.Errorf("%s accepted: %v", u, err)
		}
	}
	for field, mut := range map[string]func(*CloudOVHSecret){
		"data.user_name":  func(s *CloudOVHSecret) { s.UserName = "admin" },
		"data.password":   func(s *CloudOVHSecret) { s.Password = "short" },
		"data.project_id": func(s *CloudOVHSecret) { s.ProjectID = "my-project" },
	} {
		s := ok()
		mut(s)
		err := s.Validate()
		if CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != field || strings.Contains(err.Error(), "correct horse") {
			t.Errorf("%s: %v", field, err)
		}
	}
}

func TestCurrencyRates(t *testing.T) {
	for in, want := range map[string]int64{"1": 1_000_000, "1.08": 1_080_000, "0.000001": 1, "0.92": 920_000, "1000000": 1_000_000_000_000} {
		if got, err := ParseCurrencyRate(in); err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "0", "0.0", "-1", "1.0000001", "1e3", "1,08", " 1", "1000001", "abc"} {
		if _, err := ParseCurrencyRate(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, c := range []struct{ native, ppm, want int64 }{
		{4_590_000, 1_100_000, 5_049_000}, {1, 500_000, 1}, {1, 499_999, 0}, {3_333_333, 1_080_000, 3_600_000}, {0, 1_080_000, 0},
	} {
		if got, ok := ConvertToUSDMicros(c.native, c.ppm); !ok || got != c.want {
			t.Errorf("%d at %d: %d", c.native, c.ppm, got)
		}
	}
	if _, ok := ConvertToUSDMicros(1<<62, 1_000_000_000_000); ok {
		t.Error("overflow not detected")
	}
	s := DefaultCloudSettings()
	s.CurrencyRates = map[string]string{"EUR": "1.08", "GBP": "1.27"}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if r, ppm, ok := s.RateFor("EUR"); !ok || r != "1.08" || ppm != 1_080_000 {
		t.Fatal(r, ppm, ok)
	}
	if _, _, ok := s.RateFor("CAD"); ok {
		t.Fatal("CAD has no rate")
	}
	for field, rates := range map[string]map[string]string{
		"currency_rates":     {"USD": "1"},
		"currency_rates.EUR": {"EUR": "x"},
	} {
		s := DefaultCloudSettings()
		s.CurrencyRates = rates
		if err := s.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != field {
			t.Errorf("%v: %v", rates, err)
		}
	}
	s.CurrencyRates = map[string]string{"eur": "1"}
	if err := s.Validate(); err == nil {
		t.Error("lowercase code accepted")
	}
	// Additive: a v1 settings document without rates still decodes.
	var old CloudSettings
	if err := json.Unmarshal([]byte(`{"schema":"eridian.cloud_settings/v1","revision":2,"high_cost_threshold_usd_micros":1,"catalog_ttl_seconds":600,"price_ttl_seconds":86400}`), &old); err != nil || old.CurrencyRates != nil {
		t.Fatal(err)
	}
}

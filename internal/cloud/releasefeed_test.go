package cloud

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"eridian/internal/config"
)

// TestReleaseFeed: packages of this version are offered only after the
// signed SHA256SUMS verifies against a configured key; custom packages
// take precedence per platform and format.
func TestReleaseFeed(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	sums := []byte(strings.Repeat("a", 64) + "  eridian_1.2.3_amd64.deb\n" + strings.Repeat("b", 64) + "  Eridian-Node-1.2.3-x64.msi\n" +
		strings.Repeat("c", 64) + "  eridian-1.2.3-linux-amd64.tar.gz\n")
	sig := ed25519.Sign(priv, sums)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download/1.2.3/SHA256SUMS":
			_, _ = w.Write(sums)
		case "/download/1.2.3/SHA256SUMS.ed25519.sig":
			_, _ = w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	key := func(k ed25519.PublicKey) string { return "ed25519:" + base64.StdEncoding.EncodeToString(k) }
	keys := []string{key(other)}
	f := &ReleaseFeed{Version: "1.2.3", Base: func() string { return srv.URL + "/download" }, Keys: func() []string { return keys }}
	ctx := context.Background()
	if err := f.Refresh(ctx); err == nil || !strings.Contains(f.Status(), "does not verify") {
		t.Fatalf("wrong key accepted: %v %s", err, f.Status())
	}
	keys = []string{key(other), key(pub)}
	if err := f.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	pk := f.Packages()
	if len(pk) != 2 || pk[0].SHA256 == "" || !strings.HasPrefix(pk[0].URL, srv.URL+"/download/1.2.3/") {
		t.Fatalf("packages %+v", pk)
	}
	// Dev builds and missing keys turn the feed off.
	if (&ReleaseFeed{Version: "0.0.0-dev", Base: f.Base, Keys: f.Keys}).Packages() != nil {
		t.Fatal("dev build offered feed packages")
	}
	var nilFeed *ReleaseFeed
	if nilFeed.Packages() != nil || nilFeed.Status() != "" {
		t.Fatal("nil feed")
	}
	// Custom packages win for their platform and format.
	s := &Service{opts: Options{Feed: f, Live: func() *config.Cloud {
		return &config.Cloud{Packages: []config.CloudPackage{{OS: "linux", Arch: "amd64", URL: "https://pkg.example/custom_amd64.deb", SHA256: strings.Repeat("d", 64)}}}
	}}}
	got := s.packages()
	if len(got) != 2 || got[0].URL != "https://pkg.example/custom_amd64.deb" || got[1].Format != "msi" {
		t.Fatalf("merged %+v", got)
	}
}

// TestReleaseFeedPrereleaseRPM (B8 follow-up): the feed of a pre-release
// offers the rpm under the name tools/mkpkg writes
// (eridian-1.4.0-rc1.x86_64.rpm, release = the pre-release suffix), not
// eridian-1.4.0-rc1-1.x86_64.rpm. Same table as mkpkg TestRPMFileName.
func TestReleaseFeedPrereleaseRPM(t *testing.T) {
	for v, want := range map[string]string{"1.4.0": "1.4.0-1", "1.4.0-rc1": "1.4.0-rc1", "1.4.0-rc-1": "1.4.0-rc.1"} {
		if got := rpmVersionRelease(v); got != want {
			t.Errorf("%s: %s, want %s", v, got, want)
		}
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sums := []byte(strings.Repeat("a", 64) + "  eridian_1.4.0-rc1_amd64.deb\n" +
		strings.Repeat("b", 64) + "  eridian-1.4.0-rc1.x86_64.rpm\n" +
		strings.Repeat("c", 64) + "  eridian-1.4.0-rc1.aarch64.rpm\n")
	sig := ed25519.Sign(priv, sums)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/d/1.4.0-rc1/SHA256SUMS":
			_, _ = w.Write(sums)
		case "/d/1.4.0-rc1/SHA256SUMS.ed25519.sig":
			_, _ = w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	keys := []string{"ed25519:" + base64.StdEncoding.EncodeToString(pub)}
	f := &ReleaseFeed{Version: "1.4.0-rc1", Base: func() string { return srv.URL + "/d" }, Keys: func() []string { return keys }}
	if err := f.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	rpms := map[string]string{}
	for _, p := range f.Packages() {
		if p.Format == "rpm" {
			rpms[p.Arch] = p.URL
		}
	}
	if rpms["amd64"] != srv.URL+"/d/1.4.0-rc1/eridian-1.4.0-rc1.x86_64.rpm" || rpms["arm64"] != srv.URL+"/d/1.4.0-rc1/eridian-1.4.0-rc1.aarch64.rpm" {
		t.Fatalf("rc rpms not offered: %+v", f.Packages())
	}
}

// TestReleaseFeedURLRule (B8 follow-up): the feed URL follows
// config.CheckFetchURL like cloud.packages: loopback http only.
func TestReleaseFeedURLRule(t *testing.T) {
	f := &ReleaseFeed{Version: "1.4.0"}
	for _, base := range []string{"http://127.0.0.1.example.com/d", "http://pkg.example.internal/d", "ftp://127.0.0.1/d"} {
		if _, err := f.fetch(context.Background(), base, nil); err == nil || !strings.HasPrefix(err.Error(), "the feed URL must") {
			t.Errorf("%s: %v", base, err)
		}
	}
	for _, base := range []string{"http://127.0.0.1:1/d", "http://[::1]:1/d"} {
		if config.CheckFetchURL(base) != nil {
			t.Errorf("%s refused by config.CheckFetchURL", base)
		}
		if _, err := f.fetch(context.Background(), base, nil); err != nil && strings.HasPrefix(err.Error(), "the feed URL must") {
			t.Errorf("%s refused by the feed: %v", base, err)
		}
	}
}

// TestConcurrencyLive: the worker gate follows the live setting.
func TestConcurrencyLive(t *testing.T) {
	n := 3
	s := &Service{opts: Options{Live: func() *config.Cloud { return &config.Cloud{Concurrency: n} }}}
	if s.concurrency() != 3 {
		t.Fatal(s.concurrency())
	}
	n = 40
	if s.concurrency() != 40 {
		t.Fatal(s.concurrency())
	}
	n = 0
	if s.concurrency() != config.DefaultCloudConcurrency {
		t.Fatal(s.concurrency())
	}
}

// TestTrustedReleaseKeys: the official key is always first and trusted
// (stock images get feed packages without setup); extra keys are added
// once, blanks dropped.
func TestTrustedReleaseKeys(t *testing.T) {
	if _, err := config.ParseTrustedKey(OfficialReleaseKey); err != nil {
		t.Fatalf("official key does not parse: %v", err)
	}
	if got := TrustedReleaseKeys(nil); len(got) != 1 || got[0] != OfficialReleaseKey {
		t.Fatalf("no extra keys: %v", got)
	}
	got := TrustedReleaseKeys([]string{" ", OfficialReleaseKey, "ed25519:x", "ed25519:x"})
	if strings.Join(got, ",") != OfficialReleaseKey+",ed25519:x" {
		t.Fatalf("merged: %v", got)
	}
	f := &ReleaseFeed{Version: "1.2.3", Base: func() string { return "https://eridian.cloud/download" },
		Keys: func() []string { return TrustedReleaseKeys(nil) }}
	if ok, why := f.enabled(); !ok {
		t.Fatalf("feed off with only the official key: %s", why)
	}
}

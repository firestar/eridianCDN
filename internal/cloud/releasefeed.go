package cloud

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"eridian/internal/config"
)

// OfficialReleaseKey is the public half of the Eridian release signing key
// (eridian-release.pub on eridian.cloud/download). It is always trusted for
// the release feed so stock images work without setup; the
// cloud.release_keys setting adds keys (rotation, own builds).
const OfficialReleaseKey = "ed25519:NSY6DVgr4pmOiekSYL4vdv8l403CR7nqDoIuQk/fy1A="

// TrustedReleaseKeys is the official key followed by the configured extra
// keys, without duplicates.
func TrustedReleaseKeys(extra []string) []string {
	out := []string{OfficialReleaseKey}
	for _, k := range extra {
		if k = strings.TrimSpace(k); k != "" && !contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ReleaseFeed offers first-boot packages from the signed release feed
// (card ST2): <base>/<version>/SHA256SUMS, signed by an Ed25519 release
// key (SHA256SUMS.ed25519.sig, raw 64-byte signature). Only packages of
// this controller's own version are offered, each by its https URL and
// the digest from the verified SHA256SUMS. Nothing is offered until the
// signature verifies against one of the configured keys.
type ReleaseFeed struct {
	// Version is this controller's release version ("" or a dev build:
	// the feed is off).
	Version string
	// Base and Keys are read on every refresh (runtime settings
	// cloud.release_feed_url and cloud.release_keys).
	Base func() string
	Keys func() []string
	// Client fetches (default: 30 s timeout).
	Client *http.Client
	// TTL is how long a fetched list is used (default 1 h; failures retry
	// after a tenth of it).
	TTL    time.Duration
	Logger *slog.Logger

	mu       sync.Mutex
	key      string // base + keys the cache was fetched for
	pkgs     []Package
	at       time.Time
	status   string
	fetching bool
}

// Feed file names of version v.
func feedFiles(v string) map[string]Package {
	rpm := "eridian-" + rpmVersionRelease(v)
	return map[string]Package{
		"eridian_" + v + "_amd64.deb":    {OS: "linux", Arch: "amd64", Format: "deb"},
		"eridian_" + v + "_arm64.deb":    {OS: "linux", Arch: "arm64", Format: "deb"},
		rpm + ".x86_64.rpm":              {OS: "linux", Arch: "amd64", Format: "rpm"},
		rpm + ".aarch64.rpm":             {OS: "linux", Arch: "arm64", Format: "rpm"},
		"Eridian-Node-" + v + "-x64.msi": {OS: "windows", Arch: "amd64", Format: "msi"},
	}
}

// rpmVersionRelease is the "version-release" part of the rpm file name
// tools/mkpkg writes (Spec.upstreamRelease, B8 follow-up): a final
// version gets release 1 (1.4.0 -> 1.4.0-1), a pre-release keeps its
// suffix as the release with further dashes made dots (1.4.0-rc1 ->
// 1.4.0-rc1, 1.4.0-rc-1 -> 1.4.0-rc.1). Before, the feed expected
// eridian-1.4.0-rc1-1.x86_64.rpm, so rc rpms were never offered.
func rpmVersionRelease(v string) string {
	if up, rel, ok := strings.Cut(v, "-"); ok && rel != "" {
		return up + "-" + strings.ReplaceAll(rel, "-", ".")
	}
	return v + "-1"
}

func (f *ReleaseFeed) cacheKey() (string, string, []string) {
	base := strings.TrimRight(f.Base(), "/")
	keys := f.Keys()
	return base + "|" + strings.Join(keys, ","), base, keys
}

func (f *ReleaseFeed) enabled() (bool, string) {
	switch {
	case f == nil:
		return false, ""
	case f.Version == "" || strings.Contains(f.Version, "dev"):
		return false, "The signed release feed is not used by development builds."
	case f.Base == nil || f.Base() == "":
		return false, "The signed release feed is off (no feed URL)."
	case f.Keys == nil || len(f.Keys()) == 0:
		return false, "The signed release feed is off until release signing keys are set in Settings > Cloud provisioning."
	}
	return true, ""
}

// Packages returns the verified feed packages (nil-safe). A stale or
// missing list is refreshed in the background; the call never waits.
func (f *ReleaseFeed) Packages() []Package {
	if ok, _ := f.enabled(); !ok {
		return nil
	}
	key, _, _ := f.cacheKey()
	f.mu.Lock()
	defer f.mu.Unlock()
	ttl := f.ttl()
	if f.key != key {
		f.pkgs, f.at, f.status = nil, time.Time{}, "Loading the signed release feed…"
	}
	retry := ttl
	if f.pkgs == nil {
		retry = ttl / 10
	}
	if !f.fetching && time.Since(f.at) > retry {
		f.fetching = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_ = f.Refresh(ctx)
		}()
	}
	if f.key != key {
		return nil
	}
	return append([]Package(nil), f.pkgs...)
}

func (f *ReleaseFeed) ttl() time.Duration {
	if f.TTL > 0 {
		return f.TTL
	}
	return time.Hour
}

// Status describes the feed for readiness checks.
func (f *ReleaseFeed) Status() string {
	if ok, why := f.enabled(); !ok {
		return why
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

// Refresh fetches and verifies the feed now.
func (f *ReleaseFeed) Refresh(ctx context.Context) error {
	key, base, keys := f.cacheKey()
	pkgs, err := f.fetch(ctx, base, keys)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetching = false
	f.key, f.at = key, time.Now()
	if err != nil {
		f.pkgs, f.status = nil, "The signed release feed could not be used: "+err.Error()
		if f.Logger != nil {
			f.Logger.Warn("release feed", "err", err)
		}
		return err
	}
	f.pkgs = pkgs
	f.status = fmt.Sprintf("%d packages of version %s are offered from the signed release feed.", len(pkgs), f.Version)
	return nil
}

func (f *ReleaseFeed) get(ctx context.Context, u string, max int64) ([]byte, error) {
	c := f.Client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: unreachable", u)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %d", u, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, max))
}

func (f *ReleaseFeed) fetch(ctx context.Context, base string, keys []string) ([]Package, error) {
	// Same rule as cloud.packages (config.CheckFetchURL): https, or http to
	// a loopback host only. A prefix check let http://127.0.0.1.example
	// through and refused http://[::1] (B8 follow-up).
	if err := config.CheckFetchURL(base); err != nil {
		return nil, fmt.Errorf("the feed URL %v", err)
	}
	dir := base + "/" + f.Version + "/"
	sums, err := f.get(ctx, dir+"SHA256SUMS", 1<<20)
	if err != nil {
		return nil, err
	}
	sig, err := f.get(ctx, dir+"SHA256SUMS.ed25519.sig", 1024)
	if err != nil {
		return nil, err
	}
	verified := false
	for _, k := range keys {
		pub, err := config.ParseTrustedKey(k)
		if err == nil && len(sig) == ed25519.SignatureSize && ed25519.Verify(pub, sums, sig) {
			verified = true
			break
		}
	}
	if !verified {
		return nil, fmt.Errorf("SHA256SUMS signature does not verify against the release signing keys")
	}
	files := feedFiles(f.Version)
	var out []Package
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		digest, name := fields[0], strings.TrimPrefix(fields[1], "*")
		p, ok := files[name]
		if b, err := hex.DecodeString(digest); !ok || err != nil || len(b) != 32 {
			continue
		}
		p.URL, p.SHA256 = dir+name, strings.ToLower(digest)
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("SHA256SUMS lists no packages of version %s", f.Version)
	}
	return out, nil
}

// feedStatus is the feed's readiness note ("" without a feed).
func (s *Service) feedStatus() string {
	return s.opts.Feed.Status()
}

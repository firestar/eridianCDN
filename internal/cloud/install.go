package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Installing without a callback (card PD2). The controller is private:
// nothing connects to it. For every new server it dials SSH (Linux) or
// WinRM (Windows) with the server's one-time bootstrap credential,
// copies a package from its own package store, installs it with a node
// control listener pinned to the cluster CA, then has the reach service
// dial that listener so the node enrolls over the controller-opened
// connection (card PD1). The Installer does the SSH/WinRM part; the
// controller wires the drivers of internal/enroll/remote.

// Admin ports the controller dials.
const (
	SSHPort   = 22
	WinRMPort = 5986
)

// Transports (CloudServer.Transport).
const (
	TransportSSH   = "ssh"
	TransportWinRM = "winrm"
)

// InstallTarget is a new server as the controller reaches it.
type InstallTarget struct {
	Transport string // ssh, winrm
	Address   string // host:port of SSH or WinRM
	// HostKey is the identity the server must present: an OpenSSH
	// SHA256:<base64> host key fingerprint (ssh) or sha256:<hex> of the
	// WinRM certificate. Install and Revoke refuse any other.
	HostKey  string
	User     string
	SSHKey   []byte // OpenSSH private key PEM (ssh)
	Password string // winrm
}

// LocalPackage is a verified package file in the controller's package
// store.
type LocalPackage struct {
	Path   string
	Name   string // file name to use on the server
	SHA256 string // sha256:<hex>
	OS     string
	Arch   string
	Format string
}

// InstallRequest installs Eridian on a new server.
type InstallRequest struct {
	Target InstallTarget
	Name   string
	Roles  []apiv1.Role
	// ControlListen is the node control listener address
	// (control_listener.listen, e.g. ":7405") and ControllerCA the
	// cluster CA pin (sha256:<hex>) it accepts the controller by.
	ControlListen string
	ControllerCA  string
	// Package returns the verified package for the server's platform
	// and package format (deb, rpm, msi); the installer calls it only
	// when Eridian is not installed already.
	Package func(ctx context.Context, plat apiv1.Platform, format string) (LocalPackage, error)
	// Progress reports a step (shown on the server).
	Progress func(step string)
	// WebRedirect (card PD5) is set for edges created with open_web: the
	// installer redirects public TCP 80 and 443 inside the server to the
	// edge listeners (the edge runs unprivileged).
	WebRedirect *WebRedirect
}

// WebRedirect are the edge listener ports public 80 and 443 go to.
type WebRedirect struct{ HTTPPort, HTTPSPort int }

// Edge listener ports of installed servers (config example: edge.listen
// :7403; edge.tls_listen :7443 when HTTPS is turned on).
const (
	EdgeHTTPPort  = 7403
	EdgeHTTPSPort = 7443
)

// InstallResult is what the installed node reports.
type InstallResult struct {
	// Fingerprint is the node key (sha256:<hex>) of the installed node;
	// the controller pins its reach enrollment to it.
	Fingerprint string
	Platform    apiv1.Platform
	// ControlAddress overrides where the controller dials the control
	// listener ("": the server's address with the control port).
	ControlAddress string
	// HostFirewall (B9) is apiv1.CloudServer.HostFirewall: the host
	// firewall the installer opened ("ufw", "firewalld"),
	// apiv1.HostFirewallNone or apiv1.HostFirewallWindows.
	HostFirewall string
}

// Installer reaches new servers over SSH or WinRM.
type Installer interface {
	// Probe opens one connection to t.Address and returns the identity the
	// server presents (SSH host key fingerprint or WinRM certificate pin)
	// without authenticating. It is the dial test.
	Probe(ctx context.Context, t InstallTarget) (string, error)
	// Install connects with the bootstrap credential (identity pinned to
	// req.Target.HostKey), copies and installs a package when Eridian is
	// missing, writes the node configuration with the control listener,
	// starts the service and returns the node key. Errors that retrying
	// cannot fix are marked with Permanent; a host identity mismatch is
	// reported with IsHostKeyMismatch.
	Install(ctx context.Context, req InstallRequest) (InstallResult, error)
	// Revoke removes the bootstrap access from the server: the bootstrap
	// user, its key or password, sudo rule and WinRM listener.
	Revoke(ctx context.Context, t InstallTarget) error
}

// HostKeyRotator is implemented by installers that can replace a Linux
// server's SSH host key (v49): RotateHostKey connects over t (pinned to
// t.HostKey, the controller-made key), has the server make a new ed25519
// host key, reloads sshd and returns the new key's SHA256 fingerprint as
// the server reported it over that pinned connection. The engine probes
// again and pins the new key only when the server presents exactly it.
type HostKeyRotator interface {
	RotateHostKey(ctx context.Context, t InstallTarget) (string, error)
}

// HostKeyMismatch is the error installers return when the server's
// identity differs from the pin.
type HostKeyMismatch struct{ Got, Want string }

func (h *HostKeyMismatch) Error() string {
	return fmt.Sprintf("the server presented host identity %s, not the pinned %s; not sending credentials", h.Got, h.Want)
}

// IsHostKeyMismatch reports whether err carries a *HostKeyMismatch.
func IsHostKeyMismatch(err error) bool {
	for err != nil {
		if _, ok := err.(*HostKeyMismatch); ok {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// Reach is the part of the reach service (card PD1) the engine uses to
// enroll installed servers over controller-opened connections.
type Reach interface {
	CreateEnrollment(ctx context.Context, actor apiv1.Actor, req apiv1.ReachEnroll) (apiv1.ReachEnrollment, error)
	Enrollment(ctx context.Context, id string) (apiv1.ReachEnrollment, error)
	CancelEnrollment(ctx context.Context, actor apiv1.Actor, id string) (apiv1.ReachEnrollment, error)
	// SetAddresses replaces the node's reach record with controller_dials
	// and addrs (public role addresses of the new server).
	SetAddresses(ctx context.Context, actor apiv1.Actor, nodeID string, addrs []apiv1.ReachAddress) error
}

// ---- package store ----

// Package store limits.
const (
	maxPackageBytes  = 1 << 30
	packageCheckTTL  = 10 * time.Minute
	packageHeadLimit = 15 * time.Second
)

var pkgNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

type pkgCheck struct {
	state, detail string
	at            time.Time
}

type packageStore struct {
	mu      sync.Mutex
	checks  map[string]pkgCheck // by sha256
	running bool
	fetchMu sync.Mutex // one download at a time
}

func packageName(p Package) string {
	name := path.Base(p.URL)
	if i := strings.IndexAny(name, "?#"); i >= 0 {
		name = name[:i]
	}
	if !pkgNameRe.MatchString(name) {
		name = "eridian." + p.Format
	}
	return name
}

func (s *Service) packageDir() string { return s.opts.PackageDir }

// localPath is where a package's verified file lives.
func (s *Service) localPath(p Package) string {
	return filepath.Join(s.packageDir(), p.SHA256, packageName(p))
}

// verifyFile reports whether path holds sha (lowercase hex).
func verifyFile(path, sha string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == sha
}

// FetchPackage returns p from the package store, downloading it once
// over https and verifying its sha256 (the release feed's comes from the
// signed SHA256SUMS, a custom one from the settings). A file whose hash
// differs is refused and removed: servers never get it.
func (s *Service) FetchPackage(ctx context.Context, p Package) (LocalPackage, error) {
	lp := LocalPackage{Name: packageName(p), SHA256: "sha256:" + p.SHA256, OS: p.OS, Arch: p.Arch, Format: p.Format}
	if s.packageDir() == "" {
		return lp, Permanent(precondition("no_package_store", "this controller has no package store directory"))
	}
	if !sha256Re.MatchString(p.SHA256) || !probeURLOK(p.URL) {
		return lp, Permanent(apiv1.Errorf(apiv1.CodeInvalidArgument, "package %s is not an https URL with a sha256", p.URL))
	}
	lp.Path = s.localPath(p)
	ps := &s.pkgs
	ps.fetchMu.Lock()
	defer ps.fetchMu.Unlock()
	if verifyFile(lp.Path, p.SHA256) {
		s.notePackage(p.SHA256, apiv1.PackageVerified, "")
		return lp, nil
	}
	dir := filepath.Dir(lp.Path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return lp, apiv1.Wrap(apiv1.CodeUnavailable, err, "package store")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return lp, Permanent(err)
	}
	c := *s.httpClient()
	c.Timeout = 30 * time.Minute
	resp, err := c.Do(req)
	if err != nil {
		s.notePackage(p.SHA256, apiv1.PackageUnreachable, "download failed: unreachable")
		return lp, apiv1.Errorf(apiv1.CodeUnavailable, "the controller could not download %s", p.URL)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.notePackage(p.SHA256, apiv1.PackageUnreachable, fmt.Sprintf("download failed: HTTP %d", resp.StatusCode))
		return lp, apiv1.Errorf(apiv1.CodeUnavailable, "downloading %s answered HTTP %d", p.URL, resp.StatusCode)
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return lp, apiv1.Wrap(apiv1.CodeUnavailable, err, "package store")
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxPackageBytes+1))
	cerr := tmp.Close()
	if err != nil || cerr != nil {
		return lp, apiv1.Errorf(apiv1.CodeUnavailable, "downloading %s failed", p.URL)
	}
	if n > maxPackageBytes {
		return lp, Permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is larger than %d bytes", p.URL, maxPackageBytes))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != p.SHA256 {
		s.notePackage(p.SHA256, apiv1.PackageUnreachable, "checksum mismatch: the file is not the verified package")
		return lp, Permanent(precondition("package_checksum", "%s has sha256 %s, not the verified %s; it was discarded", p.URL, got, p.SHA256))
	}
	if err := os.Rename(tmp.Name(), lp.Path); err != nil {
		return lp, apiv1.Wrap(apiv1.CodeUnavailable, err, "package store")
	}
	s.log.Info("package downloaded and verified", "url", p.URL, "sha256", p.SHA256, "bytes", n)
	s.notePackage(p.SHA256, apiv1.PackageVerified, "")
	return lp, nil
}

// packageResolver returns the Installer's package callback for a
// provision's servers.
func (s *Service) packageResolver() func(ctx context.Context, plat apiv1.Platform, format string) (LocalPackage, error) {
	return func(ctx context.Context, plat apiv1.Platform, format string) (LocalPackage, error) {
		for _, p := range s.packages() {
			if p.OS == plat.OS && p.Arch == plat.Arch && (format == "" || p.Format == format) {
				return s.FetchPackage(ctx, p)
			}
		}
		return LocalPackage{}, Permanent(precondition("no_package",
			"the server is %s/%s (%s) and the controller has no Eridian package for it; add one in Settings > Cloud provisioning",
			plat.OS, plat.Arch, format).WithDetail("os", plat.OS).WithDetail("arch", plat.Arch))
	}
}

func (s *Service) notePackage(sha, state, detail string) {
	ps := &s.pkgs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.checks == nil {
		ps.checks = map[string]pkgCheck{}
	}
	ps.checks[sha] = pkgCheck{state: state, detail: detail, at: s.now()}
}

// packageState returns what is known about p and starts a background
// check (local file, else HEAD) when that is stale.
func (s *Service) packageState(p Package) pkgCheck {
	ps := &s.pkgs
	ps.mu.Lock()
	c, ok := ps.checks[p.SHA256]
	stale := !ok || s.now().Sub(c.at) > packageCheckTTL
	start := stale && !ps.running
	if start {
		ps.running = true
	}
	ps.mu.Unlock()
	if start {
		go s.checkPackages()
	}
	if !ok {
		return pkgCheck{state: apiv1.PackageChecking}
	}
	return c
}

// CheckPackages checks every package now: a verified file in the store,
// else a HEAD request (readiness, card PD2).
func (s *Service) CheckPackages(ctx context.Context) {
	for _, p := range s.packages() {
		if s.packageDir() != "" && verifyFile(s.localPath(p), p.SHA256) {
			s.notePackage(p.SHA256, apiv1.PackageVerified, "")
			continue
		}
		hctx, cancel := context.WithTimeout(ctx, packageHeadLimit)
		state, detail := apiv1.PackageReachable, ""
		req, err := http.NewRequestWithContext(hctx, http.MethodHead, p.URL, nil)
		if err == nil {
			var resp *http.Response
			if resp, err = s.httpClient().Do(req); err == nil {
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					state, detail = apiv1.PackageUnreachable, fmt.Sprintf("HEAD answered HTTP %d", resp.StatusCode)
				}
			}
		}
		if err != nil {
			state, detail = apiv1.PackageUnreachable, "the controller cannot reach "+hostOfURL(p.URL)
		}
		cancel()
		s.notePackage(p.SHA256, state, detail)
	}
}

func (s *Service) checkPackages() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s.CheckPackages(ctx)
	s.pkgs.mu.Lock()
	s.pkgs.running = false
	s.pkgs.mu.Unlock()
}

func hostOfURL(u string) string {
	rest, _ := strings.CutPrefix(u, "https://")
	rest, _ = strings.CutPrefix(rest, "http://")
	host, _, _ := strings.Cut(rest, "/")
	return host
}

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

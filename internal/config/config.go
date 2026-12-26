// Package config loads and validates the Eridian process configuration.
//
// The file is JSON (no external parser dependency). Unknown fields are
// rejected so typos fail loudly at startup instead of silently using defaults.
// All problems are reported together in a *ValidationError.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// Schema identifies this configuration format. The identifier is part of
// the stored file format and stays stable across releases.
const Schema = "eridian.config/v1"

// Defaults.
const (
	DefaultShutdownTimeout = 30 * time.Second
	DefaultLogLevel        = "info"
	DefaultLogFormat       = "text"
	MinShutdownTimeout     = time.Second
	MaxShutdownTimeout     = 10 * time.Minute
)

// Config is the whole process configuration. Role sections are pointers: a
// section may be present for a role that is not enabled (so packages can ship
// one file and select roles with --role); it is required for enabled roles.
type Config struct {
	Schema          string       `json:"schema"`
	Roles           []apiv1.Role `json:"roles"`
	DataDir         string       `json:"data_dir"`
	ControllerURL   string       `json:"controller_url,omitempty"` // nodes: https URL of the controller's node listener
	ShutdownTimeout Duration     `json:"shutdown_timeout,omitempty"`
	Log             Log          `json:"log"`

	Controller *Controller `json:"controller,omitempty"`
	Agent      *Agent      `json:"agent,omitempty"`
	Lookup     *Lookup     `json:"lookup,omitempty"`
	Edge       *Edge       `json:"edge,omitempty"`

	// AcceptEnrollment opens a listener on a preinstalled node through
	// which the controller can push an invitation (card 22).
	AcceptEnrollment *AcceptEnrollment `json:"accept_enrollment,omitempty"`

	// ControlListener opens the node control listener the controller
	// dials when it cannot be dialed itself (card PD1, controller_dials).
	ControlListener *ControlListener `json:"control_listener,omitempty"`
}

// ControlListener is the node control listener (card PD1): bootstrap
// configuration written by the installer; the node's reach mode and
// addresses are managed in the console and over MCP.
type ControlListener struct {
	Listen string `json:"listen"` // host:port, mutual TLS
	// ControllerCA pins the cluster CA ("sha256:<hex>", the last part of
	// an invitation token) until the node is enrolled: only that
	// controller can connect, deliver an invitation and enroll it.
	ControllerCA string `json:"controller_ca,omitempty"`
}

// Log configures structured logging to stderr.
type Log struct {
	Level  string `json:"level,omitempty"`  // debug, info, warn, error
	Format string `json:"format,omitempty"` // text, json
}

// Controller role settings. The controller never serves published content.
type Controller struct {
	Listen    string `json:"listen"`               // console and API, host:port
	PublicURL string `json:"public_url,omitempty"` // console base URL for setup links (need not be public, card PD4)
	// NodeListen is the mutual-TLS listener LAN nodes enroll and connect
	// to (host:port). Optional: without it only servers the controller
	// dials (control_listener, card PD1) can join.
	NodeListen string `json:"node_listen,omitempty"`
	// RemoteEnroll configures Eridian-initiated enrollment over SSH,
	// WinRM or to preinstalled agents (card 22).
	RemoteEnroll *RemoteEnroll `json:"remote_enroll,omitempty"`
	// AllowOriginNetworks are non-public networks (CIDR) proxy service
	// endpoints may name by IP literal (card 26). Default: none.
	AllowOriginNetworks []string `json:"allow_origin_networks,omitempty"`
	// OriginCredentials binds proxy object credential_ref names (the
	// edges' edge.origin_credentials) to the customers whose services may
	// use them (card 26b). Unlisted names, or names with no customers, are
	// operator credentials usable only by unowned services. Names only; key
	// files stay on the edges.
	OriginCredentials []CredentialOwners `json:"origin_credentials,omitempty"`
	// Cloud configures cloud accounts and provisioning (card 30).
	Cloud *Cloud `json:"cloud,omitempty"`
	// ACME enables managed certificates (card 27; see tls.go).
	ACME *ACME `json:"acme,omitempty"`
	// SMTP enables email notifications (card 37; see smtp.go).
	SMTP *SMTP `json:"smtp,omitempty"`
	// MCP enables the remote MCP endpoint and its OAuth authorization
	// server (card MCP5; see mcp.go). Off by default.
	MCP *MCP `json:"mcp,omitempty"`
}

// Agent role settings.
type Agent struct {
	Listen       string      `json:"listen,omitempty"`        // optional peer-transfer listener, host:port
	Roots        []ShareRoot `json:"roots,omitempty"`         // share directories indexed on this node
	ScanInterval Duration    `json:"scan_interval,omitempty"` // full reconcile period (default 10m)
	// Advertise is the host:port share peers reach the peer listener at
	// (card 10). Default: listen when its host is specific, otherwise the
	// address this node connects to the controller from.
	Advertise string `json:"advertise,omitempty"`
	// Transfer tunes replication downloads (card 10).
	Transfer *AgentTransfer `json:"transfer,omitempty"`
}

// AgentTransfer tunes replication downloads.
type AgentTransfer struct {
	// Concurrency bounds files downloaded at once (default 4, max 64).
	Concurrency int `json:"concurrency,omitempty"`
	// MinFreeBytes is disk space a download must leave free on the share's
	// volume (default 256 MiB).
	MinFreeBytes uint64 `json:"min_free_bytes,omitempty"`
}

// MaxTransferConcurrency bounds agent.transfer.concurrency.
const MaxTransferConcurrency = 64

// ShareRoot binds a share to a local directory.
type ShareRoot struct {
	ShareID string `json:"share_id"`
	Path    string `json:"path"` // absolute
}

// Scan interval bounds.
const (
	DefaultScanInterval = 10 * time.Minute
	MinScanInterval     = 10 * time.Second
	MaxScanInterval     = 24 * time.Hour
)

// Lookup role settings. Listen answers zone requests over plain HTTP,
// TLSListen over HTTPS (card 13b) with the certificate covering the SNI
// name, which must be a zone hostname routed by this lookup: the route
// service's certificate delivered by the controller (card 27) or local
// files (Certificates). At least one listener is required.
type Lookup struct {
	Listen       string            `json:"listen,omitempty"`       // zone request listener, host:port
	TLSListen    string            `json:"tls_listen,omitempty"`   // HTTPS zone request listener, host:port
	Certificates []EdgeCertificate `json:"certificates,omitempty"` // local PEM files (optional, reloaded on change)
}

// Edge role settings. Listen serves published services bound to the
// "http" listener, TLSListen those bound to "https" with the certificate
// whose DNS names cover the SNI name: local files (Certificates) or the
// managed/imported certificates services reference (card 27). At least
// one listener is required.
type Edge struct {
	Listen       string            `json:"listen"`                 // plain HTTP content listener, host:port
	TLSListen    string            `json:"tls_listen,omitempty"`   // HTTPS content listener, host:port
	Certificates []EdgeCertificate `json:"certificates,omitempty"` // local PEM files (optional, reloaded on change)
	// QUICListen is the UDP host:port of the HTTP/3 listener for services
	// with tls.http3 (card 27); needs tls_listen.
	QUICListen string `json:"quic_listen,omitempty"`
	// PublicHTTPSPort is the port clients reach tls_listen (and
	// quic_listen) on, for redirects and Alt-Svc (default: their own ports).
	PublicHTTPSPort int `json:"public_https_port,omitempty"`
	// CapacityBytesPerSecond is the edge's outbound capacity reported to
	// lookups (card 13): utilization and round robin weights follow it.
	// 0 = 1 Gbit/s.
	CapacityBytesPerSecond int64 `json:"capacity_bytes_per_second,omitempty"`
	// AllowOriginNetworks are non-public networks (CIDR) this edge may
	// connect to for proxy origins (card 26); public addresses are always
	// allowed, loopback/private/link-local only when listed.
	AllowOriginNetworks []string `json:"allow_origin_networks,omitempty"`
	// OriginCredentials resolve object-storage credential_ref names to
	// local key files (JSON access_key_id, secret_access_key,
	// session_token). Secrets never go to the controller.
	OriginCredentials []OriginCredential `json:"origin_credentials,omitempty"`
	// CacheMaxBytes bounds the proxy cache under <data_dir>/edge/cache
	// (default 10 GiB, at least 16 MiB).
	CacheMaxBytes int64 `json:"cache_max_bytes,omitempty"`
}

// CredentialOwners lists the customers (cust_ IDs) allowed to use origin
// credential Name.
type CredentialOwners struct {
	Name      string   `json:"name"`
	Customers []string `json:"customers,omitempty"`
}

// CredentialRegistry returns controller.origin_credentials as name ->
// customer IDs.
func (c *Controller) CredentialRegistry() map[string][]string {
	out := map[string][]string{}
	for _, o := range c.OriginCredentials {
		out[o.Name] = append([]string{}, o.Customers...)
	}
	return out
}

// OriginCredential names an object-storage key file.
type OriginCredential struct {
	Name string `json:"name"`
	File string `json:"file"` // absolute path
}

// EdgeCertificate is a PEM certificate chain and its private key file.
type EdgeCertificate struct {
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

// Duration is a time.Duration encoded as a Go duration string ("30s").
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`duration must be a string such as "30s"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q", s)
	}
	*d = Duration(v)
	return nil
}

// Problem is one validation failure.
type Problem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// ValidationError lists every configuration problem found.
type ValidationError struct {
	Path     string    `json:"path,omitempty"`
	Problems []Problem `json:"problems"`
}

func (e *ValidationError) Error() string {
	var b strings.Builder
	if e.Path != "" {
		b.WriteString(e.Path + ": ")
	}
	fmt.Fprintf(&b, "%d configuration problem(s)", len(e.Problems))
	for _, p := range e.Problems {
		b.WriteString("\n  " + p.Field + ": " + p.Message)
	}
	return b.String()
}

func (e *ValidationError) add(field, format string, a ...any) {
	e.Problems = append(e.Problems, Problem{Field: field, Message: fmt.Sprintf(format, a...)})
}

// Load reads, parses and validates the file at path. roleOverride, when
// non-empty, replaces the roles listed in the file.
func Load(path string, roleOverride []apiv1.Role) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		var ve *ValidationError
		if errors.As(err, &ve) {
			ve.Path = path
		}
		return nil, err
	}
	if len(roleOverride) > 0 {
		cfg.Roles = slices.Clone(roleOverride)
	}
	if err := cfg.Validate(); err != nil {
		err.(*ValidationError).Path = path
		return nil, err
	}
	return cfg, nil
}

// Parse decodes a configuration document strictly and applies defaults. It
// does not validate; call Validate.
func Parse(data []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, &ValidationError{Problems: []Problem{{Field: "(file)", Message: describeDecodeError(data, err)}}}
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, &ValidationError{Problems: []Problem{{Field: "(file)", Message: "unexpected data after the JSON object"}}}
	}
	cfg.applyDefaults()
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = Duration(DefaultShutdownTimeout)
	}
	if c.Log.Level == "" {
		c.Log.Level = DefaultLogLevel
	}
	if c.Log.Format == "" {
		c.Log.Format = DefaultLogFormat
	}
	if c.Agent != nil && c.Agent.ScanInterval == 0 {
		c.Agent.ScanInterval = Duration(DefaultScanInterval)
	}
}

// Has reports whether role r is enabled.
func (c *Config) Has(r apiv1.Role) bool { return slices.Contains(c.Roles, r) }

// HasPeerListener reports whether this node opens the peer listener
// (agent.listen): agent nodes, and (card PD3 gap) lookup-only nodes that
// set it so edges can open reversed connections to them.
func (c *Config) HasPeerListener() bool {
	return c.Agent != nil && c.Agent.Listen != "" && (c.Has(apiv1.RoleAgent) || c.Has(apiv1.RoleLookup))
}

// Validate checks the configuration and returns a *ValidationError listing
// every problem, or nil.
func (c *Config) Validate() error {
	ve := &ValidationError{}
	if c.Schema != Schema {
		ve.add("schema", "must be %q", Schema)
	}
	if len(c.Roles) == 0 {
		ve.add("roles", "at least one role required (controller, agent, lookup, edge)")
	}
	seen := map[apiv1.Role]bool{}
	for i, r := range c.Roles {
		switch {
		case !r.Valid():
			ve.add(fmt.Sprintf("roles[%d]", i), "unknown role %q", r)
		case seen[r]:
			ve.add(fmt.Sprintf("roles[%d]", i), "duplicate role %q", r)
		}
		seen[r] = true
	}
	if c.DataDir == "" {
		ve.add("data_dir", "required")
	} else if !filepath.IsAbs(c.DataDir) {
		ve.add("data_dir", "must be an absolute path, got %q", c.DataDir)
	}
	if t := time.Duration(c.ShutdownTimeout); t < MinShutdownTimeout || t > MaxShutdownTimeout {
		ve.add("shutdown_timeout", "must be between %s and %s, got %s", MinShutdownTimeout, MaxShutdownTimeout, t)
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		ve.add("log.level", "must be debug, info, warn or error, got %q", c.Log.Level)
	}
	switch c.Log.Format {
	case "text", "json":
	default:
		ve.add("log.format", "must be text or json, got %q", c.Log.Format)
	}

	type listener struct{ field, addr string }
	var listeners []listener
	needListen := func(field, addr string, required bool) {
		if addr == "" {
			if required {
				ve.add(field, "required (host:port)")
			}
			return
		}
		if err := checkListen(addr); err != nil {
			ve.add(field, "%v", err)
			return
		}
		listeners = append(listeners, listener{field, addr})
	}

	if c.Has(apiv1.RoleController) {
		if c.Controller == nil {
			ve.add("controller", "section required when the controller role is enabled")
		} else {
			needListen("controller.listen", c.Controller.Listen, true)
			needListen("controller.node_listen", c.Controller.NodeListen, false)
			if c.Controller.PublicURL != "" {
				if err := checkURL(c.Controller.PublicURL, false); err != nil {
					ve.add("controller.public_url", "%v", err)
				}
			}
			if c.Controller.RemoteEnroll != nil {
				c.validateRemoteEnroll(ve)
			}
			if c.Controller.Cloud != nil {
				c.validateCloud(ve)
			}
		}
	}
	if c.Has(apiv1.RoleAgent) {
		if c.Agent == nil {
			ve.add("agent", "section required when the agent role is enabled")
		} else {
			needListen("agent.listen", c.Agent.Listen, false)
			if a := c.Agent.Advertise; a != "" {
				if c.Agent.Listen == "" {
					ve.add("agent.advertise", "requires agent.listen")
				} else if err := apiv1.ValidatePeerAddress(a, false); err != nil {
					ve.add("agent.advertise", "%v", err)
				}
			}
			if t := c.Agent.Transfer; t != nil && (t.Concurrency < 0 || t.Concurrency > MaxTransferConcurrency) {
				ve.add("agent.transfer.concurrency", "must be between 1 and %d (0 = default)", MaxTransferConcurrency)
			}
			c.validateRoots(ve)
			if t := time.Duration(c.Agent.ScanInterval); t != 0 && (t < MinScanInterval || t > MaxScanInterval) {
				ve.add("agent.scan_interval", "must be between %s and %s, got %s", MinScanInterval, MaxScanInterval, t)
			}
		}
	}
	if c.Has(apiv1.RoleLookup) {
		if c.Lookup == nil {
			ve.add("lookup", "section required when the lookup role is enabled")
		} else {
			needListen("lookup.listen", c.Lookup.Listen, c.Lookup.TLSListen == "")
			needListen("lookup.tls_listen", c.Lookup.TLSListen, false)
			c.validateLookupCerts(ve)
		}
		if !c.Has(apiv1.RoleAgent) && c.Agent != nil {
			// Card PD3 gap: a lookup-only node may open the peer listener
			// (agent.listen, agent.advertise) so edges it cannot dial open
			// reversed connections to it. Nothing else of the section
			// applies without the agent role.
			needListen("agent.listen", c.Agent.Listen, false)
			if a := c.Agent.Advertise; a != "" {
				if c.Agent.Listen == "" {
					ve.add("agent.advertise", "requires agent.listen")
				} else if err := apiv1.ValidatePeerAddress(a, false); err != nil {
					ve.add("agent.advertise", "%v", err)
				}
			}
		}
	}
	if c.Has(apiv1.RoleEdge) {
		if c.Edge == nil {
			ve.add("edge", "section required when the edge role is enabled")
		} else {
			needListen("edge.listen", c.Edge.Listen, c.Edge.TLSListen == "")
			needListen("edge.tls_listen", c.Edge.TLSListen, false)
			c.validateEdgeCerts(ve)
			c.validateEdgeTLS(ve)
			c.validateEdgeOrigins(ve)
			if c.Edge.CapacityBytesPerSecond < 0 {
				ve.add("edge.capacity_bytes_per_second", "must not be negative (0 = 1 Gbit/s)")
			}
		}
	}
	if c.Controller != nil {
		if _, err := apiv1.ParseOriginNetworks(c.Controller.AllowOriginNetworks); err != nil {
			ve.add("controller.allow_origin_networks", "%v", err)
		}
		c.validateCredentialOwners(ve)
		c.validateACME(ve)
		c.validateSMTP(ve)
		c.validateMCP(ve)
	}

	nodeRole := c.Has(apiv1.RoleAgent) || c.Has(apiv1.RoleLookup) || c.Has(apiv1.RoleEdge)
	switch {
	case c.ControllerURL != "":
		if err := checkURL(c.ControllerURL, true); err != nil {
			ve.add("controller_url", "%v", err)
		} else if !strings.HasPrefix(c.ControllerURL, "https://") {
			// The node listener always speaks mutual TLS, even on loopback.
			ve.add("controller_url", "must use https (the controller node listener always uses TLS)")
		}
	case nodeRole && !c.Has(apiv1.RoleController) && c.ControlListener == nil:
		ve.add("controller_url", "required for agent, lookup and edge roles unless the controller runs in the same process or dials this node (control_listener)")
	}
	if c.AcceptEnrollment != nil {
		c.validateAcceptEnrollment(ve, needListen)
	}
	if cl := c.ControlListener; cl != nil {
		if !nodeRole {
			ve.add("control_listener", "needs a node role (agent, lookup or edge)")
		} else {
			needListen("control_listener.listen", cl.Listen, true)
			if cl.ControllerCA != "" && apiv1.NormalizeFingerprint(cl.ControllerCA) == "" {
				ve.add("control_listener.controller_ca", "must be the cluster CA fingerprint sha256:<hex>")
			}
		}
	}

	for i := range listeners {
		for j := i + 1; j < len(listeners); j++ {
			if listenConflict(listeners[i].addr, listeners[j].addr) {
				ve.add(listeners[j].field, "conflicts with %s (%s)", listeners[i].field, listeners[i].addr)
			}
		}
	}

	if len(ve.Problems) > 0 {
		return ve
	}
	return nil
}

// validateRoots: share IDs valid and unique; paths absolute, clean, not
// nested in one another and not overlapping the data directory (the index
// must never inventory itself).
func (c *Config) validateRoots(ve *ValidationError) {
	seenID := map[string]bool{}
	var ok []int
	for i, r := range c.Agent.Roots {
		f := fmt.Sprintf("agent.roots[%d]", i)
		if err := apiv1.ValidateID(r.ShareID, apiv1.PrefixShare); err != nil {
			ve.add(f+".share_id", "%v", err)
		} else if seenID[r.ShareID] {
			ve.add(f+".share_id", "duplicate share %s", r.ShareID)
		}
		seenID[r.ShareID] = true
		switch {
		case !filepath.IsAbs(r.Path):
			ve.add(f+".path", "must be an absolute path, got %q", r.Path)
			continue
		case filepath.Clean(r.Path) != r.Path:
			ve.add(f+".path", "must be clean (no trailing separator, '.' or '..'), want %q", filepath.Clean(r.Path))
			continue
		case c.DataDir != "" && (pathWithin(r.Path, c.DataDir) || pathWithin(c.DataDir, r.Path)):
			ve.add(f+".path", "must not overlap data_dir %q", c.DataDir)
			continue
		}
		for _, j := range ok {
			o := c.Agent.Roots[j].Path
			if pathWithin(r.Path, o) || pathWithin(o, r.Path) {
				ve.add(f+".path", "overlaps agent.roots[%d] (%s)", j, o)
			}
		}
		ok = append(ok, i)
	}
}

// validateEdgeCerts: files are absolute paths (loaded when the edge
// starts, reloaded when they change). tls_listen may run without local
// files: certificates then come from the controller (card 27).
func (c *Config) validateEdgeCerts(ve *ValidationError) {
	if c.Edge.TLSListen == "" && len(c.Edge.Certificates) > 0 {
		ve.add("edge.tls_listen", "required when certificates are configured")
	}
	for i, cert := range c.Edge.Certificates {
		for _, f := range []struct{ name, path string }{{"cert_file", cert.CertFile}, {"key_file", cert.KeyFile}} {
			if !filepath.IsAbs(f.path) {
				ve.add(fmt.Sprintf("edge.certificates[%d].%s", i, f.name), "must be an absolute path, got %q", f.path)
			}
		}
	}
}

// validateLookupCerts mirrors validateEdgeCerts for lookup.certificates.
func (c *Config) validateLookupCerts(ve *ValidationError) {
	if c.Lookup.TLSListen == "" && len(c.Lookup.Certificates) > 0 {
		ve.add("lookup.tls_listen", "required when certificates are configured")
	}
	for i, cert := range c.Lookup.Certificates {
		for _, f := range []struct{ name, path string }{{"cert_file", cert.CertFile}, {"key_file", cert.KeyFile}} {
			if !filepath.IsAbs(f.path) {
				ve.add(fmt.Sprintf("lookup.certificates[%d].%s", i, f.name), "must be an absolute path, got %q", f.path)
			}
		}
	}
}

// pathWithin reports whether p equals dir or lies below it. Windows paths
// compare case-insensitively.
func pathWithin(p, dir string) bool {
	p, dir = filepath.Clean(p), filepath.Clean(dir)
	if runtime.GOOS == "windows" {
		p, dir = strings.ToLower(p), strings.ToLower(dir)
	}
	if p == dir {
		return true
	}
	if !strings.HasSuffix(dir, string(filepath.Separator)) {
		dir += string(filepath.Separator)
	}
	return strings.HasPrefix(p, dir)
}
func checkListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: want host:port", addr)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	if host != "" && net.ParseIP(host) == nil && !validHostname(host) {
		return fmt.Errorf("invalid listen host %q", host)
	}
	return nil
}

func validHostname(h string) bool {
	if len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
				return false
			}
		}
	}
	return true
}

// listenConflict reports whether two listen addresses would bind the same
// port on overlapping interfaces. Port 0 (ephemeral) never conflicts.
func listenConflict(a, b string) bool {
	ha, pa, _ := net.SplitHostPort(a)
	hb, pb, _ := net.SplitHostPort(b)
	if pa != pb || pa == "0" {
		return false
	}
	wild := func(h string) bool {
		ip := net.ParseIP(h)
		return h == "" || ip != nil && ip.IsUnspecified()
	}
	return ha == hb || wild(ha) || wild(hb)
}

// checkURL validates an absolute http(s) URL. With requireTLS, plain http is
// accepted only for loopback hosts (single-host setups and tests).
func checkURL(raw string, requireTLS bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("must be an absolute http(s) URL, got %q", raw)
	}
	if u.User != nil {
		return errors.New("must not embed credentials")
	}
	if requireTLS && u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return fmt.Errorf("must use https for non-loopback host %q", u.Hostname())
	}
	return nil
}

// CheckFetchURL is the rule for URLs the controller downloads release
// material from (cloud.packages and the signed release feed, B8
// follow-up): https, or plain http only to a loopback host (local
// fixtures and mirrors on the controller itself), never credentials in
// the URL. Both use it so a loopback feed and loopback packages are
// accepted or refused alike.
func CheckFetchURL(raw string) error {
	return checkURL(raw, true)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func describeDecodeError(data []byte, err error) string {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		line, col := position(data, syn.Offset)
		return fmt.Sprintf("syntax error at line %d column %d: %v", line, col, syn)
	case errors.As(err, &typ):
		line, col := position(data, typ.Offset)
		return fmt.Sprintf("line %d column %d: field %q must be %s, got %s", line, col, typ.Field, typ.Type, typ.Value)
	case errors.Is(err, io.EOF):
		return "file is empty"
	}
	// Unknown fields and custom unmarshalers (Duration) land here.
	return err.Error()
}

func position(data []byte, offset int64) (line, col int) {
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	line = 1 + bytes.Count(data[:offset], []byte{'\n'})
	col = int(offset) - bytes.LastIndexByte(data[:offset], '\n')
	return line, col
}

// Edge proxy cache bounds (card 26).
const (
	DefaultCacheMaxBytes = 10 << 30
	MinCacheMaxBytes     = 16 << 20
)

// validateEdgeOrigins checks the proxy origin settings: CIDR allowlist,
// unique credential names with absolute key files, cache bound.
func (c *Config) validateEdgeOrigins(ve *ValidationError) {
	if _, err := apiv1.ParseOriginNetworks(c.Edge.AllowOriginNetworks); err != nil {
		ve.add("edge.allow_origin_networks", "%v", err)
	}
	seen := map[string]bool{}
	for i, cr := range c.Edge.OriginCredentials {
		f := fmt.Sprintf("edge.origin_credentials[%d]", i)
		if cr.Name == "" || len(cr.Name) > 64 || strings.Trim(strings.ToLower(cr.Name), "abcdefghijklmnopqrstuvwxyz0123456789_.-") != "" || cr.Name != strings.ToLower(cr.Name) {
			ve.add(f+".name", "must be 1-64 lowercase letters, digits, '.', '_' or '-'")
		} else if seen[cr.Name] {
			ve.add(f+".name", "duplicate credential %q", cr.Name)
		}
		seen[cr.Name] = true
		if !filepath.IsAbs(cr.File) {
			ve.add(f+".file", "must be an absolute path, got %q", cr.File)
		}
	}
	if n := c.Edge.CacheMaxBytes; n != 0 && n < MinCacheMaxBytes {
		ve.add("edge.cache_max_bytes", "must be 0 (default 10 GiB) or at least %d", MinCacheMaxBytes)
	}
}

// validateCredentialOwners checks controller.origin_credentials: valid
// unique names and customer IDs.
func (c *Config) validateCredentialOwners(ve *ValidationError) {
	seen := map[string]bool{}
	for i, o := range c.Controller.OriginCredentials {
		f := fmt.Sprintf("controller.origin_credentials[%d]", i)
		if !validCredentialName(o.Name) {
			ve.add(f+".name", "must be 1-64 lowercase letters, digits, '.', '_' or '-'")
		} else if seen[o.Name] {
			ve.add(f+".name", "duplicate credential %q", o.Name)
		}
		seen[o.Name] = true
		for j, id := range o.Customers {
			if err := apiv1.ValidateID(id, apiv1.PrefixCustomer); err != nil {
				ve.add(fmt.Sprintf("%s.customers[%d]", f, j), "must be a customer ID (cust_...), got %q", id)
			}
		}
	}
}

func validCredentialName(n string) bool {
	return n != "" && len(n) <= 64 && strings.Trim(n, "abcdefghijklmnopqrstuvwxyz0123456789_.-") == ""
}

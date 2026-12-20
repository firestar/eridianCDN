package clustersettings

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/store"
)

// Controller settings (card ST2): the controller sections that used to be
// file-only are projected from the live document onto a copy of the
// file's controller section (Options.Base keeps bootstrap values such as
// public_url and the deprecated file credential lists). Consumers call the
// typed accessors on every use instead of holding a startup pointer, so
// a committed change applies without a restart.

// Controller returns the live controller section (never nil). Callers
// must not modify it.
func (s *Service) Controller() *config.Controller {
	s.mu.RLock()
	p := s.proj
	doc := s.live
	s.mu.RUnlock()
	if p != nil {
		return p
	}
	p = s.project(doc)
	s.mu.Lock()
	if s.live == doc {
		s.proj = p
	}
	s.mu.Unlock()
	return p
}

// Cloud returns the live controller.cloud (never nil).
func (s *Service) Cloud() *config.Cloud { return s.Controller().Cloud }

// RemoteEnroll returns the live controller.remote_enroll (never nil).
func (s *Service) RemoteEnroll() *config.RemoteEnroll { return s.Controller().RemoteEnroll }

// ACME returns the live controller.acme; nil while managed certificates
// are off (no directory URL).
func (s *Service) ACME() *config.ACME { return s.Controller().ACME }

// SMTP returns the live controller.smtp; nil while email is off (no host).
func (s *Service) SMTP() *config.SMTP { return s.Controller().SMTP }

// MCP returns the live controller.mcp (never nil).
func (s *Service) MCP() *config.MCP { return s.Controller().MCP }

// MCPEnabled reports whether the remote MCP endpoint is on now.
func (s *Service) MCPEnabled() bool { return s.Controller().MCPEnabled() }

// CredentialRegistry is the live origins.credentials as name -> customer
// IDs (publish and control OriginCredentials).
func (s *Service) CredentialRegistry() map[string][]string {
	return s.Controller().CredentialRegistry()
}

func (s *Service) base() config.Controller {
	if s.opts.Base == nil {
		return config.Controller{}
	}
	return *s.opts.Base
}

// project maps doc's effective values (file seeds while not imported,
// else defaults) onto a copy of the base controller section.
func (s *Service) project(doc *stored) *config.Controller {
	base := s.base()
	c := base
	get := func(key string, v any) {
		k, ok := s.idx[key]
		if !ok {
			return
		}
		raw, _ := s.effective(k, doc)
		_ = json.Unmarshal(raw, v)
	}
	str := func(key string) (v string) { get(key, &v); return }
	num := func(key string) (v int) { get(key, &v); return }
	flag := func(key string) (v bool) { get(key, &v); return }
	dur := func(key string) config.Duration {
		k := s.idx[key]
		raw, _ := s.effective(k, doc)
		d, _ := apiv1.ParseSettingDuration(raw)
		return config.Duration(d)
	}
	list := func(key string) (v []string) { get(key, &v); return }

	c.AllowOriginNetworks = list("origins.allow_networks")
	var owners []apiv1.SettingsOriginCredential
	get("origins.credentials", &owners)
	c.OriginCredentials = nil
	for _, o := range owners {
		c.OriginCredentials = append(c.OriginCredentials, config.CredentialOwners{Name: o.Name, Customers: o.Customers})
	}

	cl := config.Cloud{CallbackURL: str("cloud.callback_url"), Concurrency: num("cloud.concurrency"), EnrollTimeout: dur("cloud.enroll_timeout")}
	if base.Cloud != nil {
		cl.Credentials = slices.Clone(base.Cloud.Credentials)
	}
	var pkgs []apiv1.SettingsPackage
	get("cloud.packages", &pkgs)
	for _, p := range pkgs {
		cl.Packages = append(cl.Packages, config.CloudPackage{OS: p.OS, Arch: p.Arch, URL: p.URL, SHA256: p.SHA256})
	}
	c.Cloud = &cl

	re := config.RemoteEnroll{CallbackURL: str("remote.callback_url"), Concurrency: num("remote.concurrency"),
		PackageDir: str("remote.package_dir"), TrustedKeys: list("remote.trusted_keys")}
	if base.RemoteEnroll != nil {
		re.Credentials = slices.Clone(base.RemoteEnroll.Credentials)
	}
	var targets []apiv1.SettingsRemoteTarget
	get("remote.targets", &targets)
	for _, t := range targets {
		rt := config.RemoteTarget{Name: t.Name, Transport: apiv1.RemoteTransport(t.Transport), Address: t.Address, HostKey: t.HostKey,
			Credential: t.Credential, User: t.User, OS: t.OS, Arch: t.Arch, Package: t.Package, Become: t.Become}
		for _, r := range t.Roles {
			rt.Roles = append(rt.Roles, apiv1.Role(r))
		}
		re.Targets = append(re.Targets, rt)
	}
	c.RemoteEnroll = &re

	c.ACME = nil
	if dir := str("acme.directory_url"); dir != "" {
		a := config.ACME{DirectoryURL: dir, Email: str("acme.email"), AcceptTerms: flag("acme.accept_terms"), CAPEM: str("acme.ca_pem")}
		if a.CAPEM == "" && base.ACME != nil {
			a.CAFile = base.ACME.CAFile
		}
		c.ACME = &a
	}

	c.SMTP = nil
	if host := str("smtp.host"); host != "" {
		m := config.SMTP{Host: host, Port: num("smtp.port"), Security: str("smtp.security"), From: str("smtp.from"),
			Username: str("smtp.username"), HelloName: str("smtp.hello_name"), Timeout: dur("smtp.timeout"),
			PasswordRef: str("smtp.password"), CAPEM: str("smtp.ca_pem")}
		if base.SMTP != nil {
			// Deprecated file references stay usable until replaced.
			if m.PasswordRef == "" && m.Username != "" && m.Username == base.SMTP.Username {
				m.PasswordFile = base.SMTP.PasswordFile
			}
			if m.CAPEM == "" {
				m.CAFile = base.SMTP.CAFile
			}
		}
		c.SMTP = &m
	}

	dyn := flag("mcp.dynamic_registration")
	mc := config.MCP{Enabled: flag("mcp.enabled"), AllowedOrigins: list("mcp.allowed_origins"),
		AccessTokenTTL: dur("mcp.access_token_ttl"), RefreshTokenTTL: dur("mcp.refresh_token_ttl"), DynamicRegistration: &dyn}
	var clients []apiv1.SettingsMCPClient
	get("mcp.clients", &clients)
	for _, x := range clients {
		mc.Clients = append(mc.Clients, config.MCPClient{ID: x.ID, Name: x.Name, RedirectURIs: x.RedirectURIs})
	}
	c.MCP = &mc
	return &c
}

// ---- validation across keys ----

// problemPaths maps configuration paths to setting keys (first match).
var problemPaths = []struct{ from, to string }{
	{"controller.smtp.password_file", "smtp.password"},
	{"controller.smtp.ca_file", "smtp.ca_pem"},
	{"controller.acme.ca_file", "acme.ca_pem"},
	{"controller.remote_enroll.", "remote."},
	{"controller.origin_credentials", "origins.credentials"},
	{"controller.allow_origin_networks", "origins.allow_networks"},
	{"controller.", ""},
}

// SettingField maps a configuration path ("controller.smtp.host") to a
// settings problem field ("values.smtp.host").
func SettingField(path string) string {
	for _, m := range problemPaths {
		if rest, ok := strings.CutPrefix(path, m.from); ok {
			return "values." + m.to + rest
		}
	}
	return path
}

// crossCheck runs the controller validators on the values next would
// make effective, plus warnings (private callback URLs when changed, MCP
// that no client can reach).
func (s *Service) crossCheck(next apiv1.SettingsDocument) (errs, warns []apiv1.SettingsProblem) {
	s.mu.RLock()
	var imported []string
	live := s.live
	if live != nil {
		imported = live.Imported
	}
	s.mu.RUnlock()
	doc := &stored{Current: next, Imported: imported}
	c := s.project(doc)
	for _, p := range config.ValidateControllerSettings(c) {
		f := SettingField(p.Field)
		// File-only lists were validated at start-up.
		if strings.HasPrefix(f, "values.cloud.credentials") || strings.HasPrefix(f, "values.remote.credentials") {
			continue
		}
		errs = append(errs, apiv1.SettingsProblem{Field: f, Message: p.Message})
	}
	// Formats of keys no configuration validator covers.
	for _, k := range s.opts.Keys {
		if k.Key == "remote.trusted_keys" || k.Key == "mcp.allowed_origins" || k.Type != apiv1.SettingStringList {
			continue
		}
		var items []string
		raw, _ := s.effective(k, doc)
		_ = json.Unmarshal(raw, &items)
		for i, it := range items {
			var err error
			switch k.Format {
			case apiv1.SettingFormatEd25519Key:
				_, err = config.ParseTrustedKey(it)
			case apiv1.SettingFormatOrigin:
				err = config.CheckOrigin(it)
			}
			if err != nil {
				errs = append(errs, apiv1.SettingsProblem{Field: fmt.Sprintf("values.%s[%d]", k.Key, i), Message: err.Error()})
			}
		}
	}
	for _, key := range []string{"cloud.callback_url", "remote.callback_url"} {
		if u := s.effectiveString(doc, key); u != "" && u != s.effectiveString(live, key) {
			if why := privateHost(u); why != "" {
				warns = append(warns, apiv1.SettingsProblem{Field: "values." + key,
					Message: fmt.Sprintf("%s is %s: only servers on that network can enroll", hostOnly(u), why)})
			}
		}
	}
	if c.MCPEnabled() && len(c.MCP.Clients) == 0 && !c.MCP.DynamicRegistrationEnabled() {
		warns = append(warns, apiv1.SettingsProblem{Field: "values.mcp.dynamic_registration",
			Message: "no MCP client can connect: dynamic registration is off and no clients are listed"})
	}
	return errs, warns
}

func (s *Service) effectiveString(doc *stored, key string) string {
	raw, _ := s.effective(s.idx[key], doc)
	var v string
	_ = json.Unmarshal(raw, &v)
	return v
}

func hostOnly(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Hostname()
}

// privateHost says why a URL's host is not publicly reachable ("" when
// it looks public): RFC 1918 / unique-local, loopback, link-local or a
// local-only name.
func privateHost(raw string) string {
	h := hostOnly(raw)
	if ip, err := netip.ParseAddr(h); err == nil {
		switch {
		case ip.IsLoopback():
			return "a loopback address"
		case ip.IsPrivate():
			return "a private (RFC 1918) address"
		case ip.IsLinkLocalUnicast():
			return "a link-local address"
		}
		return ""
	}
	l := strings.ToLower(h)
	if l == "localhost" || strings.HasSuffix(l, ".local") || strings.HasSuffix(l, ".internal") || strings.HasSuffix(l, ".lan") || !strings.Contains(l, ".") {
		return "a local-only name"
	}
	return ""
}

// Suggested are values the console offers for unset keys: the callback
// URLs from the public URL's host and the node listener port.
func (s *Service) Suggested() map[string]json.RawMessage {
	b := s.base()
	out := map[string]json.RawMessage{}
	if b.PublicURL == "" || b.NodeListen == "" {
		return out
	}
	u, err := url.Parse(b.PublicURL)
	_, port, perr := net.SplitHostPort(b.NodeListen)
	if err != nil || perr != nil || u.Hostname() == "" {
		return out
	}
	cb, _ := json.Marshal("https://" + net.JoinHostPort(u.Hostname(), port))
	out["cloud.callback_url"], out["remote.callback_url"] = cb, cb
	return out
}

// ---- stored credential references inside lists ----

// checkListRefs verifies that remote targets naming a stored credential
// name one of a kind their transport accepts.
func checkListRefs(r *store.ReadTx, values map[string]json.RawMessage) error {
	raw, ok := values["remote.targets"]
	if !ok {
		return nil
	}
	var targets []apiv1.SettingsRemoteTarget
	_ = json.Unmarshal(raw, &targets)
	for i, t := range targets {
		if !strings.HasPrefix(t.Credential, apiv1.PrefixStoredCredential+"_") {
			continue
		}
		f := fmt.Sprintf("values.remote.targets[%d].credential", i)
		res, err := r.Get(apiv1.ResourceStoredCredential, t.Credential)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "stored credential %s does not exist", t.Credential).WithField(f)
		}
		if err != nil {
			return err
		}
		var sc apiv1.StoredCredential
		_ = json.Unmarshal(res.Data, &sc)
		if want := apiv1.RemoteTargetCredentialKinds[t.Transport]; !slices.Contains(want, sc.Kind) {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "stored credential %s is %s; %s targets need %s", t.Credential, sc.Kind,
				t.Transport, strings.Join(want, " or ")).WithField(f)
		}
	}
	return nil
}

// listRefCount counts remote targets naming credential id.
func listRefCount(values map[string]json.RawMessage, id string) int {
	var targets []apiv1.SettingsRemoteTarget
	_ = json.Unmarshal(values["remote.targets"], &targets)
	n := 0
	for _, t := range targets {
		if t.Credential == id {
			n++
		}
	}
	return n
}

// ReauthKeys lists the keys with SettingKey.Reauth whose value differs
// between the current document and values.
func (s *Service) ReauthKeys(ctx context.Context, values map[string]json.RawMessage) ([]string, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var doc stored
	if err := st.View(ctx, func(r *store.ReadTx) error {
		var err error
		doc, _, err = load(r)
		return err
	}); err != nil {
		return nil, err
	}
	var out []string
	for _, ch := range apiv1.DiffSettings(doc.Current.Values, values) {
		if s.idx[ch.Key].Reauth {
			out = append(out, ch.Key)
		}
	}
	return out, nil
}

// StringValue is key's live effective value as text ("" when unset or not
// text).
func (s *Service) StringValue(key string) string {
	raw, _ := s.Value(key)
	var v string
	_ = json.Unmarshal(raw, &v)
	return v
}

// ListValue is key's live effective value as a list of text.
func (s *Service) ListValue(key string) []string {
	raw, _ := s.Value(key)
	var v []string
	_ = json.Unmarshal(raw, &v)
	return v
}

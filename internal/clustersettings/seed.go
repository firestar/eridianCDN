package clustersettings

import (
	"encoding/json"
	"os"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// FileSeed returns the configuration-file values of cluster settings
// keys (apiv1.SettingKey.FileKey) that are set in cfg, canonicalized.
// Values the catalog refuses are left out (the file was validated at
// start-up, so this only drops what the catalog bounds more tightly).
// CA files (ca_file) seed the uploaded-PEM keys with their content when
// readable; password files are never seeded (secrets stay out of the
// document; see the file-credential import).
func FileSeed(cfg *config.Config) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	if cfg == nil || cfg.Controller == nil {
		return out
	}
	idx := apiv1.KeyIndex(apiv1.ClusterSettingKeys())
	put := func(key string, v any) {
		k, ok := idx[key]
		if !ok {
			return
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		if c, err := k.CheckValue(raw); err == nil {
			out[key] = c
		}
	}
	putStr := func(key, v string) {
		if v != "" {
			put(key, v)
		}
	}
	putDur := func(key string, d config.Duration) {
		if d != 0 {
			put(key, apiv1.FormatDuration(time.Duration(d)))
		}
	}
	putPEM := func(key, file string) {
		if file == "" {
			return
		}
		if b, err := os.ReadFile(file); err == nil && len(b) <= apiv1.MaxSettingText {
			put(key, string(b))
		}
	}
	c := cfg.Controller
	if len(c.AllowOriginNetworks) > 0 {
		put("origins.allow_networks", c.AllowOriginNetworks)
	}
	if len(c.OriginCredentials) > 0 {
		var owners []apiv1.SettingsOriginCredential
		for _, o := range c.OriginCredentials {
			owners = append(owners, apiv1.SettingsOriginCredential{Name: o.Name, Customers: o.Customers})
		}
		put("origins.credentials", owners)
	}
	if cl := c.Cloud; cl != nil {
		// controller.cloud.callback_url is retired (card PD2): not imported.
		putDur("cloud.enroll_timeout", cl.EnrollTimeout)
		if cl.Concurrency > 0 {
			put("cloud.concurrency", cl.Concurrency)
		}
		if len(cl.Packages) > 0 {
			var pk []apiv1.SettingsPackage
			for _, p := range cl.Packages {
				pk = append(pk, apiv1.SettingsPackage{OS: p.OS, Arch: p.Arch, URL: p.URL, SHA256: p.SHA256})
			}
			put("cloud.packages", pk)
		}
	}
	if r := c.RemoteEnroll; r != nil {
		if r.Concurrency > 0 {
			put("remote.concurrency", r.Concurrency)
		}
		putStr("remote.package_dir", r.PackageDir)
		if len(r.TrustedKeys) > 0 {
			put("remote.trusted_keys", r.TrustedKeys)
		}
		if len(r.Targets) > 0 {
			var ts []apiv1.SettingsRemoteTarget
			for _, t := range r.Targets {
				st := apiv1.SettingsRemoteTarget{Name: t.Name, Transport: string(t.Transport), Address: t.Address, HostKey: t.HostKey,
					Credential: t.Credential, User: t.User, OS: t.OS, Arch: t.Arch, Package: t.Package, Become: t.Become,
					Network: string(t.Network), Control: t.ControlListen}
				for _, role := range t.Roles {
					st.Roles = append(st.Roles, string(role))
				}
				ts = append(ts, st)
			}
			put("remote.targets", ts)
		}
	}
	if a := c.ACME; a != nil {
		putStr("acme.directory_url", a.DirectoryURL)
		putStr("acme.email", a.Email)
		if a.AcceptTerms {
			put("acme.accept_terms", true)
		}
		putPEM("acme.ca_pem", a.CAFile)
	}
	if s := c.SMTP; s != nil {
		putStr("smtp.host", s.Host)
		if s.Port > 0 {
			put("smtp.port", s.Port)
		}
		putStr("smtp.security", s.Security)
		putStr("smtp.from", s.From)
		putStr("smtp.username", s.Username)
		putStr("smtp.hello_name", s.HelloName)
		putDur("smtp.timeout", s.Timeout)
		putPEM("smtp.ca_pem", s.CAFile)
	}
	if m := c.MCP; m != nil {
		if m.Enabled {
			put("mcp.enabled", true)
		}
		if len(m.AllowedOrigins) > 0 {
			put("mcp.allowed_origins", m.AllowedOrigins)
		}
		putDur("mcp.access_token_ttl", m.AccessTokenTTL)
		putDur("mcp.refresh_token_ttl", m.RefreshTokenTTL)
		if m.DynamicRegistration != nil {
			put("mcp.dynamic_registration", *m.DynamicRegistration)
		}
		if len(m.Clients) > 0 {
			var cs []apiv1.SettingsMCPClient
			for _, x := range m.Clients {
				cs = append(cs, apiv1.SettingsMCPClient{ID: x.ID, Name: x.Name, RedirectURIs: x.RedirectURIs})
			}
			put("mcp.clients", cs)
		}
	}
	return out
}

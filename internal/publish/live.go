package publish

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
)

// Live node settings for edges (card ST3): values the controller delivers
// in ClusterSnapshot.node_settings replace the configuration file's
// without a restart.

// newOriginClient returns the origin HTTP client for allow.
func newOriginClient(allow []netip.Prefix) *http.Client {
	return &http.Client{Transport: originTransport(allow),
		// Redirects are answers, never followed: following could leave
		// the configured origin (and its restrictions).
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// SetCacheMax bounds the proxy cache (edge.cache_max_bytes); n <= 0 goes
// back to the configured MaxBytes. Lowering it evicts at once.
func (p *Proxy) SetCacheMax(n int64) error {
	if err := p.init(); err != nil {
		return err
	}
	if n <= 0 {
		n = p.MaxBytes
	}
	if n < apiv1.MinEdgeCacheBytes {
		return fmt.Errorf("cache size %d is below %d bytes", n, apiv1.MinEdgeCacheBytes)
	}
	if p.cache.limit() != n {
		p.cache.resize(n)
		p.log().Info("proxy cache size set", "max_bytes", n)
	}
	return nil
}

// CacheMax is the cache bound in use.
func (p *Proxy) CacheMax() int64 {
	if p.init() != nil {
		return 0
	}
	return p.cache.limit()
}

// SetAllow replaces the non-public networks origins may resolve to
// (edge.allow_origin_networks); nil goes back to the configured Allow. New
// connections use them at once; idle ones to old addresses are closed.
func (p *Proxy) SetAllow(allow []netip.Prefix, override bool) error {
	if err := p.init(); err != nil {
		return err
	}
	if !override {
		allow = p.Allow
	}
	old := p.client.Swap(newOriginClient(allow))
	if old != nil {
		old.CloseIdleConnections()
	}
	return nil
}

// SetStoredCredentials replaces the stored origin credentials the
// controller pushed (memory only). Credentials are found by ID and by
// name; a name a file credential also has resolves to the pushed one.
func (p *Proxy) SetStoredCredentials(ms []apiv1.OriginCredentialMaterial) {
	if p.init() != nil {
		return
	}
	byID := make(map[string]awsCredential, len(ms))
	byName := make(map[string]awsCredential, len(ms))
	for _, m := range ms {
		c := awsCredential{AccessKeyID: m.AccessKeyID, SecretAccessKey: m.SecretAccessKey, SessionToken: m.SessionToken}
		byID[m.ID] = c
		if _, dup := byName[m.Name]; !dup {
			byName[m.Name] = c
		}
	}
	p.creds.setStored(byID, byName)
}

// FileCredentialNames lists the edge.origin_credentials names.
func (p *Proxy) FileCredentialNames() []string {
	out := make([]string, 0, len(p.Credentials))
	for n := range p.Credentials {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// FileCredential reads file credential name (for an upload the operator
// asked for). Errors never carry file content.
func (p *Proxy) FileCredential(name string) (apiv1.OriginKeys, error) {
	file, ok := p.Credentials[name]
	if !ok {
		return apiv1.OriginKeys{}, fmt.Errorf("credential %q is not configured on this edge", name)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return apiv1.OriginKeys{}, fmt.Errorf("credential %q: %w", name, err)
	}
	var k apiv1.OriginKeys
	if json.Unmarshal(b, &k) != nil || !k.Valid() {
		return apiv1.OriginKeys{}, fmt.Errorf("credential %q: file must be JSON with access_key_id and secret_access_key", name)
	}
	return k, nil
}

// SetPublicHTTPSPort overrides the port in HTTPS redirects and Alt-Svc
// (edge.public_https_port); 0 goes back to HTTPSPort/AltSvc.
func (e *Edge) SetPublicHTTPSPort(port int) { e.livePort.Store(int64(port)) }

// publicPorts returns the HTTPS port and Alt-Svc value in use.
func (e *Edge) publicPorts() (int, string) {
	port := int(e.livePort.Load())
	if port == 0 {
		return e.HTTPSPort, e.AltSvc
	}
	alt := e.AltSvc
	if alt != "" {
		if i := strings.Index(alt, `":`); i >= 0 {
			if j := strings.Index(alt[i+2:], `"`); j >= 0 {
				alt = alt[:i+2] + strconv.Itoa(port) + alt[i+2+j:]
			}
		}
	}
	return port, alt
}

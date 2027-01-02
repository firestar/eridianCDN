// Package acmedns publishes ACME DNS-01 challenge records (card PD5): DNS
// provider resources (dns_provider, dnsp_...), their API secrets as
// stored credentials (internal/secrets, kinds dns.<kind>), adapters for
// Cloudflare, Route 53, Azure DNS, Google Cloud DNS and RFC 2136, the
// propagation check against the zone's nameservers, and cleanup. Every
// call is outbound from the controller: nothing has to reach it.
package acmedns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Options configure the Service.
type Options struct {
	Logger  *slog.Logger
	Secrets *secrets.Service
	// Changed is called after committed writes (control.Service.Notify).
	Changed func()
	Now     func() time.Time
	// HTTPClient calls the provider APIs (default: 30s timeout).
	HTTPClient *http.Client
	// Endpoints override the provider API base URLs (tests).
	Endpoints Endpoints
	// Dial opens DNS connections (default net.Dialer).
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// LookupNS returns the authoritative nameserver host names of a zone
	// (default net.DefaultResolver).
	LookupNS func(ctx context.Context, zone string) ([]string, error)
	// Poll is the propagation and change-status poll interval (default 2s).
	Poll time.Duration
}

// Service manages DNS providers and publishes DNS-01 records.
type Service struct {
	src    auth.StoreSource
	opts   Options
	log    *slog.Logger
	env    env
	tokens tokenCache
	// challenges are the DNS-01 records being published now (records
	// editor: owner acme, locked).
	challenges challengeSet
	// hosted writes into hosted domains (kind eridian, card D4).
	hosted Hosted
}

// New returns a Service.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if opts.Dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second}
		opts.Dial = d.DialContext
	}
	if opts.LookupNS == nil {
		opts.LookupNS = func(ctx context.Context, zone string) ([]string, error) {
			ns, err := net.DefaultResolver.LookupNS(ctx, zone)
			var out []string
			for _, n := range ns {
				out = append(out, strings.TrimSuffix(n.Host, "."))
			}
			return out, err
		}
	}
	if opts.Poll <= 0 {
		opts.Poll = 2 * time.Second
	}
	s := &Service{src: src, opts: opts, log: opts.Logger}
	s.env = env{hc: opts.HTTPClient, ep: opts.Endpoints.withDefaults(), now: func() time.Time { return opts.Now().UTC() }, dial: opts.Dial, poll: opts.Poll}
	return s
}

func (s *Service) store() (*store.Store, error) {
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

func (s *Service) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

func mustJSON(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

// ---- stored credential kinds ----

// Register adds the kinds dns.<kind> to the secrets service.
func (s *Service) Register() {
	if s.opts.Secrets == nil {
		return
	}
	for _, k := range apiv1.DNSProviderKinds() {
		k := k
		kind := secrets.Kind{
			Name:    k.CredentialKind(),
			Prepare: func(data json.RawMessage) ([]byte, error) { return prepareCredential(k, data) },
			UsedBy: func(r *store.ReadTx, id string) (int, error) {
				n := 0
				err := eachProvider(r, func(p apiv1.DNSProvider) { n += map[bool]int{true: 1}[p.AuthRef == id] })
				return n, err
			},
		}
		if k != apiv1.DNSRFC2136 {
			kind.Check = func(ctx context.Context, data []byte) apiv1.CredentialCheck { return s.checkCredential(ctx, k, data) }
		}
		s.opts.Secrets.Register(kind)
	}
}

// prepareCredential validates kind k's data: text fields only, the
// required ones present; errors name fields, never values.
func prepareCredential(k apiv1.DNSProviderKind, data json.RawMessage) ([]byte, error) {
	fields := apiv1.DNSCredentialFields[k]
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data must be an object of text fields").WithField("data")
	}
	for f := range m {
		if !slices.Contains(fields, f) {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "data.%s is not a field of %s (fields: %s)", f, k.CredentialKind(),
				strings.Join(fields, ", ")).WithField("data." + f)
		}
		if f != "service_account_json" {
			m[f] = strings.TrimSpace(m[f])
		}
		if len(m[f]) > 16<<10 {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "data.%s is too long", f).WithField("data." + f)
		}
	}
	required := map[apiv1.DNSProviderKind]int{apiv1.DNSCloudflare: 1, apiv1.DNSRoute53: 2, apiv1.DNSAzure: 3, apiv1.DNSGoogle: 1, apiv1.DNSRFC2136: 1}[k]
	for _, f := range fields[:required] {
		if m[f] == "" {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "data.%s is required", f).WithField("data." + f)
		}
	}
	switch k {
	case apiv1.DNSGoogle:
		if _, err := parseServiceAccount([]byte(m["service_account_json"])); err != nil {
			return nil, err
		}
	case apiv1.DNSRFC2136:
		if _, err := decodeTSIGSecret(m["tsig_secret"]); err != nil {
			return nil, err
		}
	}
	for f, v := range m {
		if v == "" {
			delete(m, f)
		}
	}
	return json.Marshal(m)
}

// checkCredential signs in (Test connection): an API call that needs
// valid credentials and nothing else.
func (s *Service) checkCredential(ctx context.Context, k apiv1.DNSProviderKind, data []byte) apiv1.CredentialCheck {
	chk := apiv1.CredentialCheck{Schema: apiv1.SchemaCredentialCheck, CheckedAt: s.env.now()}
	var m map[string]string
	if json.Unmarshal(data, &m) != nil {
		chk.ErrorCode, chk.Error = apiv1.CodeInvalidArgument, "unreadable data"
		return chk
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var err error
	switch k {
	case apiv1.DNSCloudflare:
		c := &cloudflare{env: &s.env, token: m["api_token"]}
		var out struct{ Status string }
		if err = c.do(ctx, http.MethodGet, "/user/tokens/verify", nil, &out); err == nil && out.Status != "active" {
			err = fmt.Errorf("cloudflare: the token is %s", out.Status)
		}
		chk.Account = "Cloudflare API token"
		if err != nil {
			// Account-owned API tokens (cfat_...) are not user tokens:
			// /user/tokens/verify refuses them although they work on
			// zones. Listing zones proves the token for both kinds.
			var zones []struct{ ID string }
			if zerr := c.do(ctx, http.MethodGet, "/zones?per_page=1", nil, &zones); zerr == nil {
				err, chk.Account = nil, "Cloudflare account API token"
			}
		}
	case apiv1.DNSRoute53:
		r := &route53{env: &s.env, keys: awsKeys{m["access_key_id"], m["secret_access_key"], m["session_token"]}}
		err = r.do(ctx, http.MethodGet, "/hostedzone", map[string][]string{"maxitems": {"1"}}, nil, nil)
		chk.Account = "AWS access key " + m["access_key_id"]
	case apiv1.DNSAzure:
		a := &azureDNS{env: &s.env, tokens: &tokenCache{}, key: "check", tenant: m["tenant_id"], client: m["client_id"], secret: m["client_secret"]}
		_, err = a.token(ctx)
		chk.Account = "Azure tenant " + m["tenant_id"]
	case apiv1.DNSGoogle:
		sa, perr := parseServiceAccount([]byte(m["service_account_json"]))
		if perr != nil {
			err = perr
			break
		}
		g := &googleDNS{env: &s.env, tokens: &tokenCache{}, key: "check", sa: sa}
		_, err = g.token(ctx)
		chk.Account = sa.ClientEmail
	}
	if err != nil {
		chk.ErrorCode, chk.Error = apiv1.CodePermissionDenied, truncate(err.Error(), 400)
		return chk
	}
	chk.OK = true
	return chk
}

// ---- resources ----

func decode(res store.Resource) (apiv1.DNSProvider, error) {
	var p apiv1.DNSProvider
	if err := json.Unmarshal(res.Data, &p); err != nil {
		return p, apiv1.Wrap(apiv1.CodeInternal, err, "decode dns provider")
	}
	p.Revision = res.Revision
	return p, nil
}

func eachProvider(r *store.ReadTx, fn func(apiv1.DNSProvider)) error {
	after := ""
	for {
		page, err := r.List(apiv1.ResourceDNSProvider, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			p, err := decode(res)
			if err != nil {
				return err
			}
			fn(p)
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// certificatesUsing lists the managed certificates whose challenges name
// provider id.
func certificatesUsing(r *store.ReadTx, id string) ([]string, error) {
	var out []string
	after := ""
	for {
		page, err := r.List(apiv1.ResourceCertificate, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, res := range page {
			var c apiv1.Certificate
			if json.Unmarshal(res.Data, &c) == nil && slices.Contains(apiv1.DNSProviderIDs(c.Challenges), id) {
				out = append(out, res.ID)
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

func load(r *store.ReadTx, id string) (apiv1.DNSProvider, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixDNSProvider); err != nil {
		return apiv1.DNSProvider{}, err.(*apiv1.Error).WithField("id")
	}
	res, err := r.Get(apiv1.ResourceDNSProvider, id)
	if err != nil {
		return apiv1.DNSProvider{}, err
	}
	p, err := decode(res)
	if err != nil {
		return p, err
	}
	users, err := certificatesUsing(r, id)
	if err != nil {
		return p, err
	}
	zones, err := zonesUsing(r, id)
	if err != nil {
		return p, err
	}
	sites, err := sitesUsing(r, id)
	p.UsedBy, p.UsedByZones = len(users)+len(zones)+len(sites), len(zones)
	return p, err
}

// zonesUsing lists the zone routes whose managed DNS (v41) names
// provider id.
func zonesUsing(r *store.ReadTx, id string) ([]string, error) {
	var out []string
	after := ""
	for {
		page, err := r.List(apiv1.ResourceZone, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, res := range page {
			var z apiv1.ZoneRoute
			if json.Unmarshal(res.Data, &z) == nil && z.DNS != nil && z.DNS.ProviderID == id {
				out = append(out, res.ID)
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// sitesUsing lists the site services whose managed DNS (contract v51,
// delivery.dns) names provider id.
func sitesUsing(r *store.ReadTx, id string) ([]string, error) {
	var out []string
	after := ""
	for {
		page, err := r.List(apiv1.ResourceService, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, res := range page {
			var sv apiv1.Service
			if json.Unmarshal(res.Data, &sv) == nil && sv.Delivery.Site() && sv.Delivery.DNS != nil && sv.Delivery.DNS.ProviderID == id {
				out = append(out, res.ID)
			}
		}
		if len(page) < 1000 {
			return out, nil
		}
		after = page[len(page)-1].ID
	}
}

// checkRefs validates what p references inside the write transaction:
// the stored credential exists and has p's kind; names are unique.
func checkRefs(r *store.ReadTx, p *apiv1.DNSProvider) error {
	if !p.Kind.NeedsCredential() {
		// Kind eridian (card D4): no credential; zones are hosted domains.
		if err := checkHostedZones(r, p); err != nil {
			return err
		}
	} else if e, ok, err := secrets.Lookup(r, p.AuthRef); err != nil {
		return err
	} else if !ok {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "stored credential %s does not exist", p.AuthRef).WithField("auth_ref")
	} else if e.Kind != p.Kind.CredentialKind() {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "stored credential %s is %s; %s needs %s", p.AuthRef, e.Kind, p.Kind, p.Kind.CredentialKind()).WithField("auth_ref")
	}
	var dup error
	if err := eachProvider(r, func(o apiv1.DNSProvider) {
		if o.ID != p.ID && o.Name == p.Name {
			dup = apiv1.Errorf(apiv1.CodeAlreadyExists, "a DNS provider named %q exists", p.Name).WithField("name")
		}
	}); err != nil {
		return err
	}
	return dup
}

func (s *Service) fromRequest(p *apiv1.DNSProvider, req apiv1.DNSProviderRequest) {
	p.Name, p.Kind, p.AuthRef, p.Zones, p.Settings = req.Name, req.Kind, req.AuthRef, slices.Clone(req.Zones), req.Settings
	p.Nameservers, p.PropagationSeconds, p.TTL = slices.Clone(req.Nameservers), req.PropagationSeconds, req.TTL
}

// Create adds a provider.
func (s *Service) Create(ctx context.Context, actor apiv1.Actor, req apiv1.DNSProviderRequest) (apiv1.DNSProvider, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return apiv1.DNSProvider{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.DNSProvider{}, err
	}
	p := apiv1.DNSProvider{Schema: apiv1.SchemaDNSProvider, ID: apiv1.NewID(apiv1.PrefixDNSProvider), CreatedBy: actor.ID, CreatedAt: s.env.now()}
	s.fromRequest(&p, req)
	err = st.Update(ctx, func(tx *store.Tx) error {
		if err := checkRefs(&tx.ReadTx, &p); err != nil {
			return err
		}
		rev, err := tx.Create(apiv1.ResourceDNSProvider, p.ID, mustJSON(stored(p)), store.Change{Actor: actor, Summary: "DNS provider added",
			EventData: eventData(p)})
		p.Revision = rev.Number
		return err
	})
	if err != nil {
		return apiv1.DNSProvider{}, err
	}
	s.changed()
	return p, nil
}

// stored drops derived fields.
func stored(p apiv1.DNSProvider) apiv1.DNSProvider {
	p.UsedBy, p.UsedByZones, p.Revision = 0, 0, 0
	return p
}

func eventData(p apiv1.DNSProvider) json.RawMessage {
	return mustJSON(map[string]any{"name": p.Name, "kind": p.Kind, "zones": p.Zones, "auth_ref": p.AuthRef})
}

// Get returns provider id.
func (s *Service) Get(ctx context.Context, id string) (p apiv1.DNSProvider, err error) {
	st, err := s.store()
	if err != nil {
		return p, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		p, err = load(r, id)
		return err
	})
	return p, err
}

// List returns every provider by name.
func (s *Service) List(ctx context.Context) ([]apiv1.DNSProvider, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	out := []apiv1.DNSProvider{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		var ids []string
		if err := eachProvider(r, func(p apiv1.DNSProvider) { ids = append(ids, p.ID) }); err != nil {
			return err
		}
		for _, id := range ids {
			p, err := load(r, id)
			if err != nil {
				return err
			}
			out = append(out, p)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}

// Update replaces provider id at revision expected (the last test is
// kept only when nothing it depends on changed).
func (s *Service) Update(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.DNSProviderRequest) (apiv1.DNSProvider, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return apiv1.DNSProvider{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.DNSProvider{}, err
	}
	var p apiv1.DNSProvider
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := load(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceDNSProvider, id, expected, cur.Revision); err != nil {
			return err
		}
		if cur.Kind != req.Kind {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "DNS provider %s is %s; its kind cannot change (add a new provider)", id, cur.Kind).WithField("kind")
		}
		p = cur
		s.fromRequest(&p, req)
		if p.AuthRef != cur.AuthRef || !slices.Equal(p.Zones, cur.Zones) || p.Settings != cur.Settings {
			p.LastTest = nil
		}
		if err := checkRefs(&tx.ReadTx, &p); err != nil {
			return err
		}
		rev, err := tx.Update(apiv1.ResourceDNSProvider, id, cur.Revision, mustJSON(stored(p)), store.Change{Actor: actor, Summary: "DNS provider updated",
			EventData: eventData(p)})
		p.Revision = rev.Number
		return err
	})
	if err != nil {
		return apiv1.DNSProvider{}, err
	}
	s.tokens.drop(p.AuthRef + "/" + id + "/")
	s.changed()
	return p, nil
}

// Delete removes provider id; refused while a certificate or a zone
// route's managed DNS (v41) uses it.
func (s *Service) Delete(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := load(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceDNSProvider, id, expected, cur.Revision); err != nil {
			return err
		}
		users, err := certificatesUsing(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if len(users) > 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate %s uses DNS provider %s for dns-01; change its challenges first", users[0], id).
				WithDetail("certificate_id", users[0])
		}
		zones, err := zonesUsing(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if len(zones) > 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "zone route %s manages its DNS records through DNS provider %s; change its dns first", zones[0], id).
				WithDetail("zone_id", zones[0])
		}
		sites, err := sitesUsing(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if len(sites) > 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "site service %s manages the DNS records of its domains through DNS provider %s; change its delivery.dns first", sites[0], id).
				WithDetail("service_id", sites[0])
		}
		_, err = tx.Delete(apiv1.ResourceDNSProvider, id, cur.Revision, store.Change{Actor: actor, Summary: "DNS provider deleted", EventData: eventData(cur)})
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

// Test signs in and finds every zone; the result is recorded on the
// provider (LastTest) and shown in readiness.
func (s *Service) Test(ctx context.Context, actor apiv1.Actor, id string) (apiv1.DNSProvider, error) {
	p, err := s.Get(ctx, id)
	if err != nil {
		return p, err
	}
	res := apiv1.DNSProviderTest{At: s.env.now(), OK: true, Zones: map[string]string{}}
	api, err := s.api(ctx, p)
	if err != nil {
		res.OK, res.Message = false, truncate(err.Error(), 400)
	} else {
		tctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		var fails []string
		for _, z := range p.Zones {
			zid, err := api.ZoneID(tctx, z)
			if err != nil {
				fails = append(fails, err.Error())
				continue
			}
			res.Zones[z] = zid
		}
		cancel()
		if len(fails) > 0 {
			res.OK, res.Message = false, truncate(strings.Join(fails, "; "), 400)
		} else {
			res.Message = fmt.Sprintf("signed in; found %d zone(s)", len(p.Zones))
		}
	}
	st, err := s.store()
	if err != nil {
		return p, err
	}
	err = st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		cur, err := load(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		cur.LastTest = &res
		rev, err := tx.Update(apiv1.ResourceDNSProvider, id, cur.Revision, mustJSON(stored(cur)), store.Change{Actor: actor,
			Summary:   map[bool]string{true: "DNS provider test passed", false: "DNS provider test failed"}[res.OK],
			EventData: mustJSON(map[string]any{"ok": res.OK, "message": res.Message})})
		cur.Revision = rev.Number
		p = cur
		return err
	})
	if err == nil {
		s.changed()
	}
	return p, err
}

// api builds p's adapter with its stored credential.
func (s *Service) api(ctx context.Context, p apiv1.DNSProvider) (zoneAPI, error) {
	if p.Kind == apiv1.DNSEridian {
		return s.eridianAPI(p) // card D4: hosted domains, no credential
	}
	if s.opts.Secrets == nil {
		return nil, apiv1.NewError(apiv1.CodeFailedPrecondition, "stored credentials are not available on this controller")
	}
	b, err := s.opts.Secrets.Read(ctx, p.AuthRef, p.Kind.CredentialKind())
	if err != nil {
		return nil, fmt.Errorf("stored credential %s: %w", p.AuthRef, err)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, apiv1.NewError(apiv1.CodeInternal, "stored DNS credential is unreadable")
	}
	return s.newAPI(p, m)
}

// ---- DNS-01 records (certs.DNS) ----

// target resolves provider id, its adapter and the zone of domain.
func (s *Service) target(ctx context.Context, id, domain string) (apiv1.DNSProvider, zoneAPI, zoneRef, error) {
	p, err := s.Get(ctx, id)
	if err != nil {
		return p, nil, zoneRef{}, fmt.Errorf("DNS provider %s: %w", id, err)
	}
	zone := apiv1.ZoneFor(p.Zones, domain)
	if zone == "" {
		return p, nil, zoneRef{}, fmt.Errorf("%s is in none of DNS provider %s's zones (%s)", domain, p.Name, strings.Join(p.Zones, ", "))
	}
	api, err := s.api(ctx, p)
	if err != nil {
		return p, nil, zoneRef{}, err
	}
	zid, err := api.ZoneID(ctx, zone)
	if err != nil {
		return p, nil, zoneRef{}, err
	}
	return p, api, zoneRef{Name: zone, ID: zid}, nil
}

// Present publishes values as TXT records at _acme-challenge.<domain>
// through provider id and waits until the zone's nameservers answer
// them (bounded by the provider's propagation time).
func (s *Service) Present(ctx context.Context, id, domain string, values []string) error {
	p, api, z, err := s.target(ctx, id, domain)
	if err != nil {
		return err
	}
	name := apiv1.ACMERecordName(domain)
	if p.Kind == apiv1.DNSEridian {
		return s.presentHosted(ctx, p, api, z, name, values) // card D4
	}
	s.challenges.begin(id, name, s.challengeCert(ctx, id, name))
	if err := api.Add(ctx, z, name, values, p.RecordTTL()); err != nil {
		s.challenges.end(id, name)
		return fmt.Errorf("publish TXT %s: %w", name, err)
	}
	s.log.Info("ACME DNS-01 record published", "provider", p.ID, "record", name, "values", len(values))
	return s.waitPropagation(ctx, p, z.Name, name, values)
}

// CleanUp removes values from _acme-challenge.<domain> (other values
// stay).
func (s *Service) CleanUp(ctx context.Context, id, domain string, values []string) error {
	p, api, z, err := s.target(ctx, id, domain)
	if err != nil {
		return err
	}
	name := apiv1.ACMERecordName(domain)
	if p.Kind == apiv1.DNSEridian {
		return s.cleanupHosted(ctx, api, z, name, values) // card D4
	}
	if err := api.Remove(ctx, z, name, values); err != nil {
		return fmt.Errorf("remove TXT %s: %w", name, err)
	}
	s.challenges.end(id, name)
	s.log.Info("ACME DNS-01 record removed", "provider", id, "record", name)
	return nil
}

// nameservers returns the servers the propagation check asks.
func (s *Service) nameservers(ctx context.Context, p apiv1.DNSProvider, zone string) ([]string, error) {
	if len(p.Nameservers) > 0 {
		return p.Nameservers, nil
	}
	hosts, err := s.opts.LookupNS(ctx, zone)
	if err != nil || len(hosts) == 0 {
		return nil, fmt.Errorf("cannot find the nameservers of %s (NS lookup failed); set the provider's nameservers", zone)
	}
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, net.JoinHostPort(h, "53"))
	}
	sort.Strings(out)
	return out, nil
}

// waitPropagation polls every nameserver until all answer every value.
func (s *Service) waitPropagation(ctx context.Context, p apiv1.DNSProvider, zone, name string, values []string) error {
	ctx, cancel := context.WithTimeout(ctx, p.Propagation())
	defer cancel()
	servers, err := s.nameservers(ctx, p, zone)
	if err != nil {
		return err
	}
	pending := slices.Clone(servers)
	last := map[string]string{}
	for {
		var next []string
		for _, srv := range pending {
			qctx, qc := context.WithTimeout(ctx, 5*time.Second)
			got, err := queryTXT(qctx, s.opts.Dial, srv, name)
			qc()
			switch {
			case err != nil:
				last[srv] = err.Error()
				next = append(next, srv)
			case len(minus(values, got)) > 0:
				last[srv] = fmt.Sprintf("%d of %d values", len(values)-len(minus(values, got)), len(values))
				next = append(next, srv)
			}
		}
		if pending = next; len(pending) == 0 {
			s.log.Info("ACME DNS-01 record visible at every nameserver", "record", name, "nameservers", len(servers))
			return nil
		}
		select {
		case <-ctx.Done():
			var why []string
			for _, srv := range pending {
				why = append(why, srv+" ("+last[srv]+")")
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("TXT %s not visible within %s at %s", name, p.Propagation(), strings.Join(why, ", "))
			}
			return ctx.Err()
		case <-time.After(s.opts.Poll):
		}
	}
}

// Readiness checks whether domain can be validated over dns-01 with
// provider id.
func (s *Service) Readiness(ctx context.Context, id, domain string) []apiv1.CertificateCheck {
	var out []apiv1.CertificateCheck
	block := func(cid, title, detail, fix string) []apiv1.CertificateCheck {
		return append(out, apiv1.CertificateCheck{ID: cid, Status: apiv1.ReadyBlocking, Title: title, Detail: detail, Fix: fix})
	}
	st, err := s.store()
	if err != nil {
		return block("dns_provider", "The controller is starting", "", "")
	}
	var p apiv1.DNSProvider
	var cred apiv1.StoredCredential
	var credOK bool
	err = st.View(ctx, func(r *store.ReadTx) error {
		if p, err = load(r, id); err != nil {
			return err
		}
		cred, credOK, err = secrets.Lookup(r, p.AuthRef)
		return err
	})
	if err != nil {
		return block("dns_provider", "DNS provider "+id+" does not exist", "", "Pick a DNS provider, or add one under Accounts › DNS providers.")
	}
	if p.Kind == apiv1.DNSEridian {
		return s.hostedReadiness(ctx, p, domain) // card D4
	}
	switch {
	case !credOK:
		return block("dns_credential", "The provider's stored credential is missing",
			fmt.Sprintf("%s names stored credential %s, which does not exist.", p.Name, p.AuthRef), "Edit the DNS provider and pick or add a credential.")
	case cred.Kind != p.Kind.CredentialKind():
		return block("dns_credential", "The provider's stored credential has the wrong kind",
			fmt.Sprintf("%s needs a %s credential; %s is %s.", p.Name, p.Kind.CredentialKind(), cred.Name, cred.Kind), "Edit the DNS provider.")
	}
	zone := apiv1.ZoneFor(p.Zones, domain)
	if zone == "" {
		return block("dns_zone", fmt.Sprintf("%s is not in a zone of %s", domain, p.Name),
			"Zones: "+strings.Join(p.Zones, ", ")+".", "Add the domain's zone to the provider, or pick another provider.")
	}
	ns := "the zone's authoritative nameservers"
	if len(p.Nameservers) > 0 {
		ns = strings.Join(p.Nameservers, ", ")
	}
	out = append(out, apiv1.CertificateCheck{ID: "dns_zone", Status: apiv1.ReadyOK, Title: fmt.Sprintf("%s publishes TXT %s in zone %s", p.Name, apiv1.ACMERecordName(domain), zone),
		Detail: fmt.Sprintf("No inbound port is needed: the controller calls the %s API (outbound), waits up to %s until %s answer the record, "+
			"then the CA validates it and the record is removed. Wildcards work.", p.Kind, p.Propagation(), ns)})
	switch t := p.LastTest; {
	case t == nil:
		out = append(out, apiv1.CertificateCheck{ID: "dns_test", Status: apiv1.ReadyWarning, Title: "The DNS provider was not tested yet",
			Fix: "Test the provider: it signs in and looks up every zone."})
	case !t.OK:
		out = append(out, apiv1.CertificateCheck{ID: "dns_test", Status: apiv1.ReadyWarning, Title: "The last DNS provider test failed",
			Detail: t.Message, Fix: "Fix the credential or zone and test again."})
	case t.Zones[zone] == "":
		out = append(out, apiv1.CertificateCheck{ID: "dns_test", Status: apiv1.ReadyWarning, Title: "Zone " + zone + " was not part of the last test",
			Fix: "Test the provider again."})
	default:
		out = append(out, apiv1.CertificateCheck{ID: "dns_test", Status: apiv1.ReadyOK, Title: "DNS provider test passed",
			Detail: "Tested " + t.At.Format(time.RFC3339) + ": " + t.Message})
	}
	return out
}

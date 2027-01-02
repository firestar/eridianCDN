package acmedns

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Record editing for provider domains (card D3, contract v48 section 10):
// every adapter lists a whole zone (paged, bounded, with a time limit),
// reads one record set, and replaces or deletes one record set of any
// editable type. Provider features the editor cannot represent are kept:
// such sets are read-only with a reason and never rewritten; on sets that
// are edited, per-record data the editor does not show (Cloudflare
// comments and tags, Azure metadata) stays on the records it keeps.
//
// Changes go through PreviewChanges and ApplyChanges (the provider half of
// POST /api/v1/dns/domains/{id}/changes[/preview], section 4.1): the same
// checks for both, a version check per set against the provider, changes in
// order, the first failure stops and later changes are reported as not
// tried. Eridian keeps no copy of provider records.

// MaxProviderRecords bounds the records one zone listing reads.
const MaxProviderRecords = 5 * apiv1.MaxDomainRecordSets

// DefaultListTimeout bounds one zone listing.
const DefaultListTimeout = 60 * time.Second

// ListOptions bound a zone listing.
type ListOptions struct {
	// MaxSets: more record sets fail with resource_exhausted (default
	// apiv1.MaxDomainRecordSets).
	MaxSets int
	// MaxRecords: more provider records fail with resource_exhausted
	// (default MaxProviderRecords).
	MaxRecords int
	// PageSize overrides the provider page size (tests; 0: provider
	// default).
	PageSize int
	// Timeout bounds the whole listing (default DefaultListTimeout);
	// exceeding it is unavailable.
	Timeout time.Duration
}

func (o ListOptions) withDefaults() ListOptions {
	if o.MaxSets <= 0 {
		o.MaxSets = apiv1.MaxDomainRecordSets
	}
	if o.MaxRecords <= 0 {
		o.MaxRecords = MaxProviderRecords
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultListTimeout
	}
	return o
}

// ZoneRecords is one provider zone as read now.
type ZoneRecords struct {
	ProviderID string
	Kind       apiv1.DNSProviderKind
	Zone       string // the domain (apex)
	ZoneID     string // the provider's ID of the zone
	// Sets are every record set, sorted by name then type (relative
	// names, canonical values, versions, owners, read-only reasons).
	Sets   []apiv1.DNSRecordSet
	ReadAt time.Time
}

// ProviderImport is a provider zone converted for a hosted domain
// (POST .../import with source provider, contract 5.1): Sets are
// normalized for a hosted domain (owner user, no proxied); Skipped and
// Warnings carry the contract's codes.
type ProviderImport struct {
	Zone     string
	Sets     []apiv1.DNSRecordSet
	Skipped  []apiv1.DNSWarning
	Warnings []apiv1.DNSWarning
	ReadAt   time.Time
}

// provSet is one record set as a provider holds it.
type provSet struct {
	Name    string // absolute, lowercase, no trailing dot
	Type    string // upper case
	TTL     int    // seconds; 0: automatic (Cloudflare)
	Values  []string
	Proxied *bool
	// proxiedAny: some record of the set is proxied (Cloudflare; a
	// read-only set may mix).
	proxiedAny bool
	// ReadOnly is why the editor may not change the set ("": editable).
	ReadOnly string
	// importable: read-only at the provider, but the values are
	// canonical, so an import into a hosted domain may take them.
	importable bool
	// Alias is the alias target (Route 53 alias, Azure alias resource).
	Alias string
	// Routing: a provider routing policy (weighted, geo, failover, ...).
	Routing bool
	// fp is the provider state of the set (record IDs, contents, etags);
	// its digest is the set's version.
	fp     string
	native any
}

// recordAPI is implemented by every adapter (cloudflare, route53, azureDNS,
// googleDNS, rfc2136).
type recordAPI interface {
	// listSets reads every record of zone z, calling l.add per page.
	listSets(ctx context.Context, z zoneRef, l *lister) ([]provSet, error)
	// readSet reads name's typ set (nil: absent).
	readSet(ctx context.Context, z zoneRef, name, typ string) (*provSet, error)
	// writeSet makes name's typ set want (nil: delete it); cur is the set
	// as just read (nil: absent). The write is conditional on cur where
	// the provider allows (revision_mismatch otherwise).
	writeSet(ctx context.Context, z zoneRef, cur, want *provSet) error
	// ttlFor is the TTL the provider stores for a requested TTL (0:
	// automatic) and why it differs ("" when it does not).
	ttlFor(ttl int, proxied bool) (int, string)
}

// settle checks a set read from a provider: editable type, canonical
// values; read-only otherwise. Never drops values.
func (ps *provSet) settle(provider string) {
	if !editableType(ps.Type) && ps.ReadOnly == "" {
		ps.ReadOnly = fmt.Sprintf("%s records are not edited by Eridian; change them at %s", ps.Type, provider)
	}
	vals, why := canonValues(ps.Type, ps.Values)
	ps.Values = vals
	if why != "" && ps.ReadOnly == "" {
		ps.ReadOnly = why
	}
	if why != "" || !editableType(ps.Type) {
		ps.importable = false
	}
}

// setVersion is the opaque version of a set with fingerprint fp.
func setVersion(fp string) string {
	sum := sha256.Sum256([]byte(fp))
	return hex.EncodeToString(sum[:10])
}

// fingerprint joins parts for setVersion.
func fingerprint(parts ...any) string {
	b, _ := json.Marshal(parts)
	return string(b)
}

// lister bounds a listing: page size and records seen.
type lister struct {
	size, max, seen int
}

func (l *lister) pageSize(def, hi int) int {
	n := def
	if l.size > 0 {
		n = l.size
	}
	return min(n, hi)
}

// add counts n records of a page.
func (l *lister) add(n int) error {
	l.seen += n
	if l.seen > l.max {
		return apiv1.Errorf(apiv1.CodeResourceExhausted, "the zone has more than %d records; Eridian edits zones of at most %d record sets", l.max, apiv1.MaxDomainRecordSets)
	}
	return nil
}

// errTransferRefused: the RFC 2136 primary refused the zone transfer.
var errTransferRefused = errors.New("zone transfer refused")

// provErr maps an adapter error to the API error (contract 10.2):
// network, 5xx and rate limits are unavailable; conflicts
// revision_mismatch; refusals failed_precondition. Messages carry the
// provider's answer, never credentials.
func provErr(err error) *apiv1.Error {
	if err == nil {
		return nil
	}
	var ae *apiv1.Error
	if errors.As(err, &ae) {
		if outer := err.Error(); outer != ae.Error() {
			// Keep what the adapter added ("2 of 3 record changes were made").
			c := *ae
			c.Message = truncate(strings.TrimSuffix(outer, ae.Error())+ae.Message, 400)
			return &c
		}
		return ae
	}
	msg := truncate(err.Error(), 400)
	if errors.Is(err, errTransferRefused) {
		return apiv1.NewError(apiv1.CodeFailedPrecondition, msg).WithDetail("reason", apiv1.WarnTransferRefused)
	}
	if errors.Is(err, errTSIGVerify) {
		return apiv1.NewError(apiv1.CodeFailedPrecondition, msg)
	}
	if errors.Is(err, errPrereq) {
		return apiv1.NewError(apiv1.CodeRevisionMismatch, msg)
	}
	var re *rcodeErr
	if errors.As(err, &re) {
		if re.rc == dnsmessage.RCodeServerFailure {
			return apiv1.NewError(apiv1.CodeUnavailable, msg)
		}
		return apiv1.NewError(apiv1.CodeFailedPrecondition, "the nameserver refused: "+msg)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apiv1.NewError(apiv1.CodeUnavailable, "the provider did not answer in time: "+msg)
	}
	if errors.Is(err, context.Canceled) {
		return apiv1.NewError(apiv1.CodeCanceled, msg)
	}
	switch st := statusOf(err); {
	case st == 0, st == 429, st >= 500:
		return apiv1.NewError(apiv1.CodeUnavailable, msg)
	case st == 409, st == 412:
		return apiv1.NewError(apiv1.CodeRevisionMismatch, "the record set changed at the provider since it was read: "+msg)
	case st == 401, st == 403:
		return apiv1.NewError(apiv1.CodeFailedPrecondition, "the provider refused the credential (check its permissions): "+msg)
	default:
		return apiv1.NewError(apiv1.CodeFailedPrecondition, "the provider refused the change: "+msg)
	}
}

var errChanged = apiv1.NewError(apiv1.CodeRevisionMismatch, "the record set changed at the provider since it was read; read the records again")

// ---- DNS-01 challenges in flight (owner acme) ----

type challengeSet struct {
	mu sync.Mutex
	m  map[string]*challenge // "<provider> <name>"
}

type challenge struct {
	n     int
	cert  string
	since time.Time
}

// challengeTTL drops a challenge whose cleanup never ran.
const challengeTTL = time.Hour

func (c *challengeSet) begin(provider, name, cert string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*challenge{}
	}
	k := provider + " " + name
	ch := c.m[k]
	if ch == nil || time.Since(ch.since) > challengeTTL {
		ch = &challenge{}
		c.m[k] = ch
	}
	ch.n++
	ch.since = time.Now()
	if cert != "" {
		ch.cert = cert
	}
}

func (c *challengeSet) end(provider, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := provider + " " + name
	if ch := c.m[k]; ch != nil {
		if ch.n--; ch.n <= 0 {
			delete(c.m, k)
		}
	}
}

// active returns the names (and certificates) of provider's challenges.
func (c *challengeSet) active(provider string) map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	for k, ch := range c.m {
		p, name, _ := strings.Cut(k, " ")
		if p == provider && time.Since(ch.since) <= challengeTTL {
			out[name] = ch.cert
		}
	}
	return out
}

// challengeCert finds the managed certificate whose dns-01 challenge
// through provider id publishes TXT name ("" when none is found).
func (s *Service) challengeCert(ctx context.Context, id, name string) string {
	st, err := s.store()
	if err != nil {
		return ""
	}
	found := ""
	_ = st.View(ctx, func(r *store.ReadTx) error {
		after := ""
		for {
			page, err := r.List(apiv1.ResourceCertificate, after, 1000)
			if err != nil {
				return err
			}
			for _, res := range page {
				var c apiv1.Certificate
				if json.Unmarshal(res.Data, &c) != nil {
					continue
				}
				for _, ch := range c.Challenges {
					if ch.Type == apiv1.ChallengeDNS01 && ch.DNSProviderID == id && apiv1.ACMERecordName(ch.Domain) == name && found == "" {
						found = res.ID
					}
				}
			}
			if len(page) < 1000 || found != "" {
				return nil
			}
			after = page[len(page)-1].ID
		}
	})
	return found
}

// ---- ownership ----

type ownerMap struct {
	zone map[string]string // "<absolute name>/<type>" -> zone ID
	ns   map[string]string // "<absolute name>/<type>" -> server ID (nameserver names, v50)
	acme map[string]string // absolute TXT name -> certificate ID
}

// ownersOf reads which records of provider id Eridian keeps: managed zone
// address records (dns_managed_records, v41), the addresses of nameserver
// names (dns_nameserver_records, v50) and DNS-01 challenges now.
func (s *Service) ownersOf(ctx context.Context, id string) (ownerMap, error) {
	o := ownerMap{zone: map[string]string{}, ns: map[string]string{}, acme: s.challenges.active(id)}
	st, err := s.store()
	if err != nil {
		return o, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		for into, q := range map[*map[string]string]string{
			&o.zone: `SELECT zone_id, name, type FROM dns_managed_records WHERE provider_id = ? AND managed = 1`,
			&o.ns:   `SELECT node_id, name, type FROM dns_nameserver_records WHERE provider_id = ? AND managed = 1`,
		} {
			rows, err := r.Query(q, id)
			if err != nil {
				return err
			}
			for rows.Next() {
				var ref, name, typ string
				if err := rows.Scan(&ref, &name, &typ); err != nil {
					rows.Close()
					return err
				}
				ref, _, _ = strings.Cut(ref, "|") // a record kept after the zone moved provider (D4, dnsrecords)
				(*into)[apiv1.NormalizeDomain(name)+"/"+typ] = ref
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return o, store.DBError(ctx, err, "read managed DNS records")
	}
	return o, nil
}

// apply marks rs (absolute name abs) with its owner: a zone route, or a
// site service (contract v51: dns_managed_records rows of owner_kind
// service carry the service ID).
func (o ownerMap) apply(rs *apiv1.DNSRecordSet, abs string) {
	if z, ok := o.zone[abs+"/"+string(rs.Type)]; ok {
		rs.Owner, rs.OwnerRef = apiv1.OwnerZone, z
		if strings.HasPrefix(z, apiv1.PrefixService+"_") {
			rs.Owner = apiv1.OwnerService
		}
		return
	}
	if n, ok := o.ns[abs+"/"+string(rs.Type)]; ok {
		rs.Owner, rs.OwnerRef = apiv1.OwnerNameserver, n
		return
	}
	if c, ok := o.acme[abs]; ok && rs.Type == apiv1.RecordTXT {
		rs.Owner, rs.OwnerRef = apiv1.OwnerACME, c
	}
}

// ---- reading ----

// zoneSet is a set as shown and as the provider holds it.
type zoneSet struct {
	set apiv1.DNSRecordSet
	raw provSet
}

// records resolves provider id, its record adapter and zone (a zone of the
// provider exactly: a provider domain is the provider zone).
func (s *Service) records(ctx context.Context, id, zone string) (apiv1.DNSProvider, recordAPI, zoneRef, error) {
	zone = apiv1.NormalizeDomain(zone)
	p, err := s.Get(ctx, id)
	if err != nil {
		return p, nil, zoneRef{}, err
	}
	if !slices.Contains(p.Zones, zone) {
		return p, nil, zoneRef{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a zone of DNS provider %s (zones: %s)", zone, p.Name,
			strings.Join(p.Zones, ", ")).WithField("provider_id")
	}
	_, api, z, err := s.target(ctx, id, zone)
	if err != nil {
		return p, nil, zoneRef{}, provErr(err)
	}
	ra, ok := api.(recordAPI)
	if !ok {
		return p, nil, zoneRef{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "this DNS provider kind cannot edit records")
	}
	return p, ra, z, nil
}

func providerTitle(k apiv1.DNSProviderKind) string {
	switch k {
	case apiv1.DNSCloudflare:
		return "Cloudflare"
	case apiv1.DNSRoute53:
		return "Route 53"
	case apiv1.DNSAzure:
		return "Azure DNS"
	case apiv1.DNSGoogle:
		return "Google Cloud DNS"
	case apiv1.DNSRFC2136:
		return "the primary nameserver"
	}
	return string(k)
}

// shown converts ps for display (false: not in zone).
func shown(ps provSet, zone string, kind apiv1.DNSProviderKind, own ownerMap) (apiv1.DNSRecordSet, bool) {
	rel, ok := apiv1.RelativeName(ps.Name, zone)
	if !ok {
		return apiv1.DNSRecordSet{}, false
	}
	rs := apiv1.DNSRecordSet{Name: rel, Type: apiv1.RecordType(ps.Type), TTL: ps.TTL, Values: ps.Values, Proxied: ps.Proxied,
		Version: setVersion(ps.fp), ReadOnly: ps.ReadOnly != "", ReadOnlyReason: ps.ReadOnly}
	if rs.Values == nil {
		rs.Values = []string{}
	}
	if rel == apiv1.ApexName && (ps.Type == "NS" || ps.Type == "SOA") && ps.ReadOnly == "" {
		rs.ReadOnly, rs.ReadOnlyReason = true, "the apex "+ps.Type+" records are kept by "+providerTitle(kind)
	}
	own.apply(&rs, ps.Name)
	return rs, true
}

func sortSets(sets []zoneSet) {
	slices.SortFunc(sets, func(a, b zoneSet) int {
		if c := strings.Compare(a.set.Name, b.set.Name); c != 0 {
			return c
		}
		return strings.Compare(string(a.set.Type), string(b.set.Type))
	})
}

// readZone lists zone z within opts (the time limit covers the listing).
func (s *Service) readZone(ctx context.Context, p apiv1.DNSProvider, api recordAPI, z zoneRef, opts ListOptions) ([]zoneSet, error) {
	l := &lister{size: opts.PageSize, max: opts.MaxRecords}
	lctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	raw, err := api.listSets(lctx, z, l)
	timedOut := errors.Is(lctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if err != nil {
		if timedOut {
			return nil, apiv1.Errorf(apiv1.CodeUnavailable, "reading zone %s from %s took longer than %s; try again", z.Name, providerTitle(p.Kind), opts.Timeout)
		}
		return nil, provErr(err)
	}
	own, err := s.ownersOf(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	out := make([]zoneSet, 0, len(raw))
	for _, ps := range raw {
		if rs, ok := shown(ps, z.Name, p.Kind, own); ok {
			out = append(out, zoneSet{set: rs, raw: ps})
		}
	}
	if len(out) > opts.MaxSets {
		return nil, apiv1.Errorf(apiv1.CodeResourceExhausted, "zone %s has %d record sets; Eridian edits zones of at most %d", z.Name, len(out), opts.MaxSets)
	}
	sortSets(out)
	return out, nil
}

// ListRecords reads every record set of zone (a zone of DNS provider id),
// within opts' limits. RFC 2136: a primary that refuses the zone transfer
// gives failed_precondition (sets can still be read and changed by name).
func (s *Service) ListRecords(ctx context.Context, id, zone string, opts ListOptions) (ZoneRecords, error) {
	opts = opts.withDefaults()
	p, api, z, err := s.records(ctx, id, zone)
	if err != nil {
		return ZoneRecords{}, err
	}
	sets, err := s.readZone(ctx, p, api, z, opts)
	if err != nil {
		return ZoneRecords{}, err
	}
	out := ZoneRecords{ProviderID: p.ID, Kind: p.Kind, Zone: z.Name, ZoneID: z.ID, ReadAt: s.env.now(), Sets: make([]apiv1.DNSRecordSet, len(sets))}
	for i, zs := range sets {
		out.Sets[i] = zs.set
	}
	return out, nil
}

// ReadRecordSet reads name's typ set in zone of provider id (nil: the set
// does not exist). name is relative or absolute (NormalizeRecordName).
func (s *Service) ReadRecordSet(ctx context.Context, id, zone, name string, typ apiv1.RecordType) (*apiv1.DNSRecordSet, error) {
	p, api, z, err := s.records(ctx, id, zone)
	if err != nil {
		return nil, err
	}
	zs, err := s.readOne(ctx, p, api, z, name, string(typ))
	if err != nil || zs == nil {
		return nil, err
	}
	return &zs.set, nil
}

func (s *Service) readOne(ctx context.Context, p apiv1.DNSProvider, api recordAPI, z zoneRef, name, typ string) (*zoneSet, error) {
	rel, err := apiv1.NormalizeRecordName(name, z.Name)
	if err != nil {
		return nil, err.(*apiv1.Error).WithField("name")
	}
	ps, err := api.readSet(ctx, z, apiv1.AbsoluteName(rel, z.Name), strings.ToUpper(typ))
	if err != nil {
		return nil, provErr(err)
	}
	if ps == nil {
		return nil, nil
	}
	own, err := s.ownersOf(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	rs, ok := shown(*ps, z.Name, p.Kind, own)
	if !ok {
		return nil, nil
	}
	return &zoneSet{set: rs, raw: *ps}, nil
}

// ---- changes ----

type planItem struct {
	index  int // change index
	change apiv1.DNSChange
	cur    *provSet // as read; nil: absent
	want   *provSet // nil: delete
	item   apiv1.DNSChangeItem
}

type plan struct {
	p       apiv1.DNSProvider
	api     recordAPI
	z       zoneRef
	items   []planItem
	preview apiv1.DNSChangePreview
}

func proxiable(t apiv1.RecordType) bool {
	return t == apiv1.RecordA || t == apiv1.RecordAAAA || t == apiv1.RecordCNAME
}

// subField prefixes err's field with f.
func subField(f string, err error) apiv1.DNSProblem {
	var ae *apiv1.Error
	if !errors.As(err, &ae) {
		return apiv1.DNSProblem{Field: f, Code: apiv1.CodeInvalidArgument, Message: err.Error()}
	}
	if ae.Field != "" {
		f += "." + ae.Field
	}
	return apiv1.DNSProblem{Field: f, Code: ae.Code, Message: ae.Message, Details: ae.Details}
}

func sameSet(a, b apiv1.DNSRecordSet) bool {
	pa, pb := a.Proxied != nil && *a.Proxied, b.Proxied != nil && *b.Proxied
	return a.TTL == b.TTL && slices.Equal(a.Values, b.Values) && pa == pb
}

// mailWarning says whether a change of set (name, type, values) touches
// mail (contract 4.1: MX, SPF, DMARC, DKIM).
func mailWarning(zone, name string, t apiv1.RecordType, before, after *apiv1.DNSRecordSet) *apiv1.DNSWarning {
	w := &apiv1.DNSWarning{Code: apiv1.WarnMailRecords, Name: name, Type: t}
	spf := func(rs *apiv1.DNSRecordSet) bool {
		return rs != nil && slices.ContainsFunc(rs.Values, func(v string) bool { return strings.HasPrefix(strings.ToLower(v), "v=spf1") })
	}
	switch {
	case t == apiv1.RecordMX:
		w.Message = "the change affects where mail for " + apiv1.AbsoluteName(name, zone) + " is delivered"
	case t == apiv1.RecordTXT && (name == "_dmarc" || strings.HasPrefix(name, "_dmarc.")):
		w.Message = "the change affects the DMARC policy of " + zone
	case t == apiv1.RecordTXT && strings.Contains("."+name+".", "._domainkey."):
		w.Message = "the change affects a DKIM key; mail signed with it may be rejected"
	case t == apiv1.RecordTXT && (spf(before) || spf(after)):
		w.Message = "the change affects the SPF policy of " + apiv1.AbsoluteName(name, zone)
	default:
		return nil
	}
	return w
}

// current reads the sets the change set is checked against: the whole zone,
// or (RFC 2136 without zone transfers) every editable type at each changed
// name. partial is true in the second case.
func (s *Service) current(ctx context.Context, p apiv1.DNSProvider, api recordAPI, z zoneRef, names []string) ([]zoneSet, bool, error) {
	opts := ListOptions{}.withDefaults()
	lctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	sets, err := s.readZone(lctx, p, api, z, opts)
	if err == nil {
		return sets, false, nil
	}
	if ae, ok := err.(*apiv1.Error); p.Kind != apiv1.DNSRFC2136 || !ok || ae.Details["reason"] != apiv1.WarnTransferRefused {
		return nil, false, err
	}
	var out []zoneSet
	for _, n := range names {
		for _, t := range apiv1.RecordTypes() {
			if !editableType(string(t)) {
				continue
			}
			zs, err := s.readOne(ctx, p, api, z, n, string(t))
			if err != nil {
				return nil, true, err
			}
			if zs != nil {
				out = append(out, *zs)
			}
		}
	}
	sortSets(out)
	return out, true, nil
}

// makePlan checks cs against zone of provider id (contract 4.1 steps 1-5).
func (s *Service) makePlan(ctx context.Context, id, zone string, cs apiv1.DNSChangeSet) (*plan, error) {
	if err := cs.Validate(); err != nil {
		return nil, err
	}
	p, api, z, err := s.records(ctx, id, zone)
	if err != nil {
		return nil, err
	}
	pl := &plan{p: p, api: api, z: z, preview: apiv1.DNSChangePreview{Schema: apiv1.SchemaDNSChangePreview, Domain: z.Name, Items: []apiv1.DNSChangeItem{}}}
	problem := func(pr apiv1.DNSProblem) { pl.preview.Problems = append(pl.preview.Problems, pr) }

	norm := make([]*apiv1.DNSChange, len(cs.Changes))
	var names []string
	for i, ch := range cs.Changes {
		n, err := apiv1.NormalizeChange(ch, z.Name, false)
		if err != nil {
			problem(subField(fmt.Sprintf("changes[%d]", i), err))
			continue
		}
		norm[i] = &n
		if !slices.Contains(names, n.Name) {
			names = append(names, n.Name)
		}
	}
	cur, partial, err := s.current(ctx, p, api, z, names)
	if err != nil {
		return nil, err
	}
	// Owners of keys absent at the provider: a managed address record or a
	// running challenge may not be created by the editor either.
	own, err := s.ownersOf(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if partial {
		pl.preview.Warnings = append(pl.preview.Warnings, apiv1.DNSWarning{Code: apiv1.WarnTransferRefused,
			Message: "the primary refuses zone transfers for this key, so only the changed names were read and checked; allow transfers (AXFR) for the key to see the whole zone"})
	}
	byKey := map[string]int{}
	for i, zs := range cur {
		byKey[zs.set.Key()] = i
	}
	seen := map[string]int{}
	for i, n := range norm {
		if n == nil {
			continue
		}
		f := fmt.Sprintf("changes[%d]", i)
		key := apiv1.RecordKey(n.Name, n.Type)
		if j, dup := seen[key]; dup {
			problem(apiv1.DNSProblem{Field: f, Code: apiv1.CodeInvalidArgument, Message: fmt.Sprintf("changes[%d] already changes %s", j, key)})
			continue
		}
		seen[key] = i
		it := planItem{index: i, change: *n, item: apiv1.DNSChangeItem{Name: n.Name, Type: n.Type}}
		ci, has := byKey[key]
		var before *apiv1.DNSRecordSet
		if has {
			b := cur[ci].set
			before, it.cur = &b, &cur[ci].raw
			it.item.Before = before
		}
		abs := apiv1.AbsoluteName(n.Name, z.Name)
		owner := apiv1.DNSRecordSet{Name: n.Name, Type: n.Type}
		if has {
			owner = *before
		} else {
			own.apply(&owner, abs)
		}
		switch {
		case !owner.Owner.Editable() && (has || n.Op != apiv1.DNSDelete):
			verb := "changed"
			if !has {
				verb = "created"
			}
			problem(apiv1.OwnedProblem(f, owner.Owner, owner.OwnerRef,
				fmt.Sprintf("%s is kept by Eridian (owner %s %s); it cannot be %s here", key, owner.Owner, owner.OwnerRef, verb)))
		case has && before.ReadOnly:
			problem(apiv1.DNSProblem{Field: f + ".name", Code: apiv1.CodeFailedPrecondition, Message: before.ReadOnlyReason})
		}
		if n.Proxied != nil && p.Kind != apiv1.DNSCloudflare {
			problem(apiv1.DNSProblem{Field: f + ".proxied", Code: apiv1.CodeFailedPrecondition, Message: providerTitle(p.Kind) + " has no proxied records"})
		}
		switch {
		case n.Version != "" && (!has || before.Version != n.Version):
			problem(apiv1.DNSProblem{Field: f + ".version", Code: apiv1.CodeRevisionMismatch,
				Message: key + " changed at the provider since it was read; read the records again"})
		case n.Version == "" && has:
			it.item.Warnings = append(it.item.Warnings, apiv1.DNSWarning{Code: apiv1.WarnNoVersion, Name: n.Name, Type: n.Type,
				Message: "no version given: the change replaces the set as it is at the provider now"})
		}
		var after *apiv1.DNSRecordSet
		if n.Op == apiv1.DNSDelete {
			it.item.Action = apiv1.DNSRemove
			if !has {
				it.item.Action = apiv1.DNSUnchanged
			}
		} else {
			proxied := n.Proxied
			if proxied == nil && has {
				proxied = before.Proxied
			}
			if p.Kind == apiv1.DNSCloudflare && proxiable(n.Type) && proxied == nil {
				f := false
				proxied = &f
			}
			if !proxiable(n.Type) {
				proxied = nil
			}
			ttl, why := api.ttlFor(n.TTL, proxied != nil && *proxied)
			if why != "" {
				it.item.Warnings = append(it.item.Warnings, apiv1.DNSWarning{Code: apiv1.WarnLowTTLAtProvider, Name: n.Name, Type: n.Type, Message: why})
			}
			after = &apiv1.DNSRecordSet{Name: n.Name, Type: n.Type, TTL: ttl, Values: n.Values, Proxied: proxied}
			it.want = &provSet{Name: abs, Type: string(n.Type), TTL: ttl, Values: n.Values, Proxied: proxied}
			it.item.After = after
			switch {
			case !has:
				it.item.Action = apiv1.DNSCreate
				if apiv1.IsWildcard(n.Name) {
					it.item.Warnings = append(it.item.Warnings, apiv1.DNSWarning{Code: apiv1.WarnWildcard, Name: n.Name, Type: n.Type,
						Message: "a wildcard answers every name below " + strings.TrimPrefix(abs, "*.") + " that has no records of its own"})
				}
			case sameSet(*before, *after):
				it.item.Action = apiv1.DNSUnchanged
			default:
				it.item.Action = apiv1.DNSUpdate
			}
		}
		if it.item.Action != apiv1.DNSUnchanged {
			if w := mailWarning(z.Name, n.Name, n.Type, before, after); w != nil {
				it.item.Warnings = append(it.item.Warnings, *w)
			}
			for _, zs := range cur {
				if zs.set.Name == n.Name && zs.set.Key() != key && !zs.set.Owner.Editable() {
					it.item.Warnings = append(it.item.Warnings, apiv1.DNSWarning{Code: apiv1.WarnOwnedRecord, Name: n.Name, Type: n.Type,
						Message: fmt.Sprintf("%s at this name is kept by Eridian (owner %s %s)", zs.set.Key(), zs.set.Owner, zs.set.OwnerRef)})
					break
				}
			}
		}
		pl.items = append(pl.items, it)
		pl.preview.Items = append(pl.preview.Items, it.item)
	}
	pl.checkSets(cur)
	return pl, nil
}

// checkSets runs apiv1.CheckRecordSets over the zone as it would be after
// the plan. A problem the zone had already before is not the change's.
func (pl *plan) checkSets(cur []zoneSet) {
	var before []apiv1.DNSRecordSet
	for _, zs := range cur {
		before = append(before, zs.set)
	}
	after := slices.Clone(before)
	from := make([]int, len(after)) // set index -> change index (-1: unchanged)
	for i := range from {
		from[i] = -1
	}
	idx := map[string]int{}
	for i, rs := range after {
		idx[rs.Key()] = i
	}
	var drop []int
	for _, it := range pl.items {
		key := apiv1.RecordKey(it.change.Name, it.change.Type)
		i, has := idx[key]
		switch {
		case it.item.After == nil && has:
			drop = append(drop, i)
		case it.item.After != nil && has:
			after[i], from[i] = *it.item.After, it.index
		case it.item.After != nil:
			after, from = append(after, *it.item.After), append(from, it.index)
		}
	}
	slices.Sort(drop)
	for k := len(drop) - 1; k >= 0; k-- {
		after, from = slices.Delete(after, drop[k], drop[k]+1), slices.Delete(from, drop[k], drop[k]+1)
	}
	err := apiv1.CheckRecordSets(after, false)
	if err == nil {
		return
	}
	ae, _ := err.(*apiv1.Error)
	if ae == nil {
		pl.preview.Problems = append(pl.preview.Problems, apiv1.DNSProblem{Code: apiv1.CodeInvalidArgument, Message: err.Error()})
		return
	}
	field := ""
	if rest, ok := strings.CutPrefix(ae.Field, "record_sets["); ok {
		if n, tail, ok := strings.Cut(rest, "]"); ok {
			if i, e := strconv.Atoi(n); e == nil && i < len(from) && from[i] >= 0 {
				field = fmt.Sprintf("changes[%d]%s", from[i], tail)
			}
		}
	}
	if field == "" && apiv1.CheckRecordSets(before, false) != nil {
		return // the zone breaks the rule at the provider already
	}
	pl.preview.Problems = append(pl.preview.Problems, apiv1.DNSProblem{Field: field, Code: ae.Code, Message: ae.Message})
}

// PreviewChanges checks change set cs against zone of DNS provider id and
// answers what applying it would do (items, problems, warnings). It never
// writes. DomainID and Revision are left for the caller (the domain
// resource).
func (s *Service) PreviewChanges(ctx context.Context, id, zone string, cs apiv1.DNSChangeSet) (apiv1.DNSChangePreview, error) {
	pl, err := s.makePlan(ctx, id, zone, cs)
	if err != nil {
		return apiv1.DNSChangePreview{}, err
	}
	return pl.preview, nil
}

// ApplyChanges applies cs to zone of DNS provider id: refused like the
// preview when it reports a problem; then the changes run in order, each
// after re-reading its set (revision_mismatch when it changed since the
// change set was checked). The first failure stops: its item carries the
// error, later items an error "not tried" (details reason=aborted).
// Items that were written carry the new version. A partial failure is not
// an error of the call. Audit events are the caller's (it knows the
// domain).
func (s *Service) ApplyChanges(ctx context.Context, id, zone string, cs apiv1.DNSChangeSet) (apiv1.DNSChangeResult, error) {
	pl, err := s.makePlan(ctx, id, zone, cs)
	if err != nil {
		return apiv1.DNSChangeResult{}, err
	}
	if len(pl.preview.Problems) > 0 {
		pr := pl.preview.Problems[0]
		e := apiv1.NewError(pr.Code, pr.Message)
		if pr.Field != "" {
			e = e.WithField(pr.Field)
		}
		for k, v := range pr.Details {
			e = e.WithDetail(k, v)
		}
		return apiv1.DNSChangeResult{}, e
	}
	res := apiv1.DNSChangeResult{Schema: apiv1.SchemaDNSChangeResult, Items: make([]apiv1.DNSChangeItem, 0, len(pl.items))}
	failed := false
	for _, it := range pl.items {
		item := it.item
		switch {
		case failed:
			item.Error = apiv1.NewError(apiv1.CodeFailedPrecondition, "not tried: an earlier change failed").WithDetail("reason", "aborted")
		case item.Action == apiv1.DNSUnchanged:
		default:
			if err := pl.write(ctx, it, &item); err != nil {
				item.Error, failed = err, true
				s.log.Warn("DNS record change failed", "provider", pl.p.ID, "zone", pl.z.Name, "name", it.change.Name, "type", it.change.Type,
					"code", err.Code)
			} else {
				s.log.Info("DNS record set changed", "provider", pl.p.ID, "zone", pl.z.Name, "name", it.change.Name, "type", it.change.Type,
					"action", item.Action)
			}
		}
		res.Items = append(res.Items, item)
	}
	return res, nil
}

// write runs one change: re-read, compare, write, read back the version.
func (pl *plan) write(ctx context.Context, it planItem, item *apiv1.DNSChangeItem) *apiv1.Error {
	abs := apiv1.AbsoluteName(it.change.Name, pl.z.Name)
	typ := string(it.change.Type)
	now, err := pl.api.readSet(ctx, pl.z, abs, typ)
	if err != nil {
		return provErr(err)
	}
	switch {
	case (now == nil) != (it.cur == nil):
		return errChanged
	case now != nil && now.fp != it.cur.fp:
		return errChanged
	}
	if err := pl.api.writeSet(ctx, pl.z, now, it.want); err != nil {
		return provErr(err)
	}
	if it.want != nil && item.After != nil {
		after := *item.After
		if back, err := pl.api.readSet(ctx, pl.z, abs, typ); err == nil && back != nil {
			after.Version = setVersion(back.fp)
		}
		item.After = &after
	}
	return nil
}

// ---- import into a hosted domain ----

// ImportFromProvider reads the zone of DNS provider id named domain and
// converts it for a hosted domain of that name (contract 5.1, source
// provider): proxied records import their real address
// (proxied_exposes_address), a flattened apex CNAME or a Route 53 apex
// alias becomes ALIAS (apex_cname_as_alias), the provider's apex NS and SOA
// are replaced (apex_ns_replaced, soa_ignored), other types and records
// without an equivalent (aliases below the apex, routing policies, Azure
// alias records) are skipped (unsupported_type), challenge records in
// flight are skipped (owned_record).
func (s *Service) ImportFromProvider(ctx context.Context, id, domain string) (ProviderImport, error) {
	zr, raw, err := s.importRead(ctx, id, domain)
	if err != nil {
		return ProviderImport{}, err
	}
	out := ProviderImport{Zone: zr.Zone, ReadAt: zr.ReadAt, Sets: []apiv1.DNSRecordSet{}}
	skip := func(rs apiv1.DNSRecordSet, code, msg string) {
		out.Skipped = append(out.Skipped, apiv1.DNSWarning{Code: code, Name: rs.Name, Type: rs.Type, Message: msg})
	}
	warn := func(rs apiv1.DNSRecordSet, code, msg string) {
		out.Warnings = append(out.Warnings, apiv1.DNSWarning{Code: code, Name: rs.Name, Type: rs.Type, Message: msg})
	}
	title := providerTitle(zr.Kind)
	aliasDone := false
	for i, rs := range zr.Sets {
		ps := raw[i]
		apex := rs.Name == apiv1.ApexName
		switch {
		case rs.Type == "SOA":
			skip(rs, apiv1.WarnSOAIgnored, "the SOA follows the hosted domain's settings")
			continue
		case apex && rs.Type == apiv1.RecordNS:
			skip(rs, apiv1.WarnApexNSReplaced, "the apex NS records become the domain's Eridian nameservers")
			continue
		case rs.Owner == apiv1.OwnerACME:
			skip(rs, apiv1.WarnOwnedRecord, "an ACME DNS-01 challenge record in flight; it is not imported")
			continue
		}
		set := apiv1.DNSRecordSet{Name: rs.Name, Type: rs.Type, TTL: rs.TTL, Values: rs.Values}
		switch {
		case ps.Alias != "" && apex && (rs.Type == apiv1.RecordA || rs.Type == apiv1.RecordAAAA) && !ps.Routing:
			if aliasDone {
				continue
			}
			set.Type, set.Values = apiv1.RecordALIAS, []string{ps.Alias}
			aliasDone = true
			warn(set, apiv1.WarnApexCNAMEAsAlias, fmt.Sprintf("the %s alias to %s became an ALIAS: the nameservers answer the target's addresses", title, ps.Alias))
		case ps.Alias != "":
			skip(rs, apiv1.WarnUnsupportedType, fmt.Sprintf("the %s alias to %s has no equivalent on Eridian nameservers; add a CNAME or address records", title, ps.Alias))
			continue
		case ps.Routing:
			skip(rs, apiv1.WarnUnsupportedType, rs.ReadOnlyReason+"; Eridian nameservers answer one record set per name and type")
			continue
		case apex && rs.Type == apiv1.RecordCNAME && editableType(ps.Type) && (ps.ReadOnly == "" || ps.importable || zr.Kind == apiv1.DNSCloudflare):
			if aliasDone {
				continue
			}
			set.Type = apiv1.RecordALIAS
			aliasDone = true
			warn(set, apiv1.WarnApexCNAMEAsAlias, "the flattened apex CNAME became an ALIAS: the nameservers answer the target's addresses")
		case rs.ReadOnly && !ps.importable:
			skip(rs, apiv1.WarnUnsupportedType, rs.ReadOnlyReason)
			continue
		}
		if (ps.Proxied != nil && *ps.Proxied) || ps.proxiedAny {
			warn(set, apiv1.WarnProxiedExposesAddress, "the record is proxied at Cloudflare: importing it publishes its real origin address "+
				strings.Join(set.Values, ", ")+" instead of Cloudflare's")
		}
		if note := ownedImportNote(rs, title); note != "" {
			warn(set, apiv1.WarnOwnedRecord, note)
		}
		switch {
		case set.TTL != 0 && set.TTL < apiv1.MinRecordTTL:
			warn(set, apiv1.WarnTTLRaised, fmt.Sprintf("TTL %d raised to %d seconds", set.TTL, apiv1.MinRecordTTL))
			set.TTL = apiv1.MinRecordTTL
		case set.TTL > apiv1.MaxRecordTTL:
			warn(set, apiv1.WarnTTLRaised, fmt.Sprintf("TTL %d lowered to %d seconds", set.TTL, apiv1.MaxRecordTTL))
			set.TTL = apiv1.MaxRecordTTL
		}
		if err := apiv1.NormalizeRecordSet(&set, zr.Zone, true); err != nil {
			skip(rs, apiv1.WarnUnsupportedType, "not importable: "+err.(*apiv1.Error).Message)
			continue
		}
		out.Sets = append(out.Sets, set)
	}
	return out, nil
}

func (s *Service) importRead(ctx context.Context, id, domain string) (ZoneRecords, []provSet, error) {
	opts := ListOptions{}.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	p, api, z, err := s.records(ctx, id, domain)
	if err != nil {
		return ZoneRecords{}, nil, err
	}
	sets, err := s.readZone(ctx, p, api, z, opts)
	if err != nil {
		return ZoneRecords{}, nil, err
	}
	zr := ZoneRecords{ProviderID: p.ID, Kind: p.Kind, Zone: z.Name, ZoneID: z.ID, ReadAt: s.env.now()}
	raw := make([]provSet, len(sets))
	for i, zs := range sets {
		zr.Sets = append(zr.Sets, zs.set)
		raw[i] = zs.raw
	}
	return zr, raw, nil
}

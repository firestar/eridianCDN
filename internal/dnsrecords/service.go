// Package dnsrecords keeps the address records of zone routes with
// managed DNS (v41, api/v1/zone_dns.go) correct through their DNS
// provider (internal/acmedns): the zone hostname points at the zone's
// lookup nodes and each edge host (<label>.<edge domain>) of the zone's
// site and fallback site at its edge. Site services with delivery.dns
// (contract v51, site.go) get each domain pointed at the edges serving
// the site. Ownership is tracked in the controller's store (table
// dns_managed_records): only records Eridian created or adopted are
// changed or removed; a record that already holds other values is a
// conflict unless the zone adopts or the operator adopts that record. A
// pass runs on every committed change (control rebuilds, Kick), at least
// every ZoneDNSInterval, and on demand; provider failures back off per
// record. Controller only; every call is outbound.
package dnsrecords

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/publish"
	"eridian/internal/store"
)

// DNS is the provider side (acmedns.Service).
type DNS interface {
	Get(ctx context.Context, id string) (apiv1.DNSProvider, error)
	AddressRecords(ctx context.Context, id, name, typ string) ([]string, error)
	// SetZoneAddressRecords replaces (empty values: deletes) the set for
	// zone route zoneID: providers of kind eridian write it into the
	// hosted domain as a set owned by the zone (card D4); other kinds
	// ignore zoneID.
	SetZoneAddressRecords(ctx context.Context, id, zoneID, name, typ string, values []string, ttl int) error
}

// Alerts is the ops inbox (ops.Service).
type Alerts interface {
	RaiseAlert(ctx context.Context, a apiv1.Alert) error
	ResolveAlert(ctx context.Context, key, reason string) error
}

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// DNS reads and writes the records (acmedns.Service).
	DNS DNS
	// Alerts receives conflict and error alerts per zone (nil: none).
	Alerts Alerts
	// Reach reads the node reachability records (reach.Read); the public
	// addresses there are published. nil: no node has an address.
	Reach func(r *store.ReadTx) (map[string]apiv1.NodeReach, error)
	// Live reports whether a node is online by the controller's offline
	// rule and not failing (control.Service.Live); site DNS (site.go)
	// lists only such edges. nil: every node is.
	Live func(nodeID string) bool
	// EdgeReports are the edges' feature reports (control.Service.EdgeReport):
	// an edge known to lack site delivery is not listed in site DNS. nil:
	// every edge counts as having it.
	EdgeReports publish.EdgeReports
	Now         func() time.Time
	// Interval bounds the time between full passes (default
	// apiv1.ZoneDNSInterval).
	Interval time.Duration
	// Backoff is the first retry delay of a record after a provider
	// error (default 30s); it doubles up to Interval.
	Backoff time.Duration
}

// Service reconciles managed zone DNS records.
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger
	kick chan struct{}

	passMu sync.Mutex // one pass at a time

	mu       sync.Mutex
	retry    map[recKey]backoff
	lastSync map[string]time.Time // by zone
	lastErr  map[string]string    // by zone
	lastFull time.Time
	lastFP   string
}

type backoff struct {
	fails int
	next  time.Time
}

// New returns a Service.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Interval <= 0 {
		opts.Interval = apiv1.ZoneDNSInterval
	}
	if opts.Backoff <= 0 {
		opts.Backoff = 30 * time.Second
	}
	return &Service{src: src, opts: opts, log: opts.Logger, kick: make(chan struct{}, 1), retry: map[recKey]backoff{},
		lastSync: map[string]time.Time{}, lastErr: map[string]string{}}
}

// Name is the lifecycle service name.
func (s *Service) Name() string { return "controller.zone_dns" }

// Kick asks Run for a pass soon (control.Options.Rebuilt); it never
// blocks. The pass is skipped when the wanted records did not change and
// no retry is due.
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func (s *Service) store() (*store.Store, error) {
	select {
	case <-s.src.Ready():
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

// Run passes over every zone at start, on Kick and at least every
// Interval (sooner when a retry is due) until ctx ends.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	onChange := false
	for {
		if err := s.pass(ctx, "", false, onChange); err != nil && ctx.Err() == nil {
			s.log.Warn("zone DNS pass failed; retrying", "err", err)
		}
		t := time.NewTimer(s.untilNext())
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-s.kick:
			t.Stop()
			onChange = true
		case <-t.C:
			onChange = false
		}
	}
}

// untilNext is the wait before the next timed pass.
func (s *Service) untilNext() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.lastFull.Add(s.opts.Interval)
	for _, b := range s.retry {
		if b.next.Before(next) {
			next = b.next
		}
	}
	return max(next.Sub(s.now()), time.Second)
}

// fingerprint identifies what the zones want and which records Eridian
// owns or was asked to adopt (rows left by a deleted zone or a
// zone-scoped pass make the next change pass run).
func fingerprint(ws []want, rows map[recKey]row) string {
	var b strings.Builder
	for _, w := range ws {
		fmt.Fprintf(&b, "%s|%s|%s|%s|%d|%t|%t|%s\n", w.zone, w.name, w.typ, w.provider, w.ttl, w.adopt, w.kept, strings.Join(w.values, ","))
	}
	var owned []string
	for k, r := range rows {
		owned = append(owned, fmt.Sprintf("row|%s|%s|%s|%t|%t", k.zone, k.name, k.typ, r.managed, r.adopt))
	}
	slices.Sort(owned)
	b.WriteString(strings.Join(owned, "\n"))
	return b.String()
}

// providers caches provider lookups during one pass.
type providers struct {
	dns DNS
	m   map[string]provider
}

type provider struct {
	p   apiv1.DNSProvider
	err error
}

func (ps *providers) get(ctx context.Context, id string) (apiv1.DNSProvider, error) {
	if v, ok := ps.m[id]; ok {
		return v.p, v.err
	}
	p, err := ps.dns.Get(ctx, id)
	ps.m[id] = provider{p, err}
	return p, err
}

// pass reconciles the records of zone only ("" every zone). manual
// passes (sync and adopt API) ignore backoff; onChange passes are skipped
// when nothing the zones want changed and no retry is due.
func (s *Service) pass(ctx context.Context, only string, manual, onChange bool) error {
	s.passMu.Lock()
	defer s.passMu.Unlock()
	st, err := s.store()
	if err != nil {
		return err
	}
	var cur state
	if err := st.View(ctx, func(r *store.ReadTx) error {
		cur, err = s.read(r)
		return err
	}); err != nil {
		return err
	}
	wants := desired(cur)
	now := s.now()
	fp := fingerprint(wants, cur.rows)
	if onChange && only == "" {
		s.mu.Lock()
		due := false
		for _, b := range s.retry {
			due = due || !now.Before(b.next)
		}
		same := fp == s.lastFP
		s.mu.Unlock()
		if same && !due {
			return nil
		}
	}
	ps := &providers{dns: s.opts.DNS, m: map[string]provider{}}
	byKey := map[recKey]want{}
	shared := map[[3]string]bool{} // provider, name, type wanted by some zone
	for _, w := range wants {
		byKey[w.key()] = w
		shared[[3]string{w.provider, w.name, w.typ}] = true
	}
	touched := map[string]bool{}
	if only != "" && !cur.unreadable[only] {
		touched[only] = true
	}
	var (
		writes  []row
		deletes []recKey
	)
	kept := map[recKey]bool{} // retired rows taken back or written this pass
	for _, w := range wants {
		if only != "" && w.zone != only {
			continue
		}
		touched[w.zone] = true
		prev, ok := cur.rows[w.key()]
		if ok && prev.provider != "" && prev.provider != w.provider {
			// The zone moved to another DNS provider (card D4): the record
			// at the previous one stays, untouched, until the operator
			// confirms its removal (resolvers use it until the delegation
			// changes); the new provider's record is reconciled from scratch.
			if prev.managed {
				ret := prev
				ret.key = retiredKey(prev.key, prev.provider)
				ret.role, ret.wanted = apiv1.ZoneDNSRoleStale, nil
				writes = append(writes, ret)
				kept[ret.key] = true
				s.log.Info("zone moved to another DNS provider; previous record kept until removal is confirmed", "zone", w.zone,
					"name", w.name, "type", w.typ, "previous_provider", prev.provider, "provider", w.provider)
			}
			ok = false
		}
		if !ok {
			prev = row{key: w.key(), created: now, state: apiv1.ZoneDNSPending}
			// Moving back to a provider whose record was kept: take it back.
			if rk := retiredKey(w.key(), w.provider); !kept[rk] {
				if rr, back := cur.rows[rk]; back {
					prev = rr
					prev.key = w.key()
					deletes = append(deletes, rk)
					kept[rk] = true
				}
			}
		}
		writes = append(writes, s.reconcile(ctx, ps, w, prev, now, manual))
	}
	keys := make([]recKey, 0, len(cur.rows))
	for k := range cur.rows {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b recKey) int {
		return strings.Compare(a.zone+" "+a.name+" "+a.typ, b.zone+" "+b.name+" "+b.typ)
	})
	var leftAlone []string // unreadable services with rows
	for _, k := range keys {
		r := cur.rows[k]
		zone, retired := baseZone(k.zone)
		if _, ok := byKey[k]; ok || kept[k] || (only != "" && zone != only) {
			continue
		}
		if cur.unreadable[zone] {
			// The service still exists but cannot be read: its records may
			// belong to a live site, so they are neither removed nor written.
			if !slices.Contains(leftAlone, zone) {
				leftAlone = append(leftAlone, zone)
			}
			continue
		}
		if retired {
			// Kept at the previous provider until the operator confirms;
			// removed like any stale record once the zone itself is gone
			// or manages no DNS any more.
			if cur.managesDNS(zone) {
				continue
			}
		}
		touched[zone] = true
		// Not ours, or another zone now manages the same set: forget it.
		if !r.managed || shared[[3]string{r.provider, k.name, k.typ}] {
			deletes = append(deletes, k)
			continue
		}
		// A site domain that only changes address family (A <-> AAAA) never
		// ends without records: the old set goes once the other one exists.
		other := recKey{k.zone, k.name, "A"}
		if k.typ == "A" {
			other.typ = "AAAA"
		}
		if _, ok := byKey[other]; ok && isService(k.zone) &&
			!slices.ContainsFunc(writes, func(w row) bool { return w.key == other && len(w.found) > 0 }) {
			continue
		}
		r, gone := s.remove(ctx, ps, r, now, manual)
		if gone {
			deletes = append(deletes, k)
		} else {
			writes = append(writes, r)
		}
	}
	if len(leftAlone) > 0 {
		s.log.Warn("stored services cannot be read; their managed DNS records are left as they are", "services", leftAlone)
	}
	if err := st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		for _, w := range writes {
			if err := upsertRow(tx, w); err != nil {
				return err
			}
		}
		for _, k := range deletes {
			if err := deleteRow(tx, k); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s.mu.Lock()
	for z := range touched {
		s.lastSync[z] = now
		s.lastErr[z] = ""
	}
	for _, w := range writes {
		if z, _ := baseZone(w.key.zone); w.state == apiv1.ZoneDNSError && s.lastErr[z] == "" {
			s.lastErr[z] = w.reason
		}
	}
	if only == "" {
		// What the store holds now, so the next change pass runs only when
		// something changed after this pass.
		post := maps.Clone(cur.rows)
		for _, w := range writes {
			post[w.key] = w
		}
		for _, k := range deletes {
			delete(post, k)
		}
		s.lastFull, s.lastFP = now, fingerprint(wants, post)
	}
	s.mu.Unlock()
	s.alert(ctx, cur, touched, writes)
	return nil
}

// reconcile brings one wanted record to its values.
func (s *Service) reconcile(ctx context.Context, ps *providers, w want, r row, now time.Time, manual bool) row {
	k := w.key()
	r.provider, r.role, r.wanted = w.provider, w.role, w.values
	if w.kept {
		// Site DNS with no edge serving in any family: nothing is written,
		// the provider keeps the last set (site.go).
		r.state, r.reason, r.check = apiv1.ZoneDNSKept, keptReason, now
		s.clearBackoff(k)
		return r
	}
	if len(w.values) == 0 {
		family := "IPv4"
		if w.typ == "AAAA" {
			family = "IPv6"
		}
		r.state, r.reason, r.check = apiv1.ZoneDNSNoAddress, fmt.Sprintf("no node of this name has a public %s address in its reach record", family), now
		s.clearBackoff(k)
		return r
	}
	p, err := ps.get(ctx, w.provider)
	if err != nil {
		r.state, r.reason, r.check = apiv1.ZoneDNSError, fmt.Sprintf("DNS provider %s: %v", w.provider, err), now
		return r
	}
	if apiv1.ZoneFor(p.Zones, w.name) == "" {
		r.state, r.reason, r.check = apiv1.ZoneDNSError, fmt.Sprintf("%s is in none of DNS provider %s's zones (%s)", w.name, p.Name,
			strings.Join(p.Zones, ", ")), now
		return r
	}
	if !manual && s.backingOff(k, now) {
		return r // keeps the last error until the retry is due
	}
	found, err := s.opts.DNS.AddressRecords(ctx, w.provider, w.name, w.typ)
	if err != nil {
		return s.failed(r, err, now)
	}
	r.found, r.check, r.reason = found, now, ""
	switch {
	case slices.Equal(found, w.values):
		// Equal values are adopted silently. In a hosted domain (kind
		// eridian) adopting moves the set to owner zone, so it is locked
		// in the records editor like every other managed set (a no-op when
		// the zone owns it already).
		if p.Kind == apiv1.DNSEridian {
			if err := s.opts.DNS.SetZoneAddressRecords(ctx, w.provider, w.zone, w.name, w.typ, w.values, w.ttl); err != nil {
				return s.failed(r, err, now)
			}
		}
		r.state, r.managed = apiv1.ZoneDNSInSync, true
	case len(found) == 0 || r.managed || w.adopt || r.adopt:
		if err := s.opts.DNS.SetZoneAddressRecords(ctx, w.provider, w.zone, w.name, w.typ, w.values, w.ttl); err != nil {
			return s.failed(r, err, now)
		}
		s.log.Info("managed DNS record written", "zone", k.zone, "name", w.name, "type", w.typ, "values", w.values)
		r.found, r.state, r.managed, r.adopt, r.changed = w.values, apiv1.ZoneDNSInSync, true, false, now
	default:
		r.state = apiv1.ZoneDNSConflict
		r.reason = fmt.Sprintf("%s %s already holds %s, not written by Eridian; turn on adopt for the zone or adopt this record",
			w.name, w.typ, strings.Join(found, ", "))
	}
	s.clearBackoff(k)
	return r
}

// remove deletes a managed record no zone wants any more; gone reports
// that the row can be dropped.
func (s *Service) remove(ctx context.Context, ps *providers, r row, now time.Time, manual bool) (row, bool) {
	r.role, r.wanted = apiv1.ZoneDNSRoleStale, nil
	if _, err := ps.get(ctx, r.provider); err != nil {
		if _, retired := baseZone(r.key.zone); retired && apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return r, true // the previous provider is gone: nothing left to remove
		}
		r.state, r.reason, r.check = apiv1.ZoneDNSError, fmt.Sprintf("DNS provider %s: %v", r.provider, err), now
		return r, false
	}
	if !manual && s.backingOff(r.key, now) {
		return r, false
	}
	found, err := s.opts.DNS.AddressRecords(ctx, r.provider, r.key.name, r.key.typ)
	if err != nil {
		return s.failed(r, err, now), false
	}
	if len(found) > 0 {
		zone, _ := baseZone(r.key.zone)
		if err := s.opts.DNS.SetZoneAddressRecords(ctx, r.provider, zone, r.key.name, r.key.typ, nil, 0); err != nil {
			r.found = found
			return s.failed(r, err, now), false
		}
		s.log.Info("managed DNS record removed", "zone", r.key.zone, "name", r.key.name, "type", r.key.typ)
	}
	s.clearBackoff(r.key)
	return r, true
}

func (s *Service) failed(r row, err error, now time.Time) row {
	msg := err.Error()
	if len(msg) > 400 {
		msg = msg[:400] + "..."
	}
	r.state, r.reason, r.check = apiv1.ZoneDNSError, msg, now
	s.mu.Lock()
	b := s.retry[r.key]
	b.fails++
	d := s.opts.Backoff << min(b.fails-1, 16)
	if d > s.opts.Interval || d <= 0 {
		d = s.opts.Interval
	}
	b.next = now.Add(d)
	s.retry[r.key] = b
	s.mu.Unlock()
	s.log.Warn("managed DNS record failed; backing off", "zone", r.key.zone, "name", r.key.name, "type", r.key.typ, "retry_in", d, "err", err)
	return r
}

func (s *Service) backingOff(k recKey, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.retry[k]
	return ok && now.Before(b.next)
}

func (s *Service) clearBackoff(k recKey) {
	s.mu.Lock()
	delete(s.retry, k)
	s.mu.Unlock()
}

// alert raises or resolves each touched zone's conflict and error alerts,
// and each touched site service's conflict, error and no-edge alerts
// (contract v51: source service_dns, key <kind>:<service ID>).
func (s *Service) alert(ctx context.Context, cur state, touched map[string]bool, writes []row) {
	if s.opts.Alerts == nil {
		return
	}
	type found struct{ conflicts, errors, kept []string }
	by := map[string]*found{}
	for _, w := range writes {
		zone, _ := baseZone(w.key.zone)
		f := by[zone]
		if f == nil {
			f = &found{}
			by[zone] = f
		}
		label := w.key.name + " " + w.key.typ
		switch w.state {
		case apiv1.ZoneDNSConflict:
			f.conflicts = append(f.conflicts, label)
		case apiv1.ZoneDNSError:
			f.errors = append(f.errors, label+": "+w.reason)
		case apiv1.ZoneDNSKept:
			f.kept = append(f.kept, label)
		}
	}
	type kind struct {
		kind  string
		items []string
		what  string
	}
	for zone := range touched {
		f := by[zone]
		if f == nil {
			f = &found{}
		}
		source, subject, title, inSync := apiv1.AlertSourceZoneDNS, apiv1.Subject{Kind: apiv1.ResourceZone, ID: zone}, "Zone "+zone, "zone DNS records in sync"
		kinds := []kind{{apiv1.AlertZoneDNSConflict, f.conflicts, "conflict with records Eridian did not write"},
			{apiv1.AlertZoneDNSError, f.errors, "could not be written"}}
		if z, ok := cur.zones[zone]; ok {
			title = "Zone " + z.Hostname
		}
		if isService(zone) {
			source, subject, title, inSync = apiv1.AlertSourceServiceDNS, apiv1.Subject{Kind: apiv1.ResourceService, ID: zone}, "Site "+zone, "site DNS records in sync"
			if sv, ok := cur.siteSvcs[zone]; ok {
				title = "Site " + sv.Name
			}
			kinds = []kind{{apiv1.AlertServiceDNSConflict, f.conflicts, "conflict with records Eridian did not write"},
				{apiv1.AlertServiceDNSError, f.errors, "could not be written"},
				{apiv1.AlertServiceDNSNoEdge, f.kept, "keep their last values because no server may serve the site now (or none that may has a public address)"}}
		}
		for _, a := range kinds {
			key := a.kind + ":" + zone
			var err error
			if len(a.items) == 0 {
				err = s.opts.Alerts.ResolveAlert(ctx, key, inSync)
			} else {
				err = s.opts.Alerts.RaiseAlert(ctx, apiv1.Alert{Key: key, Source: source,
					Condition: apiv1.AutomationCondition(a.kind), Severity: apiv1.AlertWarning, Subject: subject,
					Message: fmt.Sprintf("%s: %d DNS record(s) %s: %s", title, len(a.items), a.what, strings.Join(a.items, "; "))})
			}
			if err != nil {
				s.log.Warn("managed DNS alert not recorded", "owner", zone, "kind", a.kind, "err", err)
			}
		}
	}
}

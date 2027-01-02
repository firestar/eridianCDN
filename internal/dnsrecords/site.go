package dnsrecords

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/publish"
	"eridian/internal/store"
)

// Managed DNS of site domains (contract v51, docs/site-mode-contract.md
// section 5.2). A service in delivery mode site with delivery.dns gets one
// A (and, with families dual, AAAA) set per domain listing the public
// addresses of the edges that serve the site now: delivered to them
// (targets, approved, edge role), delivery active, not in maintenance,
// known to have site delivery (publish.EdgePolicy), online by the
// controller's offline rule and not failing (Options.Live). There is no
// lookup: DNS is the only routing, so unlike zone DNS a held, draining or
// offline edge leaves the set in the next pass and comes back when it
// serves again. An edge counts per address family: one without a public
// IPv6 address does not serve AAAA. While one family has edges, records of
// the other are removed (service.go waits until the domain has a record
// left). When no edge that may serve the site has a public address at all,
// the records keep their last values (state kept, alert
// service_dns_no_edge): an empty set would send every client nowhere.
// Records of a stored service that cannot be read are left alone. Apex
// domains work like any other name: only A and AAAA are written, never a
// CNAME.
//
// Rows live in dns_managed_records like zone rows, with zone_id = the
// service ID, role site and owner_kind service (migration 19); the pass,
// ownership, conflict, adopt, backoff and provider-move rules are those of
// zone DNS (service.go).

// isService reports whether a row's owner (zone_id column, without the
// previous-provider suffix) is a site service.
func isService(owner string) bool { return strings.HasPrefix(owner, apiv1.PrefixService+"_") }

// readSiteServices reads the valid services in delivery mode site and the
// guarded paths of every stored service (as control computes them for
// snapshots, so that policy requires what the edges are sent). A record
// that does not decode or validate is skipped (it must not stop zone DNS)
// and named in unreadable: what it wants is unknown, so its records stay.
func readSiteServices(r *store.ReadTx) (out map[string]apiv1.Service, unreadable map[string]bool, guards publish.Guards, err error) {
	out, unreadable = map[string]apiv1.Service{}, map[string]bool{}
	var stored []apiv1.Service
	err = listAll(r, apiv1.ResourceService, func(res store.Resource) error {
		var sv apiv1.Service
		if json.Unmarshal(res.Data, &sv) != nil {
			unreadable[res.ID] = true
			return nil
		}
		sv.Revision = res.Revision
		stored = append(stored, sv)
		switch {
		case sv.Validate() != nil:
			unreadable[res.ID] = true
		case sv.Delivery.Site():
			out[sv.ID] = sv
		}
		return nil
	})
	if err != nil || len(out) == 0 {
		return out, unreadable, nil, err
	}
	ro, err := publish.ReadRollouts(r)
	if err != nil {
		return out, unreadable, nil, err
	}
	return out, unreadable, publish.ComputeGuards(stored, ro), nil
}

// read is readState with the live edge view of this controller.
func (s *Service) read(r *store.ReadTx) (state, error) {
	st, err := readState(r, s.opts.Reach)
	if err != nil {
		return st, err
	}
	st.policy = &publish.EdgePolicy{Guards: st.guards, Reports: s.opts.EdgeReports}
	st.live = s.opts.Live
	return st, nil
}

// SiteEdge reports whether edge n serves site service sv now, so that its
// addresses belong in the site's DNS. policy may be nil (features not
// checked), live too (every edge online). With feature reports, an edge
// must be known to have site delivery: snapshots leave only edges known to
// lack it out, but DNS is the only routing of a site, so an edge that never
// reported features (builds before v47, which ignore guarded services) is
// not listed either.
func SiteEdge(policy *publish.EdgePolicy, live func(string) bool, sv *apiv1.Service, n apiv1.NodeIdentity) bool {
	if !publish.Delivers(*sv, n, true) || !n.Serving() || !policy.Supports(sv, n.ID) || (live != nil && !live(n.ID)) {
		return false
	}
	if policy == nil || policy.Reports == nil {
		return true
	}
	rep, known := policy.Reports(n.ID)
	return known && rep.Has(apiv1.FeatureSite)
}

// siteTTL is delivery.dns.ttl with the site default.
func siteTTL(d *apiv1.ZoneDNS) int {
	if d.TTL == 0 {
		return apiv1.DefaultSiteDNSTTL
	}
	return d.TTL
}

// siteWants lists the records the site services with delivery.dns want.
// taken are the names zones want: a zone hostname cannot be a site domain
// (409 on writes), and should stored data still have both, the zone keeps
// the name. A domain two services with DNS claim goes to the first by ID
// (409 domain_dns_owner on writes).
func siteWants(st state, taken map[string]bool) []want {
	ids := make([]string, 0, len(st.siteSvcs))
	for id, sv := range st.siteSvcs {
		if sv.Delivery.DNS != nil {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	claimed := map[string]bool{}
	var out []want
	for _, id := range ids {
		sv := st.siteSvcs[id]
		d := sv.Delivery.DNS
		prefer := apiv1.ReachRoleEdgeHTTP
		if !slices.Contains(sv.Listeners, apiv1.ListenerHTTP) {
			prefer = apiv1.ReachRoleEdgeHTTPS
		}
		// nodeIDs are all eligible edges, ids4 and ids6 those with a public
		// address of the family.
		var v4, v6, nodeIDs, names, ids4, names4, ids6, names6 []string
		for _, nid := range st.order {
			n := st.nodes[nid]
			if !SiteEdge(st.policy, st.live, &sv, n) {
				continue
			}
			res := apiv1.ResolveReach(st.reach, n.ID, n.GroupIDs)
			var site *apiv1.Site
			if s, ok := st.sites[n.SiteID]; ok {
				site = &s
			}
			if e, _ := apiv1.ResolveExposure(res, site); e == apiv1.ExposureInternal {
				continue // private networks only: never in public DNS
			}
			a4, a6 := publicAddrs(res, prefer)
			if a4 != "" {
				ids4, names4 = append(ids4, n.ID), append(names4, n.Name)
				if !slices.Contains(v4, a4) {
					v4 = append(v4, a4)
				}
			}
			if a6 != "" {
				ids6, names6 = append(ids6, n.ID), append(names6, n.Name)
				if !slices.Contains(v6, a6) {
					v6 = append(v6, a6)
				}
			}
			nodeIDs, names = append(nodeIDs, n.ID), append(names, n.Name)
		}
		slices.Sort(v4)
		slices.Sort(v6)
		// live: at least one wanted family has an address.
		live := len(v4) > 0 || (len(v6) > 0 && d.Families != apiv1.DNSFamiliesIPv4)
		for _, dom := range sv.Domains {
			if taken[dom] || claimed[dom] {
				continue
			}
			claimed[dom] = true
			base := want{zone: id, name: dom, role: apiv1.ZoneDNSRoleSite, provider: d.ProviderID, ttl: siteTTL(d), adopt: d.Adopt}
			for _, fam := range []struct {
				typ                string
				values, ids, names []string
			}{{"A", v4, ids4, names4}, {"AAAA", v6, ids6, names6}} {
				if fam.typ == "AAAA" && d.Families == apiv1.DNSFamiliesIPv4 {
					continue
				}
				w := base
				w.typ = fam.typ
				r, ok := st.rows[w.key()]
				switch {
				case len(fam.values) > 0:
					w.values, w.nodeIDs, w.nodeNames = fam.values, fam.ids, fam.names
				case !live && ((ok && r.managed) || (len(nodeIDs) == 0 && (ok || fam.typ == "A"))):
					// No edge serves the site in any family: keep what the
					// provider has.
					w.kept = true
					if ok && r.provider == d.ProviderID {
						w.values = slices.Clone(r.wanted)
						if len(w.values) == 0 && r.managed {
							w.values = slices.Clone(r.found)
						}
					}
				case fam.typ == "A" && !(ok && r.managed):
					// Nothing to keep or remove: reported as no_address, never
					// written. A managed A is stale while AAAA is live.
					w.nodeIDs, w.nodeNames = nodeIDs, names
				default:
					continue
				}
				out = append(out, w)
			}
		}
	}
	return out
}

// keptReason explains a kept record.
const keptReason = "no server may serve the site now (all offline, held, draining, in maintenance, excluded, without site delivery " +
	"or without a public address); the record keeps its last values rather than sending clients nowhere"

// ---- status, sync, adopt (GET/POST /api/v1/services/{id}/dns...) ----

func loadSiteService(r *store.ReadTx, id string) (apiv1.Service, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixService); err != nil {
		return apiv1.Service{}, err.(*apiv1.Error).WithField("id")
	}
	res, err := r.Get(apiv1.ResourceService, id)
	if err != nil {
		return apiv1.Service{}, err
	}
	var sv apiv1.Service
	if err := json.Unmarshal(res.Data, &sv); err != nil {
		return sv, apiv1.Wrap(apiv1.CodeInternal, err, "decode service")
	}
	sv.Revision = res.Revision
	return sv, nil
}

// siteDNS is the service's delivery.dns in site mode (nil otherwise).
func siteDNS(sv apiv1.Service) *apiv1.ZoneDNS {
	if !sv.Delivery.Site() {
		return nil
	}
	return sv.Delivery.DNS
}

// ServiceStatus returns site service id's managed records
// (eridian.service_dns_status/v1): the wanted ones and stale ones still
// being removed. A service without site DNS lists only stale records.
func (s *Service) ServiceStatus(ctx context.Context, id string) (apiv1.ServiceDNSStatus, error) {
	out := apiv1.ServiceDNSStatus{Schema: apiv1.SchemaServiceDNSStatus, ServiceID: id, Records: []apiv1.ZoneDNSRecord{}}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	var (
		sv  apiv1.Service
		cur state
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		if sv, err = loadSiteService(r, id); err != nil {
			return err
		}
		cur, err = s.read(r)
		return err
	}); err != nil {
		return out, err
	}
	out.DNS = siteDNS(sv)
	if out.DNS != nil && s.opts.DNS != nil {
		if p, err := s.opts.DNS.Get(ctx, out.DNS.ProviderID); err == nil {
			out.ProviderName, out.ProviderKind = p.Name, p.Kind
		}
	}
	var last time.Time
	out.Records, last = s.records(ctx, cur, id)
	out.Count()
	out.LastSync, out.NextSync, out.LastError = s.syncTimes(id, out.DNS != nil || len(out.Records) > 0, last)
	return out, nil
}

// ServiceSync runs a pass for site service id now (backoff ignored) and
// returns its status; ?remove_previous=true removes the records kept at
// the service's previous DNS provider instead (RemovePrevious).
func (s *Service) ServiceSync(ctx context.Context, id string) (apiv1.ServiceDNSStatus, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.ServiceDNSStatus{}, err
	}
	if err := st.View(ctx, func(r *store.ReadTx) error { _, err := loadSiteService(r, id); return err }); err != nil {
		return apiv1.ServiceDNSStatus{}, err
	}
	if err := s.pass(ctx, id, true, false); err != nil {
		return apiv1.ServiceDNSStatus{}, err
	}
	return s.ServiceStatus(ctx, id)
}

// ServiceAdopt marks one wanted record of site service id for take-over
// (audited as service.dns_adopted), runs a pass for the service and
// returns its status. With a DNS provider of kind eridian the caller
// needs dns.edit as well (hostedAdopt).
func (s *Service) ServiceAdopt(ctx context.Context, actor apiv1.Actor, id string, req apiv1.ZoneDNSAdopt) (apiv1.ServiceDNSStatus, error) {
	req.Name = apiv1.NormalizeDomain(req.Name)
	if err := req.Validate(); err != nil {
		return apiv1.ServiceDNSStatus{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ServiceDNSStatus{}, err
	}
	now := s.now()
	err = st.Update(ctx, func(tx *store.Tx) error {
		sv, err := loadSiteService(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		d := siteDNS(sv)
		if d == nil {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "service %s does not manage DNS records (set delivery.dns in delivery mode site first)", id).
				WithField("delivery.dns")
		}
		if err := hostedAdopt(ctx, &tx.ReadTx, d.ProviderID); err != nil {
			return err
		}
		cur, err := s.read(&tx.ReadTx)
		if err != nil {
			return err
		}
		return s.markAdopt(tx, actor, cur, recKey{id, req.Name, req.Type}, now, "service.dns_adopted",
			apiv1.Subject{Kind: apiv1.ResourceService, ID: id}, fmt.Sprintf("service %s", id))
	})
	if err != nil {
		return apiv1.ServiceDNSStatus{}, err
	}
	s.log.Info("managed DNS record adopted", "service", id, "name", req.Name, "type", req.Type)
	if err := s.pass(ctx, id, true, false); err != nil {
		return apiv1.ServiceDNSStatus{}, err
	}
	return s.ServiceStatus(ctx, id)
}

// markAdopt sets adopt on the row of wanted record k and audits it.
func (s *Service) markAdopt(tx *store.Tx, actor apiv1.Actor, cur state, k recKey, now time.Time, event string, subject apiv1.Subject, who string) error {
	for _, w := range desired(cur) {
		if w.key() != k {
			continue
		}
		r, ok := cur.rows[k]
		if !ok {
			r = row{key: k, created: now, state: apiv1.ZoneDNSPending, provider: w.provider, role: w.role, wanted: w.values}
		}
		r.adopt = true
		if err := upsertRow(tx, r); err != nil {
			return err
		}
		data, _ := json.Marshal(map[string]any{"name": k.name, "type": k.typ, "found": nonNil(r.found), "wanted": nonNil(w.values)})
		_, err := tx.Append(apiv1.Event{Type: event, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
			Subject: subject, Data: data})
		return err
	}
	return apiv1.Errorf(apiv1.CodeNotFound, "%s wants no %s record %s", who, k.typ, k.name).WithField("name")
}

// SiteRoutes registers the site DNS API on the controller's /api/ mux
// (behind auth.Service.Protect; service.read / service.edit and the
// caller's customer scope, like the other service routes):
//
//	GET  /api/v1/services/{id}/dns        eridian.service_dns_status/v1
//	POST /api/v1/services/{id}/dns/sync   (no body) -> eridian.service_dns_status/v1 after a pass;
//	                                      ?remove_previous=true removes the records kept at the
//	                                      service's previous DNS provider instead
//	POST /api/v1/services/{id}/dns/adopt  eridian.zone_dns_adopt/v1 -> eridian.service_dns_status/v1 after a pass;
//	                                      dns.edit as well when the provider is kind eridian
func (s *Service) SiteRoutes(mux *http.ServeMux, a *auth.Service) {
	scoped := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, handler(func(w http.ResponseWriter, r *http.Request) error {
			id := r.PathValue("id")
			st, err := s.store()
			if err != nil {
				return err
			}
			var sv apiv1.Service
			if err := st.View(r.Context(), func(tx *store.ReadTx) error { sv, err = loadSiteService(tx, id); return err }); err != nil {
				return err
			}
			if err := a.CheckCustomer(r, perm, sv.CustomerID, apiv1.ResourceService, sv.ID); err != nil {
				return err
			}
			return f(w, r)
		}))
	}
	write := func(w http.ResponseWriter, st apiv1.ServiceDNSStatus, err error) error {
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, st)
		return nil
	}
	mux.Handle("GET /api/v1/services/{id}/dns", scoped(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request) error {
		st, err := s.ServiceStatus(r.Context(), r.PathValue("id"))
		return write(w, st, err)
	}))
	mux.Handle("POST /api/v1/services/{id}/dns/sync", scoped(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("id")
		if r.URL.Query().Get("remove_previous") == "true" {
			p, _ := auth.PrincipalFrom(r.Context())
			if _, err := s.RemovePrevious(r.Context(), p.Actor(), id); err != nil {
				return err
			}
			st, err := s.ServiceStatus(r.Context(), id)
			return write(w, st, err)
		}
		st, err := s.ServiceSync(r.Context(), id)
		return write(w, st, err)
	}))
	mux.Handle("POST /api/v1/services/{id}/dns/adopt", scoped(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request) error {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
		}
		var req apiv1.ZoneDNSAdopt
		if err := apiv1.Decode(body, apiv1.SchemaZoneDNSAdopt, &req); err != nil {
			return err
		}
		p, _ := auth.PrincipalFrom(r.Context())
		st, err := s.ServiceAdopt(r.Context(), p.Actor(), r.PathValue("id"), req)
		return write(w, st, err)
	}))
}

// ---- preview (publish.Options.SiteDNS) ----

// PreviewSite names, for a draft of service next, what its site DNS would
// change: per domain and type the values the provider would get and the
// edges behind them, or that the records are removed or kept. cur is the
// stored service (nil: new). Read inside the draft's transaction r.
func (s *Service) PreviewSite(r *store.ReadTx, cur *apiv1.Service, next apiv1.Service) ([]apiv1.ValidationProblem, error) {
	if siteDNS(next) == nil && (cur == nil || siteDNS(*cur) == nil) {
		return nil, nil
	}
	st, err := s.read(r)
	if err != nil {
		return nil, err
	}
	after := st
	after.siteSvcs = map[string]apiv1.Service{}
	for id, sv := range st.siteSvcs {
		if id != next.ID {
			after.siteSvcs[id] = sv
		}
	}
	if next.Delivery.Site() {
		after.siteSvcs[next.ID] = next
	}
	wanted := map[recKey]want{}
	for _, w := range desired(after) {
		if w.zone == next.ID {
			wanted[w.key()] = w
		}
	}
	var out []apiv1.ValidationProblem
	note := func(field, reason, msg string, details map[string]string) {
		if details == nil {
			details = map[string]string{}
		}
		details["reason"] = reason
		out = append(out, apiv1.ValidationProblem{Severity: apiv1.SeverityWarning, Code: apiv1.CodeFailedPrecondition, Field: field,
			Message: msg, Details: details})
	}
	keys := make([]recKey, 0, len(wanted))
	for k := range wanted {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b recKey) int { return strings.Compare(a.name+" "+a.typ, b.name+" "+b.typ) })
	for _, k := range keys {
		w := wanted[k]
		prev, had := st.rows[k]
		was := []string{}
		if had {
			was = nonNil(prev.found)
		}
		det := map[string]string{"name": w.name, "type": w.typ, "values": strings.Join(w.values, ","), "before": strings.Join(was, ","),
			"servers": strings.Join(w.nodeNames, ",")}
		switch {
		case w.kept:
			note("delivery.dns", "site_dns_kept", fmt.Sprintf("DNS %s %s: no server would serve the site with a public address; the record is not written (kept as %s)",
				w.name, w.typ, orNone(was)), det)
		case len(w.values) == 0:
			note("delivery.dns", "site_dns_no_address", fmt.Sprintf("DNS %s %s: the servers that would serve the site have no public address of this family",
				w.name, w.typ), det)
		case had && slices.Equal(prev.found, w.values):
			// unchanged: nothing to name
		case had && !prev.managed && len(prev.found) > 0 && !w.adopt && !prev.adopt:
			note("delivery.dns", "site_dns_conflict", fmt.Sprintf("DNS %s %s holds %s, not written by Eridian: it stays a conflict until adopted (wanted %s)",
				w.name, w.typ, strings.Join(was, ", "), strings.Join(w.values, ", ")), det)
		default:
			note("delivery.dns", "site_dns_change", fmt.Sprintf("DNS %s %s will be set to %s (%s), now %s", w.name, w.typ,
				strings.Join(w.values, ", "), strings.Join(w.nodeNames, ", "), orNone(was)), det)
		}
	}
	// Records of this service that would no longer be wanted go away.
	var gone []string
	for k, r := range st.rows {
		if base, _ := baseZone(k.zone); base != next.ID || !r.managed {
			continue
		}
		if _, ok := wanted[k]; !ok {
			gone = append(gone, k.name+" "+k.typ)
		}
	}
	slices.Sort(gone)
	for _, g := range gone {
		name, typ, _ := strings.Cut(g, " ")
		note("delivery.dns", "site_dns_remove", fmt.Sprintf("DNS %s %s, written by Eridian for this site, will be removed", name, typ),
			map[string]string{"name": name, "type": typ})
	}
	return out, nil
}

func orNone(vs []string) string {
	if len(vs) == 0 {
		return "none"
	}
	return strings.Join(vs, ", ")
}

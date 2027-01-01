package routing

import (
	"bytes"
	"context"
	"crypto"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// Options configure the controller-side Service.
type Options struct {
	Logger *slog.Logger
	// Changed is called after every committed write so snapshots are
	// rebuilt at once (control.Service.Notify).
	Changed func()
	// TraceSigner returns the cluster CA (enroll.Service.CA) route tests
	// sign trace tokens with (card 17); nil disables route tests.
	TraceSigner func() (crypto.Signer, error)
	// Transport carries route test requests (nil: a direct transport).
	Transport http.RoundTripper
	Now       func() time.Time
	// Advertise is the address the controller reaches node n's listener
	// kind at (card PD3: the explicit address of the role, LAN first,
	// before the heartbeat's guess). nil or "": the reported listener.
	Advertise func(n apiv1.NodeIdentity, kind apiv1.NodeListenerKind) string
}

// listener is where route tests and previews reach node n's listener kind.
func (s *Service) listener(n apiv1.NodeIdentity, kind apiv1.NodeListenerKind) string {
	if s.opts.Advertise != nil {
		if a := s.opts.Advertise(n, kind); a != "" {
			return a
		}
	}
	return apiv1.ListenerAddress(n.Listeners, kind)
}

// Service manages zone routes (resource "zone") on the controller. It
// never answers zone requests: lookup nodes do (Lookup).
type Service struct {
	src  auth.StoreSource
	opts Options
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{src: src, opts: opts}
}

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
func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

func (s *Service) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func decodeRoute(res store.Resource) (apiv1.ZoneRoute, error) {
	var z apiv1.ZoneRoute
	if err := json.Unmarshal(res.Data, &z); err != nil {
		return z, apiv1.Wrap(apiv1.CodeInternal, err, "decode zone route")
	}
	z.Revision = res.Revision
	z.Normalize() // records before v44: scope site
	return z, nil
}

func loadRoute(r *store.ReadTx, id string) (apiv1.ZoneRoute, error) {
	res, err := r.Get(apiv1.ResourceZone, id)
	if err != nil {
		return apiv1.ZoneRoute{}, err
	}
	return decodeRoute(res)
}

func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) error) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			if err := fn(res); err != nil {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func validID(id, prefix, field string) error {
	if err := apiv1.ValidateID(id, prefix); err != nil {
		return err.(*apiv1.Error).WithField(field)
	}
	return nil
}

func loadService(r *store.ReadTx, id, field string) (apiv1.Service, error) {
	res, err := r.Get(apiv1.ResourceService, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.Service{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "service %s does not exist", id).WithField(field)
	}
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

// check verifies references and conflicts of z inside a write
// transaction: the service and sites exist; every lookup node exists, has
// the lookup role, is in the route's site and is not revoked or
// decommissioned; one route per (service, site); a hostname routes one
// path prefix only once.
func check(r *store.ReadTx, z *apiv1.ZoneRoute) error {
	sv, err := loadService(r, z.ServiceID, "service_id")
	if err != nil {
		return err
	}
	// Sites are served directly on their domains (contract v51 section
	// 5.1): a lookup redirect to <edge>.<edge domain> would break cookies
	// and same-origin requests.
	if sv.Delivery.Site() {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "service %s is in delivery mode site: every edge that has it answers its domains "+
			"directly, without zones and lookups", sv.ID).WithField("service_id").WithDetail("reason", "site_mode")
	}
	sites := []struct{ id, field string }{{z.SiteID, "site_id"}, {z.FallbackSiteID, "fallback_site_id"}}
	for i, id := range z.SiteIDs { // global zones (contract v44)
		sites = append(sites, struct{ id, field string }{id, fmt.Sprintf("site_ids[%d]", i)})
	}
	for _, f := range sites {
		if f.id == "" {
			continue
		}
		if _, err := r.Get(apiv1.ResourceSite, f.id); err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "site %s does not exist", f.id).WithField(f.field)
			}
			return err
		}
	}
	for i, id := range z.LookupNodeIDs {
		field := fmt.Sprintf("lookup_node_ids[%d]", i)
		res, err := r.Get(apiv1.ResourceNode, id)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s does not exist", id).WithField(field)
		}
		if err != nil {
			return err
		}
		var n apiv1.NodeIdentity
		if err := json.Unmarshal(res.Data, &n); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
		}
		switch {
		case !slices.Contains(n.Roles, apiv1.RoleLookup):
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s does not run the lookup role", id).WithField(field)
		case !z.Global() && n.SiteID != z.SiteID:
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "lookup node %s is not in site %s", id, z.SiteID).WithField(field)
		case n.Membership == apiv1.MembershipRevoked || n.Membership == apiv1.MembershipDecommissioned:
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s is %s", id, n.Membership).WithField(field)
		}
	}
	if err := checkSiteDomains(r, z); err != nil {
		return err
	}
	if err := checkDNS(r, z); err != nil {
		return err
	}
	prefixes := map[string]string{} // service ID -> path prefix
	return listAll(r, apiv1.ResourceZone, func(res store.Resource) error {
		o, err := decodeRoute(res)
		if err != nil || o.ID == z.ID {
			return err
		}
		o.Normalize()
		if o.ServiceID == z.ServiceID && o.Global() && z.Global() {
			return apiv1.Errorf(apiv1.CodeAlreadyExists, "service %s already has a global zone (%s)", z.ServiceID, o.ID).
				WithField("scope").WithDetail("zone_id", o.ID)
		}
		if o.ServiceID == z.ServiceID && !o.Global() && !z.Global() && o.SiteID == z.SiteID {
			return apiv1.Errorf(apiv1.CodeAlreadyExists, "service %s already has a route in site %s (%s)", z.ServiceID, z.SiteID, o.ID).
				WithField("site_id").WithDetail("zone_id", o.ID)
		}
		if o.Hostname != z.Hostname {
			return nil
		}
		p, ok := prefixes[o.ServiceID]
		if !ok {
			osv, err := loadService(r, o.ServiceID, "hostname")
			if apiv1.CodeOf(err) == apiv1.CodeFailedPrecondition {
				return nil // dangling route: its service was unpublished
			}
			if err != nil {
				return err
			}
			p, prefixes[o.ServiceID] = osv.PathPrefix, osv.PathPrefix
		}
		if p == sv.PathPrefix {
			return apiv1.Errorf(apiv1.CodeAlreadyExists, "%s%s is already routed by %s", z.Hostname, sv.PathPrefix, o.ID).
				WithField("hostname").WithDetail("zone_id", o.ID)
		}
		return nil
	})
}
func eventData(z apiv1.ZoneRoute) json.RawMessage {
	return mustJSON(map[string]any{"service_id": z.ServiceID, "scope": z.Scope, "site_id": z.SiteID, "site_ids": z.SiteIDs,
		"hostname": z.Hostname, "lookup_node_ids": z.LookupNodeIDs, "strategy": z.Strategy, "fallback_site_id": z.FallbackSiteID, "dns": z.DNS})
}

// checkDNS verifies managed DNS (v41): the DNS provider exists and its
// zones cover the zone hostname and the edge domain.
func checkDNS(r *store.ReadTx, z *apiv1.ZoneRoute) error {
	if z.DNS == nil {
		return nil
	}
	res, err := r.Get(apiv1.ResourceDNSProvider, z.DNS.ProviderID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "DNS provider %s does not exist", z.DNS.ProviderID).WithField("dns.provider_id")
	}
	if err != nil {
		return err
	}
	var p apiv1.DNSProvider
	if err := json.Unmarshal(res.Data, &p); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "decode dns provider")
	}
	for _, name := range []string{z.Hostname, z.EdgeDomain} {
		if apiv1.ZoneFor(p.Zones, name) == "" {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s is in none of DNS provider %s's zones (%s)", name, p.Name,
				strings.Join(p.Zones, ", ")).WithField("dns.provider_id")
		}
	}
	return nil
}

// checkSiteDomains (contract v51 section 5.1): a zone hostname cannot be a
// domain of a site service, and a zone's edge domain cannot have a site
// domain one label below it (it could be an edge host name there): 409
// conflict, reason site_domain, details service_id.
func checkSiteDomains(r *store.ReadTx, z *apiv1.ZoneRoute) error {
	return listAll(r, apiv1.ResourceService, func(res store.Resource) error {
		var sv apiv1.Service
		if json.Unmarshal(res.Data, &sv) != nil || !sv.Delivery.Site() {
			return nil
		}
		for _, d := range sv.Domains {
			switch {
			case d == z.Hostname:
				return apiv1.Errorf(apiv1.CodeConflict, "%s is a domain of site service %s, which its edges answer directly; a zone cannot route it", d, sv.ID).
					WithField("hostname").WithDetail("reason", "site_domain").WithDetail("service_id", sv.ID)
			case z.EdgeDomain != "" && OneLabelBelow(d, z.EdgeDomain):
				return apiv1.Errorf(apiv1.CodeConflict, "%s, a domain of site service %s, is one label below edge domain %s and could be taken for an edge host name",
					d, sv.ID, z.EdgeDomain).WithField("edge_domain").WithDetail("reason", "site_domain").WithDetail("service_id", sv.ID)
			}
		}
		return nil
	})
}

// OneLabelBelow reports whether name is <label>.<domain> (one label, not
// the domain itself): the shape of an edge host name of edge domain
// domain.
func OneLabelBelow(name, domain string) bool {
	label, rest, ok := strings.Cut(name, ".")
	return ok && label != "" && rest == domain
}

// checkHostedAdopt (card D8 F3 residual): a zone with dns.adopt on a DNS
// provider of kind eridian replaces record sets in hosted domains that a
// dns.edit user made, so creating it, or changing what its records are
// (dns, hostname, edge domain, scope or sites) while adopt is on, needs
// dns.edit besides cluster.edit. cur is the stored route (nil: create).
// Calls without a principal (controller-internal) are not checked.
func checkHostedAdopt(ctx context.Context, r *store.ReadTx, cur *apiv1.ZoneRoute, z *apiv1.ZoneRoute) error {
	if z.DNS == nil || !z.DNS.Adopt {
		return nil
	}
	p, ok := auth.PrincipalFrom(ctx)
	if !ok || p == nil || p.Can(auth.PermDNSEdit) {
		return nil
	}
	if cur != nil {
		names := func(z *apiv1.ZoneRoute) string {
			return string(mustJSON([]any{z.DNS, z.Hostname, z.EdgeDomain, z.Scope, z.SiteID, z.SiteIDs, z.FallbackSiteID}))
		}
		if names(cur) == names(z) {
			return nil
		}
	}
	res, err := r.Get(apiv1.ResourceDNSProvider, z.DNS.ProviderID)
	if err != nil {
		return err
	}
	var dp apiv1.DNSProvider
	if err := json.Unmarshal(res.Data, &dp); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "decode dns provider")
	}
	if dp.Kind != apiv1.DNSEridian {
		return nil
	}
	return apiv1.NewError(apiv1.CodePermissionDenied, "dns.adopt on a DNS provider of kind eridian takes over record sets in hosted domains: "+
		"it needs permission dns.edit").WithField("dns.adopt")
}

// CreateRoute adds a zone route.
func (s *Service) CreateRoute(ctx context.Context, actor apiv1.Actor, req apiv1.ZoneRouteRequest) (apiv1.ZoneRoute, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.ZoneRoute{}, err
	}
	z := req.Route(apiv1.NewID(apiv1.PrefixZone), 1)
	if err := z.Validate(); err != nil {
		return apiv1.ZoneRoute{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if err := check(&tx.ReadTx, &z); err != nil {
			return err
		}
		if err := checkHostedAdopt(ctx, &tx.ReadTx, nil, &z); err != nil {
			return err
		}
		_, err := tx.Create(apiv1.ResourceZone, z.ID, mustJSON(z), store.Change{Actor: actor, Summary: "zone route created",
			EventData: eventData(z)})
		return err
	})
	if err == nil {
		s.changed()
	}
	return z, err
}

// GetRoute returns zone route id.
func (s *Service) GetRoute(ctx context.Context, id string) (z apiv1.ZoneRoute, err error) {
	if err := validID(id, apiv1.PrefixZone, "id"); err != nil {
		return z, err
	}
	st, err := s.store()
	if err != nil {
		return z, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		z, err = loadRoute(r, id)
		return err
	})
	return z, err
}

// ListRoutes pages zone routes by ID; serviceID, when set, filters.
func (s *Service) ListRoutes(ctx context.Context, after string, limit int, serviceID string) ([]apiv1.ZoneRoute, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	limit = pageLimit(limit)
	var out []apiv1.ZoneRoute
	err = st.View(ctx, func(r *store.ReadTx) error {
		for len(out) < limit {
			page, err := r.List(apiv1.ResourceZone, after, limit)
			if err != nil {
				return err
			}
			for _, res := range page {
				after = res.ID
				z, err := decodeRoute(res)
				if err != nil {
					return err
				}
				if serviceID == "" || z.ServiceID == serviceID {
					out = append(out, z)
					if len(out) == limit {
						return nil
					}
				}
			}
			if len(page) < limit {
				return nil
			}
		}
		return nil
	})
	return out, err
}

// UpdateRoute replaces zone route id at revision expected. An identical
// request makes no new revision.
func (s *Service) UpdateRoute(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.ZoneRouteRequest) (apiv1.ZoneRoute, error) {
	if err := validID(id, apiv1.PrefixZone, "id"); err != nil {
		return apiv1.ZoneRoute{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ZoneRoute{}, err
	}
	var z apiv1.ZoneRoute
	changed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadRoute(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceZone, id, expected, cur.Revision); err != nil {
			return err
		}
		z = req.Route(id, cur.Revision)
		if bytes.Equal(mustJSON(z), mustJSON(cur)) {
			z = cur
			return nil
		}
		z.Revision = expected + 1
		if err := z.Validate(); err != nil {
			return err
		}
		if err := check(&tx.ReadTx, &z); err != nil {
			return err
		}
		if err := checkHostedAdopt(ctx, &tx.ReadTx, &cur, &z); err != nil {
			return err
		}
		changed = true
		_, err = tx.Update(apiv1.ResourceZone, id, expected, mustJSON(z), store.Change{Actor: actor, Summary: "zone route updated",
			EventData: eventData(z)})
		return err
	})
	if err == nil && changed {
		s.changed()
	}
	return z, err
}

// DeleteRoute removes zone route id; its lookups stop answering the
// hostname with their next snapshot.
func (s *Service) DeleteRoute(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	if err := validID(id, apiv1.PrefixZone, "id"); err != nil {
		return err
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadRoute(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceZone, id, expected, cur.Revision); err != nil {
			return err
		}
		_, err = tx.Delete(apiv1.ResourceZone, id, expected, store.Change{Actor: actor, Summary: "zone route deleted",
			EventData: eventData(cur)})
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	}
	return n
}

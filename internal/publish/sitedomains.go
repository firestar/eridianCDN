package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// Site domains (contract v51, docs/site-mode-contract.md section 5.1): a
// site service is served directly on its domains by every edge that has
// it, so its domains must not also be zone host names (a lookup would
// answer them with a redirect) or look like edge host names of a zone, and
// at most one service keeps a domain's managed DNS. The zone side of the
// same rules is routing.checkSiteDomains.

// oneLabelBelow reports whether name is <label>.<domain>: the shape of an
// edge host name of edge domain domain.
func oneLabelBelow(name, domain string) bool {
	label, rest, ok := strings.Cut(name, ".")
	return ok && label != "" && rest == domain
}

// siteDomainConflicts refuses, for site service sv:
//
//   - 422 failed_precondition, field delivery.mode, reason site_has_zones
//     (details zone_ids, comma-separated): zone routes name sv;
//   - 409 conflict, field domains[i], reason zone_hostname (details
//     zone_id): the domain is a zone's hostname;
//   - 409 conflict, field domains[i], reason edge_domain (details zone_id):
//     the domain is one label below a zone's edge domain;
//   - 409 conflict, field domains[i], reason domain_dns_owner (details
//     service_id, only to a caller who may read that service): another
//     site service with delivery.dns has the domain.
//
// Services in files mode are not checked here.
func siteDomainConflicts(r *store.ReadTx, sv *apiv1.Service, may func(customerID string) bool) error {
	if !sv.Delivery.Site() {
		return nil
	}
	var (
		naming   []string
		conflict error
	)
	err := listAll(r, apiv1.ResourceZone, func(res store.Resource) (bool, error) {
		var z apiv1.ZoneRoute
		if json.Unmarshal(res.Data, &z) != nil {
			return true, nil
		}
		if z.ServiceID == sv.ID {
			naming = append(naming, z.ID)
			return true, nil
		}
		for i, d := range sv.Domains {
			field := fmt.Sprintf("domains[%d]", i)
			switch {
			case conflict != nil:
			case d == z.Hostname:
				conflict = apiv1.Errorf(apiv1.CodeConflict, "%s is the hostname of zone route %s; a site is served directly and cannot share it with a zone", d, z.ID).
					WithField(field).WithDetail("reason", "zone_hostname").WithDetail("zone_id", z.ID)
			case z.EdgeDomain != "" && oneLabelBelow(d, z.EdgeDomain):
				conflict = apiv1.Errorf(apiv1.CodeConflict, "%s is one label below edge domain %s of zone route %s and could be taken for an edge host name",
					d, z.EdgeDomain, z.ID).WithField(field).WithDetail("reason", "edge_domain").WithDetail("zone_id", z.ID)
			}
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	if len(naming) > 0 {
		slices.Sort(naming)
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "zone routes %s route this service; delete them before switching it to delivery mode site",
			strings.Join(naming, ", ")).WithField("delivery.mode").WithDetail("reason", "site_has_zones").WithDetail("zone_ids", strings.Join(naming, ","))
	}
	if conflict != nil || sv.Delivery.DNS == nil {
		return conflict
	}
	return listAll(r, apiv1.ResourceService, func(res store.Resource) (bool, error) {
		o, err := decodeService(res)
		if err != nil || o.ID == sv.ID || !o.Delivery.Site() || o.Delivery.DNS == nil {
			return err == nil, err
		}
		for i, d := range sv.Domains {
			if !slices.Contains(o.Domains, d) {
				continue
			}
			field := fmt.Sprintf("domains[%d]", i)
			if !may(o.CustomerID) {
				return false, apiv1.Errorf(apiv1.CodeConflict, "another site service keeps the managed DNS of %s", d).
					WithField(field).WithDetail("reason", "domain_dns_owner")
			}
			return false, apiv1.Errorf(apiv1.CodeConflict, "site service %s keeps the managed DNS of %s; only one service may", o.ID, d).
				WithField(field).WithDetail("reason", "domain_dns_owner").WithDetail("service_id", o.ID)
		}
		return true, nil
	})
}

// siteDomainShared warns (reason site_domain_shared) when a service shares
// a domain with a site service on a longer path prefix but is not
// delivered to every edge the site is served from (and listed in the
// site's DNS): there the site answers those paths. next is checked in both
// roles: as the site, and as the service on the longer prefix.
func (s *Service) siteDomainShared(r *store.ReadTx, next apiv1.Service, nodes []apiv1.NodeIdentity, pol *EdgePolicy) ([]apiv1.ValidationProblem, error) {
	var others []apiv1.Service
	if err := listAll(r, apiv1.ResourceService, func(res store.Resource) (bool, error) {
		o, err := decodeService(res)
		if err == nil && o.ID != next.ID {
			others = append(others, o)
		}
		return err == nil, err
	}); err != nil {
		return nil, err
	}
	var out []apiv1.ValidationProblem
	check := func(site, sub apiv1.Service) error {
		if !site.Delivery.Site() || sub.Delivery.Site() || sub.PathPrefix == site.PathPrefix || !strings.HasPrefix(sub.PathPrefix, site.PathPrefix) {
			return nil
		}
		var shared []string
		for _, d := range site.Domains {
			if slices.Contains(sub.Domains, d) {
				shared = append(shared, d)
			}
		}
		if len(shared) == 0 {
			return nil
		}
		members, err := selectedMembers(r, sub, nodes)
		if err != nil {
			return err
		}
		var missing []string
		for _, n := range Live(nodes) {
			if !Delivers(site, n, true) || !n.Serving() || !pol.Supports(&site, n.ID) {
				continue
			}
			if _, m := members[n.ID]; !Delivers(sub, n, m) {
				missing = append(missing, n.Name)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		slices.Sort(missing)
		other := site.ID // the service of the pair that is not next
		if site.ID == next.ID {
			other = sub.ID
		}
		out = append(out, apiv1.ValidationProblem{Severity: apiv1.SeverityWarning, Code: apiv1.CodeFailedPrecondition, Field: "domains",
			Message: fmt.Sprintf("%s%s is answered by service %s only where it is delivered; on %s the site %s answers these paths",
				strings.Join(shared, ", "), sub.PathPrefix, sub.Name, strings.Join(missing, ", "), site.Name),
			Details: map[string]string{"reason": "site_domain_shared", "service_id": other, "servers": strings.Join(missing, ",")}})
		return nil
	}
	for _, o := range others {
		if err := check(next, o); err != nil {
			return nil, err
		}
		if err := check(o, next); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// siteProblems are the preview notes of a site draft (contract v51):
// shared domains, and what its managed DNS would change (Options.SiteDNS).
func (s *Service) siteProblems(r *store.ReadTx, cur *apiv1.Service, next apiv1.Service, nodes []apiv1.NodeIdentity, pol *EdgePolicy) ([]apiv1.ValidationProblem, error) {
	out, err := s.siteDomainShared(r, next, nodes, pol)
	if err != nil {
		return nil, err
	}
	if s.opts.SiteDNS != nil {
		dns, err := s.opts.SiteDNS(r, cur, next)
		if err != nil {
			return nil, err
		}
		out = append(out, dns...)
	}
	return out, nil
}

// checkSiteDNS checks delivery.dns of site service sv (contract v51
// section 5.2) inside the write transaction: the DNS provider exists
// (invalid_argument) and its zones cover every domain (invalid_argument,
// field delivery.dns.provider_id, as zone routes check theirs); with
// adopt on a provider of kind eridian, creating the setting or changing
// what it covers (dns, domains) needs dns.edit, because it takes over
// record sets in hosted domains that a dns.edit user made (dns contract 21
// revision 3). Calls without a principal (controller-internal) skip the
// permission check.
func checkSiteDNS(ctx context.Context, r *store.ReadTx, sv *apiv1.Service) error {
	if !sv.Delivery.Site() || sv.Delivery.DNS == nil {
		return nil
	}
	d := sv.Delivery.DNS
	res, err := r.Get(apiv1.ResourceDNSProvider, d.ProviderID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "DNS provider %s does not exist", d.ProviderID).WithField("delivery.dns.provider_id")
	}
	if err != nil {
		return err
	}
	var p apiv1.DNSProvider
	if err := json.Unmarshal(res.Data, &p); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "decode dns provider")
	}
	for _, dom := range sv.Domains {
		if apiv1.ZoneFor(p.Zones, dom) == "" {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s is in none of DNS provider %s's zones (%s)", dom, p.Name,
				strings.Join(p.Zones, ", ")).WithField("delivery.dns.provider_id")
		}
	}
	if !d.Adopt || p.Kind != apiv1.DNSEridian {
		return nil
	}
	pr, ok := auth.PrincipalFrom(ctx)
	if !ok || pr == nil || pr.Can(auth.PermDNSEdit) {
		return nil
	}
	if cur, err := loadService(r, sv.ID); err == nil && cur.Delivery.Site() && cur.Delivery.DNS != nil &&
		mustJSONString(cur.Delivery.DNS) == mustJSONString(d) && slices.Equal(cur.Domains, sv.Domains) {
		return nil // what the setting covers did not change
	}
	return apiv1.NewError(apiv1.CodePermissionDenied, "delivery.dns.adopt on a DNS provider of kind eridian takes over record sets in hosted domains: "+
		"it needs permission dns.edit").WithField("delivery.dns.adopt")
}

func mustJSONString(v any) string { return string(mustJSON(v)) }

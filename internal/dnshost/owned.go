package dnshost

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// The internal API of DNS providers of kind eridian (card D4,
// internal/acmedns/eridian.go): managed zone DNS records and DNS-01
// challenges written into hosted domains as owned sets, and the serving
// state the DNS-01 propagation check waits for. Only apiv1 types cross it,
// so acmedns does not import this package (certs tests import acmedns).

// HostedDomainByName returns the live hosted domain named name (lowercase
// ASCII); failed_precondition when there is none or it is kept at a DNS
// provider.
func (s *Service) HostedDomainByName(ctx context.Context, name string) (apiv1.DNSDomain, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.DNSDomain{}, err
	}
	name = apiv1.NormalizeDomain(name)
	var out apiv1.DNSDomain
	err = st.View(ctx, func(r *store.ReadTx) error {
		ds, err := liveDomains(r)
		if err != nil {
			return err
		}
		for _, d := range ds {
			if d.Name != name {
				continue
			}
			if d.Backend != apiv1.DNSBackendEridian {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is kept at a DNS provider, not hosted on Eridian nameservers", name).
					WithDetail("domain_id", d.ID)
			}
			out = d
			return nil
		}
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a hosted domain (add it under DNS > Domains with backend eridian)", name)
	})
	return out, err
}

// HostedSet returns hosted domain id's set at relative name and type, as
// stored (any owner) or derived (owner system); nil when there is none.
func (s *Service) HostedSet(ctx context.Context, id, name string, typ apiv1.RecordType) (*apiv1.DNSRecordSet, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out *apiv1.DNSRecordSet
	err = st.View(ctx, func(r *store.ReadTx) error {
		state, err := s.readState(r, id)
		if err != nil {
			return err
		}
		if !state.hosted() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is not hosted on Eridian nameservers", state.dom.Name)
		}
		key := apiv1.RecordKey(name, typ)
		for _, rs := range append(slices.Clone(state.cur), systemSets(state.dom, state.ts)...) {
			if rs.Key() == key {
				c := rs
				if c.Owner == "" {
					c.Owner = apiv1.OwnerUser
				}
				out = &c
				return nil
			}
		}
		return nil
	})
	return out, err
}

// WriteOwnedSets is WriteOwned with plain arguments (acmedns.Hosted).
func (s *Service) WriteOwnedSets(ctx context.Context, actor apiv1.Actor, id string, owner apiv1.RecordOwner, ref string,
	upserts, deletes []apiv1.DNSRecordSet, adopt bool) (apiv1.DNSChangeResult, error) {
	return s.WriteOwned(ctx, actor, id, OwnedChange{Owner: owner, Ref: ref, Upserts: upserts, Deletes: deletes, Adopt: adopt})
}

// ServingTargets returns hosted domain id's status (each assigned
// server's state and the serial it answers) and, per server, the
// addresses to ask over DNS: the public (glue) addresses first, then the
// LAN host of its reach records, each as host:53 (the LAN address of
// role dns keeps its port).
func (s *Service) ServingTargets(ctx context.Context, id string) (apiv1.DNSDomainStatus, map[string][]string, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.DNSDomainStatus{}, nil, err
	}
	var (
		out   apiv1.DNSDomainStatus
		addrs = map[string][]string{}
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		state, err := s.readState(r, id)
		if err != nil {
			return err
		}
		if !state.hosted() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is not hosted on Eridian nameservers", state.dom.Name)
		}
		out = domainStatus(state)
		var reach map[string]apiv1.NodeReach
		if s.opts.Reach != nil {
			if reach, err = s.opts.Reach(r); err != nil {
				return err
			}
		}
		for _, nid := range state.dom.NameserverNodeIDs {
			sv := state.f.byID[nid]
			if sv == nil {
				continue
			}
			var list []string
			add := func(hp string) {
				if hp != "" && !slices.Contains(list, hp) {
					list = append(list, hp)
				}
			}
			for _, a := range sv.addrs() {
				add(net.JoinHostPort(a, "53"))
			}
			res := apiv1.ResolveReach(reach, nid, sv.n.GroupIDs)
			for _, role := range append([]apiv1.ReachRole{apiv1.ReachRoleDNS}, apiv1.ReachRoles...) {
				for _, a := range res.Addresses {
					if a.Role != role || a.LAN == "" {
						continue
					}
					host, port, err := net.SplitHostPort(a.LAN)
					if err != nil {
						host, port = a.LAN, ""
					}
					if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err != nil {
						continue
					}
					if role != apiv1.ReachRoleDNS || port == "" {
						port = "53"
					}
					add(net.JoinHostPort(strings.Trim(host, "[]"), port))
				}
			}
			addrs[nid] = list
		}
		return nil
	})
	return out, addrs, err
}

// DomainUsers names the zone routes and managed certificates that use
// hosted domain name through a DNS provider of kind eridian, and the
// cluster settings that name the domain (either backend: the nameserver
// domain, contract v50). Deleting the domain is refused while there are
// any.
func DomainUsers(r *store.ReadTx, name string) (providers, zones, certs, settings []string, err error) {
	names, err := nsauto.Read(r)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if names.On() && names.Domain.Name == name {
		settings = append(settings, apiv1.SettingDNSNameserverDomain)
	}
	zonesOf := map[string][]string{} // eridian providers listing name -> their zones
	if err := listAll(r, apiv1.ResourceDNSProvider, func(res store.Resource) error {
		var p apiv1.DNSProvider
		if json.Unmarshal(res.Data, &p) == nil && p.Kind == apiv1.DNSEridian && slices.Contains(p.Zones, name) {
			providers = append(providers, res.ID)
			zonesOf[res.ID] = p.Zones
		}
		return nil
	}); err != nil {
		return nil, nil, nil, nil, err
	}
	if len(providers) == 0 {
		return nil, nil, nil, settings, nil
	}
	// A user lands in this domain when the provider's longest zone for
	// its name is this domain.
	in := func(provider, host string) bool {
		zs, ok := zonesOf[provider]
		return ok && host != "" && apiv1.ZoneFor(zs, host) == name
	}
	if err := listAll(r, apiv1.ResourceZone, func(res store.Resource) error {
		var z apiv1.ZoneRoute
		if json.Unmarshal(res.Data, &z) == nil && z.DNS != nil && (in(z.DNS.ProviderID, z.Hostname) || in(z.DNS.ProviderID, z.EdgeDomain)) {
			zones = append(zones, res.ID)
		}
		return nil
	}); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := listAll(r, apiv1.ResourceCertificate, func(res store.Resource) error {
		var c apiv1.Certificate
		if json.Unmarshal(res.Data, &c) != nil {
			return nil
		}
		for _, ch := range c.Challenges {
			if ch.Type == apiv1.ChallengeDNS01 && in(ch.DNSProviderID, ch.Domain) {
				certs = append(certs, res.ID)
				break
			}
		}
		return nil
	}); err != nil {
		return nil, nil, nil, nil, err
	}
	return providers, zones, certs, settings, nil
}

// settingError is the refusal to delete domain name while cluster settings
// name it.
func settingError(name string, settings []string) error {
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s has the names of your nameservers (setting %s); choose another domain or none there first",
		name, strings.Join(settings, ", ")).WithDetail("reason", "nameserver_domain").WithDetail("settings", strings.Join(settings, ","))
}

// usersError is the refusal to delete hosted domain name while zones or
// certificates use it (through providers).
func usersError(name string, providers, zones, certs []string) error {
	var parts []string
	if len(zones) > 0 {
		parts = append(parts, "zone route(s) "+strings.Join(zones, ", "))
	}
	if len(certs) > 0 {
		parts = append(parts, "certificate(s) "+strings.Join(certs, ", "))
	}
	var e *apiv1.Error
	if len(parts) > 0 {
		e = apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is used by %s through DNS provider %s (kind eridian); move them to another DNS provider or turn their DNS off first",
			name, strings.Join(parts, " and "), strings.Join(providers, ", "))
	} else {
		e = apiv1.Errorf(apiv1.CodeFailedPrecondition, "DNS provider %s (kind eridian) serves %s; remove the zone from it first", strings.Join(providers, ", "), name)
	}
	e = e.WithDetail("provider_id", providers[0]).WithDetail("providers", strings.Join(providers, ","))
	if len(zones) > 0 {
		e = e.WithDetail("zone_id", zones[0]).WithDetail("zones", strings.Join(zones, ","))
	}
	if len(certs) > 0 {
		e = e.WithDetail("certificate_id", certs[0]).WithDetail("certificates", strings.Join(certs, ","))
	}
	return e
}

package dnshost

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/control"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// server is one server as a nameserver candidate.
type server struct {
	n   apiv1.NodeIdentity
	set control.NameserverSetting
	// v4 and v6 are its public addresses for glue and checks.
	v4, v6   []string
	problems []string
	internal bool
	view     control.NameserverView
}

func (sv *server) supported() bool {
	return sv.view.Report.Has(apiv1.FeatureNameserver)
}

func (sv *server) addrs() []string { return append(slices.Clone(sv.v4), sv.v6...) }

// fleet is every server, read in one transaction.
type fleet struct {
	byID  map[string]*server
	order []string
	// names are the automatic nameserver names; auto the names inside the
	// nameserver domain by server ID (autonames.go).
	names nsauto.Names
	auto  map[string]*autoName
}

func (s *Service) readFleet(r *store.ReadTx) (*fleet, error) {
	f := &fleet{byID: map[string]*server{}}
	var nodes []apiv1.NodeIdentity
	if err := listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
		var n apiv1.NodeIdentity
		if json.Unmarshal(res.Data, &n) == nil && n.ID != "" {
			nodes = append(nodes, n)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	groups := map[string]string{}
	if err := listAll(r, apiv1.ResourceGroup, func(res store.Resource) error {
		var g struct{ Name string }
		_ = json.Unmarshal(res.Data, &g)
		groups[res.ID] = g.Name
		return nil
	}); err != nil {
		return nil, err
	}
	sites := map[string]apiv1.Site{}
	if err := listAll(r, apiv1.ResourceSite, func(res store.Resource) error {
		var st apiv1.Site
		if json.Unmarshal(res.Data, &st) == nil {
			sites[res.ID] = st
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var recs map[string]apiv1.AgentSettings
	if s.opts.AgentSettings != nil {
		var err error
		if recs, err = s.opts.AgentSettings(r); err != nil {
			return nil, err
		}
	}
	var reach map[string]apiv1.NodeReach
	if s.opts.Reach != nil {
		var err error
		if reach, err = s.opts.Reach(r); err != nil {
			return nil, err
		}
	}
	var err error
	if f.names, err = nsauto.Read(r); err != nil {
		return nil, err
	}
	f.names.Reserve(nodes, recs)
	for _, n := range nodes {
		sv := &server{n: n}
		sv.set = control.NameserverSettings(resolve(recs, groups, n), n.ID, f.names)
		res := apiv1.ResolveReach(reach, n.ID, n.GroupIDs)
		var site *apiv1.Site
		if st, ok := sites[n.SiteID]; ok {
			site = &st
		}
		if e, _ := apiv1.ResolveExposure(res, site); e == apiv1.ExposureInternal {
			sv.internal = true
		}
		sv.v4, sv.v6, sv.problems = glueAddrs(res)
		if s.opts.Nodes != nil {
			sv.view = s.opts.Nodes.Nameserver(n.ID)
		}
		f.byID[n.ID] = sv
		f.order = append(f.order, n.ID)
	}
	slices.Sort(f.order)
	return f, readAutoNames(r, f)
}

// resolve is a node's settings resolution (as control resolves it).
func resolve(recs map[string]apiv1.AgentSettings, groups map[string]string, n apiv1.NodeIdentity) apiv1.NodeResolution {
	var override, cluster *apiv1.AgentSettings
	if rec, ok := recs[n.ID]; ok {
		override = &rec
	}
	if rec, ok := recs[apiv1.NodeDefaultsID]; ok {
		cluster = &rec
	}
	refs := make([]apiv1.AgentGroupRef, 0, len(n.GroupIDs))
	for _, g := range n.GroupIDs {
		name, ok := groups[g]
		if !ok {
			continue
		}
		ref := apiv1.AgentGroupRef{GroupID: g, Name: name}
		if rec, ok := recs[g]; ok {
			ref.Settings = &rec
		}
		refs = append(refs, ref)
	}
	return apiv1.ResolveNode(override, refs, cluster)
}

// glueAddrs are a server's public IP addresses: the reach role dns first
// (its port must be 53), else the other roles in display order. Host names
// cannot be glue.
func glueAddrs(res apiv1.ReachResolution) (v4, v6, problems []string) {
	add := func(ip netip.Addr) {
		ip = ip.Unmap()
		s := ip.WithZone("").String()
		switch {
		case ip.Is4() && !slices.Contains(v4, s):
			v4 = append(v4, s)
		case ip.Is6() && !slices.Contains(v6, s):
			v6 = append(v6, s)
		}
	}
	parse := func(a apiv1.ReachAddress) (netip.Addr, string, bool) {
		host, port, err := net.SplitHostPort(a.Public)
		if err != nil {
			host = a.Public
		}
		ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
		if err != nil {
			problems = append(problems, fmt.Sprintf("the public address %s of role %s is a name, not an IP address: glue needs addresses", a.Public, a.Role))
			return netip.Addr{}, port, false
		}
		return ip, port, true
	}
	dns := false
	for _, a := range res.Addresses {
		if a.Role != apiv1.ReachRoleDNS || a.Public == "" {
			continue
		}
		dns = true
		ip, port, ok := parse(a)
		if !ok {
			continue
		}
		if port != "" && port != "53" {
			problems = append(problems, fmt.Sprintf("the public nameserver address %s is not on port 53: resolvers only use port 53", a.Public))
		}
		add(ip)
	}
	if dns {
		return v4, v6, problems
	}
	for _, role := range apiv1.ReachRoles {
		for _, a := range res.Addresses {
			if a.Role != role || a.Public == "" {
				continue
			}
			if ip, _, ok := parse(a); ok {
				add(ip)
			}
		}
	}
	return v4, v6, problems
}

// target is one assigned nameserver of a domain, or (extra) a server that
// is not assigned but has its nameserver name in it.
type target struct {
	nodeID, nodeName string
	name             string // public name ("" when not set)
	v4, v6           []string
	// extra: not a nameserver of the domain; only its address is derived.
	extra bool
	// kept: the name is in the nameserver domain and its address records
	// are Eridian's (contract v50); noGlue: other records hold the name, or
	// another server has it, so no address is derived for this server.
	kept, noGlue bool
}

// targets are the domain's nameservers in order (servers that are not in
// the fleet any more are skipped), then, in the nameserver domain, the
// other servers named in it.
func targets(f *fleet, dom *apiv1.DNSDomain) []target {
	var out []target
	holder := map[string]string{} // kept name -> the server that has it
	if f.names.On() && dom.ID == f.names.Domain.ID {
		for id, a := range f.auto {
			if a.dup == "" {
				holder[a.name] = id
			}
		}
	}
	for _, id := range dom.NameserverNodeIDs {
		sv := f.byID[id]
		if sv == nil {
			continue
		}
		t := target{nodeID: id, nodeName: sv.n.Name, name: sv.set.PublicName, v4: sv.v4, v6: sv.v6}
		if h := holder[t.name]; h != "" {
			t.kept, t.noGlue = true, h != id || len(f.auto[id].found) > 0
		}
		out = append(out, t)
	}
	for _, id := range f.order {
		a := f.auto[id]
		if a == nil || holder[a.name] != id || slices.Contains(dom.NameserverNodeIDs, id) {
			continue
		}
		out = append(out, target{nodeID: id, nodeName: f.byID[id].n.Name, name: a.name, v4: a.v4, v6: a.v6,
			extra: true, kept: true, noGlue: len(a.found) > 0})
	}
	return out
}

// assigned are the targets that are nameservers of the domain.
func assigned(ts []target) []target {
	var out []target
	for _, t := range ts {
		if !t.extra {
			out = append(out, t)
		}
	}
	return out
}

// checkNameservers applies the rules of contract section 7.5 to a domain's
// nameserver list: errors (failed_precondition) and warnings.
func checkNameservers(f *fleet, domain string, ids []string, aliasNeeded bool) (error, []apiv1.DNSWarning) {
	var warns []apiv1.DNSWarning
	names := map[string]int{}
	for i, id := range ids {
		field := fmt.Sprintf("nameserver_node_ids[%d]", i)
		sv := f.byID[id]
		if sv == nil || sv.n.Membership != apiv1.MembershipApproved {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "server %s is not an approved server", id).WithField(field).
				WithDetail("reason", "not_approved"), nil
		}
		if !sv.supported() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "server %s (%s) runs a build without the nameserver; upgrade it first", sv.n.Name, id).
				WithField(field).WithDetail("reason", "unsupported").WithDetail("version", sv.view.Version), nil
		}
		if sv.set.PublicName == "" {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "server %s (%s) has no nameserver.public_name; set it on the server first", sv.n.Name, id).
				WithField(field).WithDetail("reason", "no_public_name"), nil
		}
		if j, dup := names[sv.set.PublicName]; dup {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "servers %d and %d have the same public name %s", j, i, sv.set.PublicName).
				WithField(field).WithDetail("reason", "duplicate_public_name"), nil
		}
		names[sv.set.PublicName] = i
		// A nameserver needs a public IP address: glue when its name is
		// inside the domain, and the delegation check either way.
		if len(sv.v4)+len(sv.v6) == 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "server %s has no public IP address (reach record, role dns): resolvers could not reach %s",
				sv.n.Name, sv.set.PublicName).WithField(field).WithDetail("reason", "no_public_address"), nil
		}
		if aliasNeeded && !sv.view.Report.Has(apiv1.FeatureDNSAlias) {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "the domain has an ALIAS record and server %s cannot answer it (no feature alias)", sv.n.Name).
				WithField(field).WithDetail("reason", "no_alias"), nil
		}
		if why := notServing(sv); why != "" {
			warns = append(warns, apiv1.DNSWarning{Code: apiv1.WarnNameserverNotServing, Message: fmt.Sprintf("%s (%s): %s", sv.n.Name, sv.set.PublicName, why)})
		}
	}
	if len(ids) < 2 {
		warns = append(warns, apiv1.DNSWarning{Code: apiv1.WarnFewNameservers,
			Message: fmt.Sprintf("%d nameserver(s): registrars usually need two, and one server is a single point of failure", len(ids))})
	} else if sites := siteSpread(f, ids); sites == 1 {
		warns = append(warns, apiv1.DNSWarning{Code: apiv1.WarnFewNameservers,
			Message: "every nameserver is in the same site (region): an outage there takes the domain down"})
	}
	return nil, warns
}

// siteSpread counts the distinct sites of servers ids (servers without a
// site count as one each).
func siteSpread(f *fleet, ids []string) int {
	seen := map[string]bool{}
	for _, id := range ids {
		if sv := f.byID[id]; sv != nil {
			k := sv.n.SiteID
			if k == "" {
				k = "node:" + id
			}
			seen[k] = true
		}
	}
	return len(seen)
}

// notServing says why an assigned server does not answer ("": it does).
func notServing(sv *server) string {
	switch {
	case sv.internal:
		return "its exposure is internal: resolvers on the internet cannot reach it"
	case sv.view.Conn != apiv1.ConnOnline:
		return "offline"
	case !sv.set.Enabled:
		return "nameserver.enabled is off"
	case sv.view.Report == nil || !sv.view.Report.Listening:
		why := "not listening"
		if sv.view.Report != nil && sv.view.Report.LastError != "" {
			why += ": " + sv.view.Report.LastError
		}
		return why
	}
	return ""
}

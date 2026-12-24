package vultr

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Firewall (contract v49, firewall plan card CS7, nameservers card D5).
//
// A Vultr instance is in exactly one firewall group, given when it is
// created (firewall_group_id) and changed with PATCH /instances/{id}.
// Inbound traffic that no rule accepts is dropped, for IPv4 and IPv6
// (rules carry ip_type v4 or v6). Eridian keeps one group per need,
// shared by every server of the account with that need and kept when
// servers are deleted:
//
//	eridian-nodes <roles>[ web][ dns]     e.g. "eridian-nodes agent+edge web"
//
//	controller  tcp 22 and the control port (7405) from each controller
//	            egress CIDR (v4 or v6 by the CIDR)
//	roles       tcp 7401 (peer: agent, lookup), 7402 (lookup), 7403 (edge)
//	            from 0.0.0.0/0 and ::/0
//	web         tcp 80, 443 from 0.0.0.0/0 and ::/0 (edges with open_web)
//	dns         udp 53 and tcp 53 from 0.0.0.0/0 and ::/0 (nameserver on)
//
// The group's rules are brought in step before a server is created with
// it: missing rules are added first, then rules Eridian made (notes
// "eridian ...") that are no longer wanted are removed, so a server is
// never less filtered than planned. Rules without an Eridian note
// (operators') are left alone. Turning a server's nameserver switch on or
// off moves it to the group with or without "dns" (same other rules).

const (
	groupPrefix = "eridian-nodes "
	notePrefix  = "eridian "
)

// fwRule is a Vultr firewall rule.
type fwRule struct {
	ID         int    `json:"id,omitempty"`
	Action     string `json:"action,omitempty"`
	IPType     string `json:"ip_type"`
	Protocol   string `json:"protocol"`
	Port       string `json:"port,omitempty"`
	Subnet     string `json:"subnet"`
	SubnetSize int    `json:"subnet_size"`
	Notes      string `json:"notes,omitempty"`
}

func (r fwRule) key() string {
	return strings.ToLower(r.IPType + "|" + r.Protocol + "|" + r.Port + "|" + r.Subnet + "/" + strconv.Itoa(r.SubnetSize))
}

func (r fwRule) source() string { return r.Subnet + "/" + strconv.Itoa(r.SubnetSize) }

// group is a Vultr firewall group.
type group struct {
	ID            string `json:"id"`
	Description   string `json:"description"`
	DateCreated   string `json:"date_created"`
	InstanceCount int    `json:"instance_count"`
	RuleCount     int    `json:"rule_count"`
	MaxRuleCount  int    `json:"max_rule_count"`
}

// groupSpec is what servers need.
type groupSpec struct {
	roles []apiv1.Role
	web   bool
	dns   bool
	ctl   cloud.ControlAccess
	// ctlRules, when set, are the controller rules to use instead of
	// ctl (copied from a server's current group: the nameserver switch
	// has no controller addresses at hand).
	ctlRules []fwRule
}

// rolePort is one role's inbound port.
type rolePort struct {
	role apiv1.Role
	note string
	port int
}

var rolePorts = []rolePort{
	{apiv1.RoleAgent, "peer", 7401},
	{apiv1.RoleLookup, "lookup", 7402},
	{apiv1.RoleEdge, "edge", 7403},
}

// portsFor returns the role ports of roles (a lookup without the agent
// role also gets the peer port, cloud.PortRoles).
func portsFor(roles []apiv1.Role) []rolePort {
	if len(roles) > 0 {
		roles = cloud.PortRoles(roles)
	}
	var out []rolePort
	for _, rp := range rolePorts {
		if slices.Contains(roles, rp.role) {
			out = append(out, rp)
		}
	}
	return out
}

// description names the group for s.
func (s groupSpec) description() string {
	var names []string
	for _, rp := range portsFor(s.roles) {
		names = append(names, string(rp.role))
	}
	if len(names) == 0 {
		names = []string{"control"}
	}
	d := groupPrefix + strings.Join(names, "+")
	if s.web && slices.Contains(s.roles, apiv1.RoleEdge) {
		d += " web"
	}
	if s.dns {
		d += " dns"
	}
	return d
}

// parseDescription reads a group description back (ok false when the
// group is not Eridian's).
func parseDescription(d string) (groupSpec, bool) {
	rest, ok := strings.CutPrefix(d, groupPrefix)
	if !ok {
		return groupSpec{}, false
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return groupSpec{}, false
	}
	var s groupSpec
	if f[0] != "control" {
		for _, r := range strings.Split(f[0], "+") {
			role := apiv1.Role(r)
			if role != apiv1.RoleAgent && role != apiv1.RoleLookup && role != apiv1.RoleEdge {
				return groupSpec{}, false
			}
			s.roles = append(s.roles, role)
		}
	}
	for _, x := range f[1:] {
		switch x {
		case "web":
			s.web = true
		case "dns":
			s.dns = true
		default:
			return groupSpec{}, false
		}
	}
	return s, true
}

var anywhere = []fwRule{{IPType: "v4", Subnet: "0.0.0.0", SubnetSize: 0}, {IPType: "v6", Subnet: "::", SubnetSize: 0}}

// cidrRule turns a CIDR into a rule source.
func cidrRule(cidr string) (fwRule, bool) {
	ip, n, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil {
		if ip = net.ParseIP(strings.TrimSpace(cidr)); ip == nil {
			return fwRule{}, false
		}
		bits := 128
		if ip.To4() != nil {
			bits = 32
		}
		n = &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}
	}
	size, _ := n.Mask.Size()
	if v4 := n.IP.To4(); v4 != nil {
		return fwRule{IPType: "v4", Subnet: v4.String(), SubnetSize: size}, true
	}
	return fwRule{IPType: "v6", Subnet: n.IP.String(), SubnetSize: size}, true
}

// controlPorts are the controller's ports on a Linux server.
func controlPorts(ctl cloud.ControlAccess) []int { return ctl.Ports("linux") }

// wantRules are the rules of s's group.
func (s groupSpec) wantRules() []fwRule {
	var out []fwRule
	add := func(src fwRule, proto string, port int, note string) {
		r := src
		r.Protocol, r.Port, r.Notes = proto, strconv.Itoa(port), notePrefix+note
		out = append(out, r)
	}
	if s.ctlRules != nil {
		for _, r := range s.ctlRules {
			r.ID, r.Action = 0, ""
			out = append(out, r)
		}
	} else {
		for _, c := range s.ctl.Sources {
			src, ok := cidrRule(c)
			if !ok {
				continue
			}
			for _, port := range controlPorts(s.ctl) {
				add(src, "tcp", port, "control")
			}
		}
	}
	for _, rp := range portsFor(s.roles) {
		for _, src := range anywhere {
			add(src, "tcp", rp.port, rp.note)
		}
	}
	if s.web && slices.Contains(s.roles, apiv1.RoleEdge) {
		for _, port := range []int{80, 443} {
			for _, src := range anywhere {
				add(src, "tcp", port, "web")
			}
		}
	}
	if s.dns {
		for _, proto := range []string{"udp", "tcp"} {
			for _, src := range anywhere {
				add(src, proto, apiv1.NameserverPort, "dns")
			}
		}
	}
	return out
}

func isControlRule(r fwRule) bool { return r.Notes == notePrefix+"control" }

// ownRule reports whether Eridian made r (it may then remove it).
func ownRule(r fwRule) bool { return strings.HasPrefix(r.Notes, notePrefix) }

type cachedGroup struct {
	id    string
	rules string // wanted rule keys when last brought in step
	until time.Time
}

// forgetGroup drops cached entries for group id, so the next ensureGroup
// lists the account's groups again.
func (p *Provider) forgetGroup(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, c := range p.groups {
		if c.id == id {
			delete(p.groups, k)
		}
	}
}

// listGroups lists the account's firewall groups.
func (p *Provider) listGroups(ctx context.Context, a *account) ([]group, error) {
	var out []group
	err := restapi.Cursor(ctx, 50, func(ctx context.Context, cursor string) (string, error) {
		var page struct {
			Groups []group `json:"firewall_groups"`
			Meta   meta    `json:"meta"`
		}
		q := url.Values{"per_page": {"500"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if err := a.c.Do(ctx, http.MethodGet, "/firewalls", q, nil, &page); err != nil {
			return "", err
		}
		out = append(out, page.Groups...)
		return page.Meta.Links.Next, nil
	})
	if err != nil {
		return nil, classify(err)
	}
	return out, nil
}

// findGroup returns the oldest group with description d (nil if none).
func findGroup(groups []group, d string) *group {
	var match []group
	for _, g := range groups {
		if g.Description == d {
			match = append(match, g)
		}
	}
	if len(match) == 0 {
		return nil
	}
	sort.SliceStable(match, func(i, j int) bool {
		if match[i].DateCreated != match[j].DateCreated {
			return match[i].DateCreated < match[j].DateCreated
		}
		return match[i].ID < match[j].ID
	})
	return &match[0]
}

func (p *Provider) listRules(ctx context.Context, a *account, id string) ([]fwRule, error) {
	var out []fwRule
	err := restapi.Cursor(ctx, 20, func(ctx context.Context, cursor string) (string, error) {
		var page struct {
			Rules []fwRule `json:"firewall_rules"`
			Meta  meta     `json:"meta"`
		}
		q := url.Values{"per_page": {"500"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if err := a.c.Do(ctx, http.MethodGet, "/firewalls/"+url.PathEscape(id)+"/rules", q, nil, &page); err != nil {
			return "", err
		}
		out = append(out, page.Rules...)
		return page.Meta.Links.Next, nil
	})
	if err != nil {
		return nil, classify(err)
	}
	return out, nil
}

func ruleKeys(rules []fwRule) string {
	keys := make([]string, len(rules))
	for i, r := range rules {
		keys[i] = r.key()
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// ensureGroup finds or creates the group for s and brings its rules in
// step (add missing first, then remove Eridian rules no longer wanted).
// The result is remembered for CatalogTTL per wanted rule set.
func (p *Provider) ensureGroup(ctx context.Context, a *account, s groupSpec) (string, error) {
	d := s.description()
	want := s.wantRules()
	wantKeys := ruleKeys(want)
	ck := a.ck + "|group|" + d
	unlock := p.lock(ck)
	defer unlock()
	p.mu.Lock()
	c, ok := p.groups[ck]
	p.mu.Unlock()
	if ok && c.rules == wantKeys && p.opts.Now().Before(c.until) {
		return c.id, nil
	}
	groups, err := p.listGroups(ctx, a)
	if err != nil {
		return "", err
	}
	g := findGroup(groups, d)
	if g == nil {
		var out struct {
			Group group `json:"firewall_group"`
		}
		if err := a.c.Do(ctx, http.MethodPost, "/firewalls", nil, map[string]string{"description": d}, &out); err != nil {
			return "", classify(err)
		}
		if out.Group.ID == "" {
			return "", apiv1.NewError(apiv1.CodeUnavailable, "vultr: firewall group created without an ID; retrying")
		}
		g = &out.Group
		p.log.Info("vultr: created firewall group", "group", g.ID, "description", d)
	}
	have, err := p.listRules(ctx, a, g.ID)
	if err != nil {
		return "", err
	}
	if g.MaxRuleCount > 0 && len(want) > g.MaxRuleCount {
		return "", cloud.Permanent(apiv1.Errorf(apiv1.CodeResourceExhausted,
			"vultr: firewall group %q needs %d rules but Vultr allows %d per group; use fewer controller egress addresses", d, len(want), g.MaxRuleCount))
	}
	haveKeys := map[string]bool{}
	for _, r := range have {
		haveKeys[r.key()] = true
	}
	added := 0
	for _, r := range want {
		if haveKeys[r.key()] {
			continue
		}
		body := r
		body.ID, body.Action = 0, ""
		err := a.c.Do(ctx, http.MethodPost, "/firewalls/"+url.PathEscape(g.ID)+"/rules", nil, body, nil)
		if err != nil && restapi.Status(err) != http.StatusConflict {
			return "", classify(err)
		}
		haveKeys[r.key()] = true
		added++
	}
	wanted := map[string]bool{}
	for _, r := range want {
		wanted[r.key()] = true
	}
	removed := 0
	for _, r := range have {
		if wanted[r.key()] || !ownRule(r) || r.ID == 0 {
			continue
		}
		err := a.c.Do(ctx, http.MethodDelete, "/firewalls/"+url.PathEscape(g.ID)+"/rules/"+strconv.Itoa(r.ID), nil, nil, nil)
		if err != nil && restapi.Status(err) != http.StatusNotFound {
			return "", classify(err)
		}
		removed++
	}
	if added > 0 || removed > 0 {
		p.log.Info("vultr: firewall group brought in step", "group", g.ID, "description", d, "added", added, "removed", removed)
	}
	p.mu.Lock()
	p.groups[ck] = cachedGroup{id: g.ID, rules: wantKeys, until: p.opts.Now().Add(p.opts.CatalogTTL)}
	p.mu.Unlock()
	return g.ID, nil
}

// ---- plan (card CS7) ----

// planEntry is one plan entry with the rules it stands for.
type planEntry struct {
	e     apiv1.CloudFirewallEntry
	rules []fwRule
}

func entries(s groupSpec) []planEntry {
	d := s.description()
	mk := func(purpose, proto string, ports []int, roles []apiv1.Role, note string) planEntry {
		return planEntry{e: apiv1.CloudFirewallEntry{Name: d, Kind: apiv1.CloudFirewallObject, Action: apiv1.CloudFirewallCreate,
			Protocol: proto, Ports: ports, Roles: roles, Purpose: purpose, Note: note,
			Scope: "firewall group (shared by this account's servers with the same roles)"}}
	}
	var out []planEntry
	wantRules := s.wantRules()
	pick := func(pe planEntry, note string) planEntry {
		for _, r := range wantRules {
			if r.Notes == notePrefix+note && slices.Contains(pe.e.Ports, atoi(r.Port)) && r.Protocol == pe.e.Protocol {
				pe.rules = append(pe.rules, r)
				if src := r.source(); !slices.Contains(pe.e.Sources, displaySource(src)) {
					pe.e.Sources = append(pe.e.Sources, displaySource(src))
				}
			}
		}
		if pe.e.Sources == nil {
			pe.e.Sources = []string{}
		}
		return pe
	}
	ctlPorts := controlPorts(s.ctl)
	out = append(out, pick(mk(apiv1.FirewallPurposeController, apiv1.FirewallTCP, ctlPorts, nil,
		"SSH and the node control listener, from the controller's egress addresses only"), "control"))
	for _, rp := range portsFor(s.roles) {
		out = append(out, pick(mk(apiv1.FirewallPurposeRole, apiv1.FirewallTCP, []int{rp.port}, cloud.EntryRoles(s.roles, rp.role), ""), rp.note))
	}
	if s.web && slices.Contains(s.roles, apiv1.RoleEdge) {
		out = append(out, pick(mk(apiv1.FirewallPurposeWeb, apiv1.FirewallTCP, []int{80, 443}, []apiv1.Role{apiv1.RoleEdge},
			"HTTP and HTTPS to edges (ACME http-01 and serving)"), "web"))
	}
	return out
}

func displaySource(s string) string {
	switch s {
	case "0.0.0.0/0":
		return apiv1.AnyIPv4
	case "::/0":
		return apiv1.AnyIPv6
	}
	return s
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// FirewallPlan implements cloud.FirewallPlanner (GET calls only).
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	if req.Network != "" && req.Network != PublicNetwork {
		return apiv1.CloudFirewallPlan{}, invalid("network", "network %q is not offered (Vultr servers use %q)", req.Network, PublicNetwork)
	}
	if req.OS == "windows" {
		return apiv1.CloudFirewallPlan{}, invalid("image", "Vultr servers are Linux only")
	}
	s := groupSpec{roles: req.Roles, web: req.Web, ctl: req.Control}
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallKept, Entries: []apiv1.CloudFirewallEntry{}}
	list := entries(s)
	var have map[string]bool
	groups, err := p.listGroups(ctx, a)
	var g *group
	if err == nil {
		if g = findGroup(groups, s.description()); g != nil {
			var rules []fwRule
			if rules, err = p.listRules(ctx, a, g.ID); err == nil {
				have = map[string]bool{}
				for _, r := range rules {
					have[r.key()] = true
				}
			}
		}
	}
	for _, pe := range list {
		e := pe.e
		switch {
		case err != nil:
			e.Action = apiv1.CloudFirewallUnknown
		case g != nil && len(pe.rules) > 0 && allIn(pe.rules, have):
			e.Action = apiv1.CloudFirewallReuse
			e.Note = joinNote(e.Note, "existing rules of the group are used")
		case g != nil:
			e.Note = joinNote(e.Note, "rules are added to the existing group")
		}
		plan.Entries = append(plan.Entries, e)
	}
	if req.Nameserver {
		ns := groupSpec{roles: req.Roles, web: req.Web, ctl: req.Control, dns: true}
		action := apiv1.CloudFirewallCreate
		if err != nil {
			action = apiv1.CloudFirewallUnknown
		} else if findGroup(groups, ns.description()) != nil {
			action = apiv1.CloudFirewallReuse
		}
		for _, e := range cloud.NameserverEntries(ns.description(), apiv1.CloudFirewallObject, action, []string{apiv1.AnyIPv4, apiv1.AnyIPv6}) {
			e.Scope = "firewall group; servers move to it while their nameserver switch is on"
			plan.Entries = append(plan.Entries, e)
		}
	}
	if err != nil {
		plan.Note = "could not read the account's firewall groups (" + cloud.ErrorMessage(err) + "); missing groups and rules are created when the servers are"
	}
	plan.MarkPublic()
	return plan, nil
}

func allIn(rules []fwRule, have map[string]bool) bool {
	for _, r := range rules {
		if !have[r.key()] {
			return false
		}
	}
	return true
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// ---- nameserver switch (card D5) ----

// NameserverFirewall implements cloud.NameserverFirewall: the server moves
// to its group's twin with (open) or without UDP/TCP 53, keeping the
// controller rules of its current group. A server in a group Eridian did
// not create is left alone (note). The public address is reported fixed
// only when a Vultr reserved IP is attached to the server.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	in, err := p.get(ctx, a, srv.InstanceID)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if in == nil {
		return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "vultr: instance %s no longer exists", srv.InstanceID))
	}
	acc := cloud.NameserverAccess{}
	if in.MainIP != "" && in.MainIP != "0.0.0.0" {
		acc.Address = in.MainIP
		acc.AddressFixed = p.reserved(ctx, a, in)
		if !acc.AddressFixed {
			acc.AddressLost = "replaced"
		}
	}
	var cur *group
	if in.FirewallGroupID != "" && in.FirewallGroupID != "0" {
		var out struct {
			Group group `json:"firewall_group"`
		}
		err := a.c.Do(ctx, http.MethodGet, "/firewalls/"+url.PathEscape(in.FirewallGroupID), nil, nil, &out)
		if err != nil && restapi.Status(err) != http.StatusNotFound {
			return cloud.NameserverAccess{}, classify(err)
		}
		if err == nil {
			cur = &out.Group
		}
	}
	if cur == nil {
		acc.Note = "server " + srv.Name + " has no firewall group: Eridian does not attach one to an existing server; open UDP and TCP 53 by hand"
		return acc, nil
	}
	spec, ours := parseDescription(cur.Description)
	if !ours {
		acc.Note = "server " + srv.Name + " is in firewall group \"" + cur.Description + "\", which Eridian did not create: open UDP and TCP 53 there by hand"
		return acc, nil
	}
	if spec.dns == open {
		if open {
			acc.Entries = cloud.NameserverEntries(cur.Description, apiv1.CloudFirewallObject, apiv1.CloudFirewallReuse, []string{apiv1.AnyIPv4, apiv1.AnyIPv6})
		}
		return acc, nil
	}
	rules, err := p.listRules(ctx, a, cur.ID)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	spec.ctlRules = []fwRule{}
	for _, r := range rules {
		if isControlRule(r) {
			spec.ctlRules = append(spec.ctlRules, r)
		}
	}
	spec.dns = open
	id, err := p.ensureGroup(ctx, a, spec)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if err := a.c.Do(ctx, http.MethodPatch, "/instances/"+in.ID, nil, map[string]string{"firewall_group_id": id}, nil); err != nil {
		return cloud.NameserverAccess{}, classify(err)
	}
	p.log.Info("vultr: nameserver switch moved the server to another firewall group", "instance", in.ID, "group", id, "open", open)
	if open {
		acc.Entries = cloud.NameserverEntries(spec.description(), apiv1.CloudFirewallObject, apiv1.CloudFirewallCreate, []string{apiv1.AnyIPv4, apiv1.AnyIPv6})
	}
	return acc, nil
}

// reserved reports whether a reserved IP of the account is attached to
// in as its main address (GET /reserved-ips). Failures read as not fixed.
func (p *Provider) reserved(ctx context.Context, a *account, in *instance) bool {
	found := false
	err := restapi.Cursor(ctx, 20, func(ctx context.Context, cursor string) (string, error) {
		var page struct {
			IPs []struct {
				Subnet     string `json:"subnet"`
				InstanceID string `json:"instance_id"`
			} `json:"reserved_ips"`
			Meta meta `json:"meta"`
		}
		q := url.Values{"per_page": {"500"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if err := a.c.Do(ctx, http.MethodGet, "/reserved-ips", q, nil, &page); err != nil {
			return "", err
		}
		for _, ip := range page.IPs {
			if ip.InstanceID == in.ID && ip.Subnet == in.MainIP {
				found = true
			}
		}
		return page.Meta.Links.Next, nil
	})
	if err != nil {
		p.log.Debug("vultr: could not list reserved IPs; the address is reported as not fixed", "error", classify(err))
		return false
	}
	return found
}

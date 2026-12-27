package ovh

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Managed security groups (kind security_group, kept). Neutron security
// groups belong to the project and one region; a new group has only the
// default egress rules (all outbound, IPv4 and IPv6) and no ingress rule,
// so inbound traffic not listed is dropped (IPv4 and IPv6). Every server
// gets, at create (Nova security_groups, applied to the port Nova makes
// before the server boots):
//
//	eridian-control             tcp 22 and the node control port (7405) from the controller's egress addresses only
//	eridian-roles-<roles>       the roles' ports from anywhere (0.0.0.0/0 and ::/0):
//	                            tcp 7401 (agent peer, also lookups: cloud.PortRoles), 7402 (lookup), 7403 (edge)
//	eridian-web                 tcp 80 and 443 from anywhere, only edges that asked for it (open_web)
//
// and, while its nameserver switch is on (NameserverFirewall, the port's
// groups are updated):
//
//	eridian-dns                 udp 53 and tcp 53 from anywhere, IPv4 and IPv6
//
// The project's "default" group is never attached: OVHcloud documents it
// as open to all inbound traffic and resets it by automated tasks. Groups
// are found by name; those Eridian created carry the description prefix
// eridian-managed. Eridian adds missing rules to its own groups and keeps
// the control group's sources in step with the egress addresses; groups
// with these names made by someone else are used as they are.

// Security group names.
const (
	ControlGroup = "eridian-control"
	WebGroup     = "eridian-web"
	DNSGroup     = "eridian-dns"
	rolesPrefix  = "eridian-roles-"
)

// AnySources are the "whole internet" sources (IPv4 and IPv6).
var AnySources = []string{apiv1.AnyIPv4, apiv1.AnyIPv6}

type rolePort struct {
	role apiv1.Role
	port int
}

var rolePorts = []rolePort{{apiv1.RoleAgent, 7401}, {apiv1.RoleLookup, 7402}, {apiv1.RoleEdge, 7403}}

type sRule struct {
	ID          string `json:"id,omitempty"`
	Direction   string `json:"direction"`
	Ethertype   string `json:"ethertype"`
	Protocol    string `json:"protocol,omitempty"`
	PortMin     *int   `json:"port_range_min,omitempty"`
	PortMax     *int   `json:"port_range_max,omitempty"`
	Prefix      string `json:"remote_ip_prefix,omitempty"`
	RemoteGroup string `json:"remote_group_id,omitempty"`
	Description string `json:"description,omitempty"`
	GroupID     string `json:"security_group_id,omitempty"`
}

type sGroup struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	CreatedAt   string  `json:"created_at"`
	Rules       []sRule `json:"security_group_rules"`
}

func (g *sGroup) managed() bool { return g != nil && strings.HasPrefix(g.Description, ManagedMarker) }

// gSpec is one managed group.
type gSpec struct {
	name    string
	purpose string
	rules   []sRule
	sync    bool // keep ingress rules exactly in step (controller access)
	roles   []apiv1.Role
}

func ethertype(cidr string) string {
	if strings.Contains(cidr, ":") {
		return "IPv6"
	}
	return "IPv4"
}

func rule(proto string, port int, sources []string, why string) []sRule {
	var out []sRule
	for _, s := range sources {
		p := port
		out = append(out, sRule{Direction: "ingress", Ethertype: ethertype(s), Protocol: proto, PortMin: &p, PortMax: &p, Prefix: s, Description: why})
	}
	return out
}

// wantGroups are the managed groups a server with roles needs.
func wantGroups(roles []apiv1.Role, ctl cloud.ControlAccess, web bool) []gSpec {
	var out []gSpec
	if len(ctl.Sources) > 0 {
		g := gSpec{name: ControlGroup, purpose: apiv1.FirewallPurposeController, sync: true}
		for _, port := range ctl.Ports("linux") {
			g.rules = append(g.rules, rule("tcp", port, ctl.Sources, "Eridian controller access (SSH, node control)")...)
		}
		out = append(out, g)
	}
	portRoles := cloud.PortRoles(roles)
	var names []string
	rg := gSpec{purpose: apiv1.FirewallPurposeRole}
	for _, rp := range rolePorts {
		if slices.Contains(portRoles, rp.role) {
			names = append(names, string(rp.role))
			rg.rules = append(rg.rules, rule("tcp", rp.port, AnySources, "Eridian "+string(rp.role)+" port")...)
			rg.roles = append(rg.roles, rp.role)
		}
	}
	if len(rg.rules) > 0 {
		rg.name = rolesPrefix + strings.Join(names, "-")
		out = append(out, rg)
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		g := gSpec{name: WebGroup, purpose: apiv1.FirewallPurposeWeb, roles: []apiv1.Role{apiv1.RoleEdge}}
		g.rules = append(rule("tcp", 80, AnySources, "HTTP to Eridian edges (ACME http-01)"), rule("tcp", 443, AnySources, "HTTPS to Eridian edges")...)
		out = append(out, g)
	}
	return out
}

func dnsSpec() gSpec {
	g := gSpec{name: DNSGroup, purpose: apiv1.FirewallPurposeRole}
	g.rules = append(rule("udp", apiv1.NameserverPort, AnySources, "DNS to Eridian nameservers"),
		rule("tcp", apiv1.NameserverPort, AnySources, "DNS over TCP to Eridian nameservers")...)
	return g
}

// ruleKey is a comparable form of an ingress rule (an absent prefix is
// "any address" of the ethertype, as Neutron stores it).
func ruleKey(r sRule) string {
	pfx := r.Prefix
	if pfx == "" && r.RemoteGroup == "" {
		pfx = apiv1.AnyIPv4
		if r.Ethertype == "IPv6" {
			pfx = apiv1.AnyIPv6
		}
	}
	lo, hi := "", ""
	if r.PortMin != nil {
		lo = strconv.Itoa(*r.PortMin)
	}
	if r.PortMax != nil {
		hi = strconv.Itoa(*r.PortMax)
	}
	return strings.Join([]string{r.Direction, r.Ethertype, strings.ToLower(r.Protocol), lo, hi, pfx, r.RemoteGroup}, "|")
}

func ingress(rules []sRule) []sRule {
	var out []sRule
	for _, r := range rules {
		if r.Direction == "ingress" {
			out = append(out, r)
		}
	}
	return out
}

// groupsNamed lists the region's groups called name, Eridian's first,
// then oldest first.
func (p *Provider) groupsNamed(ctx context.Context, a *account, region, name string) ([]sGroup, error) {
	var r struct {
		Groups []sGroup `json:"security_groups"`
	}
	if err := p.do(ctx, a, svcNetwork, region, http.MethodGet, "/security-groups", url.Values{"name": {name}}, nil, &r); err != nil {
		return nil, classify(err, RoleNetworkSecurity)
	}
	out := slices.DeleteFunc(r.Groups, func(g sGroup) bool { return g.Name != name })
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].managed() != out[j].managed() {
			return out[i].managed()
		}
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (p *Provider) groupNamed(ctx context.Context, a *account, region, name string) (*sGroup, error) {
	list, err := p.groupsNamed(ctx, a, region, name)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// ensureGroup returns the ID of spec's group in region, creating it when
// missing and adding missing rules to Eridian's own group (removing
// extra ingress rules of a synced one).
func (p *Provider) ensureGroup(ctx context.Context, a *account, region string, spec gSpec) (string, error) {
	keys := make([]string, 0, len(spec.rules))
	for _, r := range spec.rules {
		keys = append(keys, ruleKey(r))
	}
	slices.Sort(keys)
	ck := "sg|" + region + "|" + spec.name + "|" + strings.Join(keys, ";")
	if id, ok := p.cachedVal(a, ck); ok {
		return id, nil
	}
	l := p.lockOf(p.groups, a.ck+"|"+region+"|"+spec.name)
	l.Lock()
	defer l.Unlock()
	cur, err := p.groupNamed(ctx, a, region, spec.name)
	if err != nil {
		return "", err
	}
	if cur == nil {
		var r struct {
			SG sGroup `json:"security_group"`
		}
		err := p.do(ctx, a, svcNetwork, region, http.MethodPost, "/security-groups", nil,
			map[string]any{"security_group": map[string]string{"name": spec.name, "description": ManagedMarker + ": " + spec.purpose + " access for Eridian servers"}}, &r)
		if err != nil {
			return "", classify(err, RoleNetworkSecurity)
		}
		p.log.Info("ovh: created security group", "group", spec.name, "region", region)
		cur = &r.SG
		cur.Description = ManagedMarker
	}
	if !cur.managed() {
		p.log.Warn("ovh: security group exists and was not created by Eridian; it is used as it is", "group", spec.name, "region", region)
		p.remember(a, ck, cur.ID)
		return cur.ID, nil
	}
	have := map[string]sRule{}
	for _, r := range ingress(cur.Rules) {
		have[ruleKey(r)] = r
	}
	want := map[string]bool{}
	for _, r := range spec.rules {
		k := ruleKey(r)
		want[k] = true
		if _, ok := have[k]; ok {
			continue
		}
		r.GroupID = cur.ID
		err := p.do(ctx, a, svcNetwork, region, http.MethodPost, "/security-group-rules", nil, map[string]any{"security_group_rule": r}, nil)
		// 409 means the rule exists already, unless it is the rule quota
		// ("Quota exceeded for resources: ['security_group_rule']", B11):
		// a group missing its rules must not be attached as if complete.
		if err != nil && (restapi.Status(err) != http.StatusConflict || isQuota(err)) {
			return "", classify(err, RoleNetworkSecurity)
		}
	}
	if spec.sync {
		for k, r := range have {
			if want[k] {
				continue
			}
			err := p.do(ctx, a, svcNetwork, region, http.MethodDelete, "/security-group-rules/"+r.ID, nil, nil, nil)
			if err != nil && restapi.Status(err) != http.StatusNotFound {
				return "", classify(err, RoleNetworkSecurity)
			}
			p.log.Info("ovh: controller access rule removed (egress addresses changed)", "group", spec.name, "region", region)
		}
	}
	p.remember(a, ck, cur.ID)
	return cur.ID, nil
}

// ensureGroups returns the IDs of the groups a new server gets.
func (p *Provider) ensureGroups(ctx context.Context, a *account, region string, roles []apiv1.Role, ctl cloud.ControlAccess, web bool) ([]string, error) {
	var ids []string
	for _, spec := range wantGroups(roles, ctl, web) {
		id, err := p.ensureGroup(ctx, a, region, spec)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// ---- firewall plan (card CS7) ----

func (spec gSpec) entries(region string, action apiv1.CloudFirewallAction, note string) []apiv1.CloudFirewallEntry {
	var out []apiv1.CloudFirewallEntry
	for _, proto := range []string{apiv1.FirewallUDP, apiv1.FirewallTCP} {
		e := apiv1.CloudFirewallEntry{Name: spec.name, Kind: apiv1.CloudFirewallSecurityGroup, Action: action, Protocol: proto,
			Roles: spec.roles, Scope: "region " + region + " (attached to each server's port)", Purpose: spec.purpose, Note: note}
		for _, r := range spec.rules {
			if r.Protocol != proto {
				continue
			}
			if r.PortMin != nil && !slices.Contains(e.Ports, *r.PortMin) {
				e.Ports = append(e.Ports, *r.PortMin)
			}
			if !slices.Contains(e.Sources, r.Prefix) {
				e.Sources = append(e.Sources, r.Prefix)
			}
		}
		if len(e.Ports) > 0 {
			out = append(out, e)
		}
	}
	return out
}

// FirewallPlan lists the security groups Create creates, updates or
// reuses for req (GET calls only; nothing changes).
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	if req.Network != "" && req.Network != Network {
		return apiv1.CloudFirewallPlan{}, invalid("network", "ovh: network %q is not offered (only %q)", req.Network, Network)
	}
	if regionKind(req.Region) == kindLocal {
		return apiv1.CloudFirewallPlan{}, cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "ovh: "+req.Region+": "+LocalZoneDetail).WithField("region"))
	}
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallKept, Entries: []apiv1.CloudFirewallEntry{}}
	specs := wantGroups(req.Roles, req.Control, req.Web)
	if why := p.groupShortfall(ctx, a, req.Region, req.Roles, req.Control, req.Web); why != "" {
		// Card B11: the same choice Create makes.
		hp := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallDeletedWithServer, HostOnly: true,
			Entries: hostEntries(req.Roles, req.Control, req.Web, req.Nameserver),
			Warning: why + ". " + HostWarning,
			Note:    "servers get the project's default security group, unchanged (Eridian never adds, changes or deletes its rules); the rules below are in each server's own firewall and go with the server"}
		hp.MarkPublic()
		return hp, nil
	}
	if req.Nameserver {
		specs = append(specs, dnsSpec())
	}
	var failed error
	for _, spec := range specs {
		action, note := apiv1.CloudFirewallCreate, ""
		cur, err := p.groupNamed(ctx, a, req.Region, spec.name)
		switch {
		case err != nil:
			action, failed = apiv1.CloudFirewallUnknown, err
		case cur == nil:
		case !cur.managed():
			action, note = apiv1.CloudFirewallReuse, "existing security group not created by Eridian is used as it is"
		case spec.sync:
			action, note = apiv1.CloudFirewallReuse, "existing security group; its rules follow the controller's egress addresses"
		default:
			action, note = apiv1.CloudFirewallReuse, "existing security group; missing rules are added"
		}
		if spec.name == DNSGroup {
			note = joinNote(note, "nameserver: attached only while the server's nameserver switch is on")
		}
		es := spec.entries(req.Region, action, note)
		if cur != nil && !cur.managed() {
			for i := range es {
				es[i].Sources = nil
				for _, r := range ingress(cur.Rules) {
					if strings.EqualFold(r.Protocol, es[i].Protocol) {
						src := r.Prefix
						if src == "" {
							src = map[string]string{"IPv6": apiv1.AnyIPv6}[r.Ethertype]
							if src == "" {
								src = apiv1.AnyIPv4
							}
						}
						if !slices.Contains(es[i].Sources, src) {
							es[i].Sources = append(es[i].Sources, src)
						}
					}
				}
			}
		}
		plan.Entries = append(plan.Entries, es...)
	}
	plan.Note = "servers are created with these security groups on their public port (never the project's default group, which OVHcloud opens to everyone); inbound traffic not listed is dropped (IPv4 and IPv6)"
	if failed != nil {
		plan.Note = joinNote(plan.Note, "could not read existing security groups ("+cloud.ErrorMessage(failed)+"); missing ones are created when the servers are")
	}
	plan.MarkPublic()
	return plan, nil
}

// ---- nameserver firewall (card D5) ----

// NameserverFirewall adds eridian-dns (udp and tcp 53 from anywhere, IPv4
// and IPv6) to the server's public ports while open, removes it
// otherwise. The address is never reported fixed: an instance's Ext-Net
// address belongs to the port Nova creates and deletes with the server
// (OpenStack), and OVHcloud documents no way to keep it; a fixed address
// needs an Additional IP or Floating IP, which Eridian does not manage.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if !serverIDRe.MatchString(srv.InstanceID) {
		return cloud.NameserverAccess{}, invalid("instance_id", "ovh: %q is not a server ID", srv.InstanceID)
	}
	s, err := p.getServer(ctx, a, srv.Region, srv.InstanceID)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if s == nil {
		return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "ovh: server %s no longer exists", srv.InstanceID))
	}
	if s.Metadata[FilterKey] == FilterHost {
		// Card B11: no provider rule to change (default group, never
		// touched); the server's own firewall follows the switch: the node
		// service writes it to a file and a root-only unit opens or closes
		// UDP/TCP 53 in nftables.
		acc := cloud.NameserverAccess{AddressLost: "replaced", Address: s.instance().Address,
			Note: "port 53 is opened and closed by the server's own firewall (nftables), which follows the switch; OVHcloud filters nothing for this server"}
		if open {
			for _, e := range cloud.NameserverEntries("eridian (nftables table inet eridian)", apiv1.CloudFirewallHost, apiv1.CloudFirewallReuse, AnySources) {
				e.Scope = "server " + s.Name + " (own firewall)"
				acc.Entries = append(acc.Entries, e)
			}
		}
		return acc, nil
	}
	spec := dnsSpec()
	var gid string
	if open {
		if gid, err = p.ensureGroup(ctx, a, srv.Region, spec); err != nil {
			return cloud.NameserverAccess{}, err
		}
	} else {
		cur, err := p.groupNamed(ctx, a, srv.Region, spec.name)
		if err != nil {
			return cloud.NameserverAccess{}, err
		}
		if cur != nil {
			gid = cur.ID
		}
	}
	if gid != "" {
		ports, err := p.serverPorts(ctx, a, srv.Region, srv.InstanceID)
		if err != nil {
			return cloud.NameserverAccess{}, err
		}
		for _, pt := range ports {
			has := slices.Contains(pt.Groups, gid)
			if has == open {
				continue
			}
			groups := slices.Clone(pt.Groups)
			if open {
				groups = append(groups, gid)
			} else {
				groups = slices.DeleteFunc(groups, func(g string) bool { return g == gid })
			}
			if len(groups) == 0 {
				continue // never leave a port without groups
			}
			if err := p.do(ctx, a, svcNetwork, srv.Region, http.MethodPut, "/ports/"+pt.ID, nil,
				map[string]any{"port": map[string]any{"security_groups": groups}}, nil); err != nil {
				return cloud.NameserverAccess{}, classify(err, RoleNetworkSecurity)
			}
			p.log.Info("ovh: nameserver security group changed", "server", s.Name, "port", pt.ID, "open", open)
		}
	}
	acc := cloud.NameserverAccess{AddressLost: "replaced"}
	if open {
		for _, e := range cloud.NameserverEntries(spec.name, apiv1.CloudFirewallSecurityGroup, apiv1.CloudFirewallReuse, AnySources) {
			e.Scope = "server " + s.Name
			acc.Entries = append(acc.Entries, e)
		}
	}
	acc.Address = s.instance().Address
	return acc, nil
}

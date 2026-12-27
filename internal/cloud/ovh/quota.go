package ovh

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Security group quotas and the host firewall fallback (card B11).
//
// OVHcloud projects can have a Neutron security_group and
// security_group_rule quota of 0 in every region (a real CA project,
// 2026-12-26/27) while Nova lets them create servers (3 instances, 6
// cores, 25 GB RAM; more in GRA11). Such a project only has the default
// group, which allows all inbound traffic and all outbound except TCP and
// UDP 25, 465 and 587: it looks like OVHcloud's anti-spam lock on new
// projects (OVHcloud documents port 25 as blocked by default on Public
// Cloud; with no room for groups the mail ports cannot be opened either).
// OVHcloud offers no firewall service for Public Cloud instance addresses
// (its docs: "OVHcloud doesn't provide a built-in firewall-as-a-service").
//
// So when a region has no room for Eridian's own groups, the server gets
// the default group unchanged (never a rule added, changed or deleted)
// and the same inbound plan in its own firewall (cloud.HostFirewall,
// nftables from the first-boot data). Eridian's own groups stay the
// preferred way whenever the quota allows. The quota is read
// (GET /v2.0/quotas/{project}/details.json, Network Operator) by the
// firewall plan (estimate and review) and again by Create, so the plan
// shown is the plan used.

// QuotaHelp is what raises a security group quota on OVHcloud.
const QuotaHelp = "OVHcloud support (or the AI Assistant in the OVHcloud Control Panel) can raise security_group and security_group_rule for a region; the Increase your quotas upgrade under Public Cloud > Project Management > Quotas does not include security groups"

// Server metadata marking a server created with the default group and
// the host firewall.
const (
	FilterKey  = "eridian-filter"
	FilterHost = "host"
)

// HostWarning says plainly why the host firewall is weaker.
const HostWarning = "OVHcloud filters nothing for these servers: the project has no room for Eridian's security groups " +
	"(security_group quota full, often 0 on new OVHcloud projects), so they get the project's default group, which allows all inbound traffic, " +
	"and Eridian puts the same rules in the server's own firewall (nftables, loaded from the first-boot data and on every boot). " +
	"This is weaker than a provider firewall: traffic reaches the server before it is filtered, anyone with root on the server can turn it off, " +
	"and at first boot nothing filters between the network coming up and the rules loading (only SSH listens then: key-only, no password, " +
	"no key installed yet). A server whose rules do not load powers off and is deleted. " + QuotaHelp + "; then Eridian uses its own groups for new servers."

type quotaUse struct {
	Limit    int `json:"limit"`
	Used     int `json:"used"`
	Reserved int `json:"reserved"`
}

// free is the room left (MaxInt when unlimited, limit -1).
func (q quotaUse) free() int {
	if q.Limit < 0 {
		return math.MaxInt
	}
	return max(0, q.Limit-q.Used-q.Reserved)
}

type netQuota struct {
	Groups quotaUse `json:"security_group"`
	Rules  quotaUse `json:"security_group_rule"`
}

// netQuota reads the region's Neutron quota details of the project.
func (p *Provider) netQuota(ctx context.Context, a *account, region string) (netQuota, error) {
	var r struct {
		Quota netQuota `json:"quota"`
	}
	err := p.do(ctx, a, svcNetwork, region, http.MethodGet, "/quotas/"+a.sec.ProjectID+"/details.json", nil, nil, &r)
	return r.Quota, err
}

// rulesPerNewGroup: a new group gets Neutron's two default egress rules
// plus at least two ingress rules (control: 22 and 7405 per egress source;
// roles: the role port for IPv4 and IPv6).
const rulesPerNewGroup = 4

// groupShortfall is why region has no room for a new server's security
// groups ("" when it has room or the quota cannot be read: then Eridian's
// groups are used and a refused create says so). The server needs the
// groups wantGroups names for its roles (eridian-control, the exact
// eridian-roles-* group, eridian-web for edges that asked); existing ones
// need no room, missing ones need a group and their rules plus Neutron's
// two default egress rules.
func (p *Provider) groupShortfall(ctx context.Context, a *account, region string, roles []apiv1.Role, ctl cloud.ControlAccess, web bool) string {
	q, err := p.netQuota(ctx, a, region)
	if err != nil {
		return ""
	}
	var list struct {
		Groups []sGroup `json:"security_groups"`
	}
	if err := p.do(ctx, a, svcNetwork, region, http.MethodGet, "/security-groups", nil, nil, &list); err != nil {
		return ""
	}
	need, rules := 0, 0
	for _, spec := range wantGroups(roles, ctl, web) {
		if !slices.ContainsFunc(list.Groups, func(g sGroup) bool { return g.Name == spec.name }) {
			need++
			rules += len(spec.rules) + 2
		}
	}
	if need == 0 || (q.Groups.free() >= need && q.Rules.free() >= rules) {
		return ""
	}
	return fmt.Sprintf("no room for Eridian's security groups in %s (security_group limit %d, used %d; security_group_rule limit %d, used %d; a new server needs %d more group(s) and about %d rule(s))",
		region, q.Groups.Limit, q.Groups.Used+q.Groups.Reserved, q.Rules.Limit, q.Rules.Used+q.Rules.Reserved, need, rules)
}

// quotaSummary names the regions without room for Eridian's groups, with
// the quota OVHcloud reports, for the credential check.
func (p *Provider) quotaSummary(ctx context.Context, a *account, regions []string) string {
	var full, unknown, limits []string
	checked := 0
	for _, r := range regions {
		if regionKind(r) == kindLocal {
			continue
		}
		checked++
		q, err := p.netQuota(ctx, a, r)
		if err != nil {
			unknown = append(unknown, r)
			continue
		}
		if q.Groups.free() < 1 || q.Rules.free() < rulesPerNewGroup {
			full = append(full, r)
			limits = append(limits, fmt.Sprintf("%s security_group %d/%d, security_group_rule %d/%d", r,
				q.Groups.Used+q.Groups.Reserved, q.Groups.Limit, q.Rules.Used+q.Rules.Reserved, q.Rules.Limit))
		}
	}
	msg := fmt.Sprintf("security group quota (used/limit): no room in %d of %d regions", len(full), checked)
	if len(limits) > 0 {
		msg += " (" + strings.Join(limits, "; ") + ")"
	}
	if len(unknown) > 0 {
		msg += "; not readable in " + strings.Join(unknown, ", ")
	}
	if len(full) > 0 {
		msg += "; servers there get the project's default group unchanged and Eridian's rules in their own firewall (weaker: see the estimate); " + QuotaHelp
	}
	return msg
}

var quotaResourcesRe = regexp.MustCompile(`resources:\s*\[([^\]]*)\]`)

// quotaResources are the resource names of a Neutron "Quota exceeded for
// resources: ['security_group']." message.
func quotaResources(msg string) []string {
	m := quotaResourcesRe.FindStringSubmatch(msg)
	if m == nil {
		return nil
	}
	var out []string
	for _, f := range strings.Split(m[1], ",") {
		if f = strings.Trim(strings.TrimSpace(f), `'"`); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// quotaHint is classify's hint for a reached quota.
func quotaHint(msg string) string {
	for _, r := range quotaResources(msg) {
		if r == "security_group" || r == "security_group_rule" {
			return "the project's " + r + " quota is reached in this region; " + QuotaHelp
		}
	}
	return "a project quota is reached (instances, cores, RAM or ports); raise it in the OVHcloud Control Panel (Public Cloud > Project Management > Quotas)"
}

// isQuota reports whether err is a reached quota.
func isQuota(err error) bool {
	e, ok := restapi.AsError(err)
	return ok && strings.Contains(strings.ToLower(e.Message), "quota")
}

// hostPlan is the host firewall with the same inbound plan as
// wantGroups: controller access (SSH, control port) from the egress
// addresses, the role ports and (edges that asked) 80/443 from anywhere.
func hostPlan(roles []apiv1.Role, ctl cloud.ControlAccess, web bool) cloud.HostFirewall {
	h := cloud.HostFirewall{ControlPorts: ctl.Ports("linux"), ControlSources: slices.Clone(ctl.Sources)}
	portRoles := cloud.PortRoles(roles)
	for _, rp := range rolePorts {
		if slices.Contains(portRoles, rp.role) {
			h.PublicTCP = append(h.PublicTCP, rp.port)
		}
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		h.PublicTCP = append(h.PublicTCP, 80, 443)
	}
	return h
}

// HostScope is the scope of host firewall entries.
const HostScope = "each server's own firewall (nftables); OVHcloud filters nothing (default security group, unchanged)"

// hostEntries are the firewall plan entries of the host firewall.
func hostEntries(roles []apiv1.Role, ctl cloud.ControlAccess, web, nameserver bool) []apiv1.CloudFirewallEntry {
	const name = "eridian (nftables table inet eridian)"
	h := hostPlan(roles, ctl, web)
	out := []apiv1.CloudFirewallEntry{{Name: name, Kind: apiv1.CloudFirewallHost, Action: apiv1.CloudFirewallCreate, Protocol: apiv1.FirewallTCP,
		Ports: h.ControlPorts, Sources: h.ControlSources, Scope: HostScope, Purpose: apiv1.FirewallPurposeController,
		Note: "loaded from the first-boot data before the controller connects; every other inbound packet is dropped (IPv4 and IPv6)"}}
	portRoles := cloud.PortRoles(roles)
	var rp []int
	var rr []apiv1.Role
	for _, x := range rolePorts {
		if slices.Contains(portRoles, x.role) {
			rp, rr = append(rp, x.port), append(rr, x.role)
		}
	}
	if len(rp) > 0 {
		out = append(out, apiv1.CloudFirewallEntry{Name: name, Kind: apiv1.CloudFirewallHost, Action: apiv1.CloudFirewallCreate, Protocol: apiv1.FirewallTCP,
			Ports: rp, Sources: AnySources, Roles: rr, Scope: HostScope, Purpose: apiv1.FirewallPurposeRole})
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		out = append(out, apiv1.CloudFirewallEntry{Name: name, Kind: apiv1.CloudFirewallHost, Action: apiv1.CloudFirewallCreate, Protocol: apiv1.FirewallTCP,
			Ports: []int{80, 443}, Sources: AnySources, Roles: []apiv1.Role{apiv1.RoleEdge}, Scope: HostScope, Purpose: apiv1.FirewallPurposeWeb})
	}
	if nameserver {
		for _, proto := range []string{apiv1.FirewallUDP, apiv1.FirewallTCP} {
			out = append(out, apiv1.CloudFirewallEntry{Name: name, Kind: apiv1.CloudFirewallHost, Action: apiv1.CloudFirewallCreate, Protocol: proto,
				Ports: []int{apiv1.NameserverPort}, Sources: AnySources, Scope: HostScope, Purpose: apiv1.FirewallPurposeRole,
				Note: "nameserver: open only while the server's nameserver switch is on (the node service writes the switch to a file; a root-only unit opens or closes port 53)"})
		}
	}
	return out
}

package gcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Managed inbound firewall (card CS4). Every instance gets the network tag
// eridian-node plus one tag per role, and the subnetwork's network gets one
// ingress rule per role port, targeting that role's tag:
//
//	eridian-peer-<network>    tcp:7401 -> eridian-agent  (agent.listen, mutual TLS)
//	eridian-lookup-<network>  tcp:7402 -> eridian-lookup (lookup.listen)
//	eridian-edge-<network>    tcp:7403 -> eridian-edge   (edge.listen)
//
// (docs/operator-guide.md "Ports"). Rules have fixed names, so they are
// created once per network and reused; an existing rule with that name is
// used as it is. Eridian only ever creates role rules: it never changes or
// deletes them, so rules operators add (narrower sources) are left alone.
//
// Card PD2 adds two rules:
//
//	eridian-control-<network> tcp:22,5986,7405 from the controller's egress addresses -> eridian-control
//	eridian-web-<network>     tcp:80,443 from anywhere -> eridian-web (edges that asked for it)
//
// The control rule follows the egress addresses: when Eridian created it
// and its sources differ, they are updated (firewalls.update). Networks of
// another project (Shared VPC) are skipped: their firewall belongs to the
// host project's administrators.

// NodeTag is the network tag every Eridian instance carries; ControlTag
// lets the controller in; WebTag opens 80/443.
const (
	NodeTag    = "eridian-node"
	ControlTag = "eridian-control"
	WebTag     = "eridian-web"
)

// firewallMarker starts the description of rules Eridian created.
const firewallMarker = "Managed by Eridian"

// rolePort is one role's inbound port.
type rolePort struct {
	role apiv1.Role
	tag  string // target network tag
	rule string // rule name part
	port int
}

var rolePorts = []rolePort{
	{apiv1.RoleAgent, "eridian-agent", "peer", 7401},
	{apiv1.RoleLookup, "eridian-lookup", "lookup", 7402},
	{apiv1.RoleEdge, "eridian-edge", "edge", 7403},
}

// portsFor returns the role ports of roles, in rolePorts order (a lookup
// without the agent role also gets the peer port, cloud.PortRoles).
func portsFor(roles []apiv1.Role) []rolePort {
	if len(roles) > 0 {
		roles = cloud.PortRoles(roles)
	}
	var out []rolePort
	for _, rp := range rolePorts {
		for _, r := range roles {
			if r == rp.role {
				out = append(out, rp)
				break
			}
		}
	}
	return out
}

// networkTags are an instance's tags: eridian-node plus one per role.
func networkTags(roles []apiv1.Role) []string {
	tags := []string{NodeTag}
	for _, rp := range portsFor(roles) {
		tags = append(tags, rp.tag)
	}
	return tags
}

// firewallName is the fixed rule name for a network and role port; long
// network names are shortened with a hash so the name stays within 63
// characters.
func firewallName(network, rule string) string {
	n := "eridian-" + rule + "-" + network
	if len(n) <= 63 && nameRe.MatchString(n) {
		return n
	}
	h := sha256.Sum256([]byte(network))
	return strings.TrimRight(n[:min(len(n), 50)], "-") + "-" + hex.EncodeToString(h[:6])
}

type firewallAllowed struct {
	IPProtocol string   `json:"IPProtocol"`
	Ports      []string `json:"ports"`
}

// firewallBody is a Compute Engine firewall rule.
type firewallBody struct {
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	Network      string            `json:"network"`
	Direction    string            `json:"direction"`
	Priority     int               `json:"priority"`
	SourceRanges []string          `json:"sourceRanges"`
	TargetTags   []string          `json:"targetTags"`
	Allowed      []firewallAllowed `json:"allowed"`
	Disabled     bool              `json:"disabled,omitempty"`
}

// subnetNetwork returns the network URL of a subnetwork.
func (p *Provider) subnetNetwork(ctx context.Context, a *account, region, subnet string) (string, error) {
	var s struct {
		Network string `json:"network"`
	}
	err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/regions/"+region+"/subnetworks/"+subnet, nil, nil, &s)
	if statusOf(err) == 404 {
		return "", invalid("network", "gcp: subnetwork %s does not exist in %s", subnet, region)
	}
	if err != nil {
		return "", classify(err)
	}
	if s.Network == "" {
		return "", invalid("network", "gcp: subnetwork %s in %s has no network", subnet, region)
	}
	return s.Network, nil
}

// networkProject returns the project and name of a network URL
// (".../projects/P/global/networks/N").
func networkProject(u string) (project, name string) {
	i := strings.Index(u, "projects/")
	if i < 0 {
		return "", lastSegment(u)
	}
	p, rest, _ := strings.Cut(u[i+len("projects/"):], "/")
	return p, lastSegment(rest)
}

// wantRule is one managed rule.
type wantRule struct {
	body    firewallBody
	rule    string // name part (peer, lookup, edge, control, web)
	sync    bool   // keep sources and ports in step (controller access)
	purpose string
	roles   []apiv1.Role
	ports   []int
}

// wantRules are the managed rules servers with roles need on network.
func wantRules(project, network string, roles []apiv1.Role, ctl cloud.ControlAccess, web bool) []wantRule {
	var out []wantRule
	for _, rp := range portsFor(roles) {
		out = append(out, wantRule{body: ruleBody(project, network, firewallName(network, rp.rule), rp), rule: rp.rule, purpose: apiv1.FirewallPurposeRole,
			roles: cloud.EntryRoles(roles, rp.role), ports: []int{rp.port}})
	}
	if len(ctl.Sources) > 0 {
		ports := []int{cloud.SSHPort, cloud.WinRMPort, ctl.Ports("")[1]}
		out = append(out, wantRule{body: firewallBody{Name: firewallName(network, "control"), Network: "projects/" + project + "/global/networks/" + network,
			Description: firewallMarker + ": the Eridian controller's SSH/WinRM and node control listener access, from its egress addresses only",
			Direction:   "INGRESS", Priority: 1000, SourceRanges: slices.Clone(ctl.Sources), TargetTags: []string{ControlTag},
			Allowed: []firewallAllowed{{IPProtocol: "tcp", Ports: portStrings(ports)}}}, rule: "control", sync: true, purpose: apiv1.FirewallPurposeController, ports: ports})
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		out = append(out, wantRule{body: firewallBody{Name: firewallName(network, "web"), Network: "projects/" + project + "/global/networks/" + network,
			Description: firewallMarker + ": HTTP and HTTPS to Eridian edges (ACME http-01 and serving)",
			Direction:   "INGRESS", Priority: 1000, SourceRanges: []string{"0.0.0.0/0"}, TargetTags: []string{WebTag},
			Allowed: []firewallAllowed{{IPProtocol: "tcp", Ports: []string{"80", "443"}}}}, rule: "web", purpose: apiv1.FirewallPurposeWeb,
			roles: []apiv1.Role{apiv1.RoleEdge}, ports: []int{80, 443}})
	}
	return out
}

func portStrings(ports []int) []string {
	out := make([]string, len(ports))
	for i, p := range ports {
		out[i] = strconv.Itoa(p)
	}
	return out
}

// outOfStep reports whether a synced rule's current sources or ports
// differ from want (only rules Eridian created are changed).
func outOfStep(cur, want firewallBody) bool {
	if !strings.HasPrefix(cur.Description, firewallMarker) {
		return false
	}
	a, b := slices.Clone(cur.SourceRanges), slices.Clone(want.SourceRanges)
	slices.Sort(a)
	slices.Sort(b)
	if !slices.Equal(a, b) {
		return true
	}
	var have []string
	for _, al := range cur.Allowed {
		have = append(have, al.Ports...)
	}
	return !slices.Equal(have, want.Allowed[0].Ports)
}

// ensureFirewall makes sure the subnetwork's network has the managed rules
// the roles, the controller's access and web need, creating missing ones
// and bringing the controller access rule's sources in step. Role rules
// found are reused untouched. Results are remembered for CatalogTTL so a
// batch of servers checks each rule once.
func (p *Provider) ensureFirewall(ctx context.Context, a *account, region, subnet string, roles []apiv1.Role, ctl cloud.ControlAccess, web bool) error {
	if len(ctl.Sources) == 0 {
		return cloud.Permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "gcp: the controller's egress address is required to open SSH/WinRM to it"))
	}
	netURL, err := p.subnetNetwork(ctx, a, region, subnet)
	if err != nil {
		return err
	}
	proj, network := networkProject(netURL)
	if proj != "" && proj != a.project {
		p.log.Info("gcp: Shared VPC network; firewall rules are left to the host project", "network", netURL)
		return nil
	}
	for _, w := range wantRules(a.project, network, roles, ctl, web) {
		name := w.body.Name
		key := a.ck + "|" + name + "|" + strings.Join(w.body.SourceRanges, ",")
		p.mu.Lock()
		until, ok := p.firewalls[key]
		p.mu.Unlock()
		if ok && p.opts.Now().Before(until) {
			continue
		}
		var cur firewallBody
		err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/global/firewalls/"+name, nil, nil, &cur)
		switch {
		case err == nil && w.sync && outOfStep(cur, w.body):
			var op operation
			patch := map[string]any{"sourceRanges": w.body.SourceRanges, "allowed": w.body.Allowed}
			if err := p.c.do(ctx, a, "compute", http.MethodPatch, "projects/"+a.project+"/global/firewalls/"+name, nil, patch, &op); err != nil {
				return classify(err)
			}
			p.log.Info("gcp: controller access rule follows the egress addresses", "rule", name, "sources", w.body.SourceRanges)
		case err == nil:
			if cur.Disabled || !strings.HasPrefix(cur.Description, firewallMarker) {
				p.log.Warn("gcp: firewall rule exists and is used as it is", "rule", name, "disabled", cur.Disabled)
			}
		case statusOf(err) == 404:
			var op operation
			err = p.c.do(ctx, a, "compute", http.MethodPost, "projects/"+a.project+"/global/firewalls", nil, w.body, &op)
			if err != nil && reasonOf(err) != "alreadyExists" && reasonOf(err) != "RESOURCE_ALREADY_EXISTS" && statusOf(err) != 409 {
				return classify(err)
			}
			if err == nil {
				p.log.Info("gcp: created firewall rule", "rule", name, "network", network, "ports", w.ports)
			}
		default:
			return classify(err)
		}
		p.mu.Lock()
		p.firewalls[key] = p.opts.Now().Add(p.opts.CatalogTTL)
		p.mu.Unlock()
	}
	return nil
}

// ruleBody is the managed rule ensureFirewall creates for one role port.
func ruleBody(project, network, name string, rp rolePort) firewallBody {
	return firewallBody{Name: name, Network: "projects/" + project + "/global/networks/" + network,
		Description: firewallMarker + ": inbound " + rp.rule + " traffic (tcp " + strconv.Itoa(rp.port) + ") to Eridian " + string(rp.role) + " nodes",
		Direction:   "INGRESS", Priority: 1000, SourceRanges: []string{"0.0.0.0/0"}, TargetTags: []string{rp.tag},
		Allowed: []firewallAllowed{{IPProtocol: "tcp", Ports: []string{strconv.Itoa(rp.port)}}}}
}

// ---- firewall plan (card CS7) ----

var _ cloud.FirewallPlanner = (*Provider)(nil)

// FirewallPlan lists the rules ensureFirewall creates, updates or reuses
// for req (GET calls only; nothing changes and nothing is remembered). A
// Shared VPC network gets no rules: the plan is empty with a note.
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	netRegion, subnet, ok := parseNetworkID(req.Network)
	if !zoneRe.MatchString(req.Region) {
		return apiv1.CloudFirewallPlan{}, invalid("region", "gcp: %q is not a zone", req.Region)
	}
	if !ok || netRegion != zoneRegion(req.Region) {
		return apiv1.CloudFirewallPlan{}, invalid("network", "gcp: %q is not a subnetwork in %s", req.Network, zoneRegion(req.Region))
	}
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallKept, Entries: []apiv1.CloudFirewallEntry{}}
	entry := func(w wantRule) apiv1.CloudFirewallEntry {
		return apiv1.CloudFirewallEntry{Name: w.body.Name, Kind: apiv1.CloudFirewallRule, Action: apiv1.CloudFirewallCreate, Protocol: "tcp",
			Ports: w.ports, Sources: w.body.SourceRanges, Roles: w.roles, Targets: w.body.TargetTags, Purpose: w.purpose}
	}
	netURL, err := p.subnetNetwork(ctx, a, netRegion, subnet)
	if err != nil {
		// The rules' names need the network: without it they are listed
		// by pattern.
		for _, w := range wantRules(a.project, "<network>", req.Roles, req.Control, req.Web) {
			e := entry(w)
			e.Name, e.Action = "eridian-"+w.rule+"-<network>", apiv1.CloudFirewallUnknown
			plan.Entries = append(plan.Entries, e)
		}
		if req.Nameserver {
			for _, e := range p.patternNameserver() {
				plan.Entries = append(plan.Entries, e)
			}
		}
		plan.Note = "could not look up the subnetwork's network (" + cloud.ErrorMessage(err) + "); missing rules are created when the servers are"
		plan.MarkPublic()
		return plan, nil
	}
	proj, network := networkProject(netURL)
	ports := portsFor(req.Roles)
	if proj != "" && proj != a.project {
		plan.Note = "Shared VPC network " + network + " of project " + proj + ": Eridian creates no firewall rules there; ask the host project's administrators to allow TCP " + portList(ports) + " to the servers (network tags " + tagList(ports) + ") and TCP 22/5986 and " + strconv.Itoa(req.Control.Ports("")[1]) + " from the controller (tag " + ControlTag + ")"
		if req.Nameserver {
			plan.Note += ", and udp:53 and tcp:53 from 0.0.0.0/0 to nameservers (tag " + DNSTag + ")"
		}
		return plan, nil
	}
	var failed error
	for _, w := range wantRules(a.project, network, req.Roles, req.Control, req.Web) {
		e := entry(w)
		e.Scope = "network " + network
		var cur firewallBody
		err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/global/firewalls/"+w.body.Name, nil, nil, &cur)
		switch {
		case err == nil && w.sync && outOfStep(cur, w.body):
			e.Note = "updates the existing rule to the controller's egress addresses (was " + strings.Join(cur.SourceRanges, ", ") + ")"
		case err == nil:
			e.Action = apiv1.CloudFirewallReuse
			e.Sources, e.Targets = cur.SourceRanges, cur.TargetTags
			switch {
			case cur.Disabled:
				e.Note = "existing rule is disabled and used as it is: the port stays closed until it is enabled"
			case !strings.HasPrefix(cur.Description, firewallMarker):
				e.Note = "existing rule not created by Eridian is used as it is"
			default:
				e.Note = "existing rule is used as it is"
			}
		case statusOf(err) == 404:
		default:
			e.Action, failed = apiv1.CloudFirewallUnknown, err
		}
		plan.Entries = append(plan.Entries, e)
	}
	if req.Nameserver {
		plan.Entries = append(plan.Entries, p.nameserverPlan(ctx, a, network)...)
	}
	if failed != nil {
		plan.Note = "could not read existing firewall rules (" + cloud.ErrorMessage(classify(failed)) + "); missing rules are created when the servers are"
	}
	plan.MarkPublic()
	return plan, nil
}

func portList(ports []rolePort) string {
	out := ""
	for i, rp := range ports {
		if i > 0 {
			out += ", "
		}
		out += strconv.Itoa(rp.port)
	}
	return out
}

func tagList(ports []rolePort) string {
	out := ""
	for i, rp := range ports {
		if i > 0 {
			out += ", "
		}
		out += rp.tag
	}
	return out
}

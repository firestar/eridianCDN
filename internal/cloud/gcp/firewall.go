package gcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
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
// used as it is. Eridian only ever creates rules: it never changes or
// deletes a rule, so rules operators add (forwarding 80/443, narrower
// sources) are left alone. Networks of another project (Shared VPC) are
// skipped: their firewall belongs to the host project's administrators.

// NodeTag is the network tag every Eridian instance carries.
const NodeTag = "eridian-node"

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

// portsFor returns the role ports of roles, in rolePorts order.
func portsFor(roles []apiv1.Role) []rolePort {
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

// ensureFirewall makes sure the subnetwork's network has the managed rule
// of each role port the roles need, creating missing ones. Rules found are
// reused untouched. Results are remembered for CatalogTTL so a batch of
// servers checks each rule once.
func (p *Provider) ensureFirewall(ctx context.Context, a *account, region, subnet string, roles []apiv1.Role) error {
	ports := portsFor(roles)
	if len(ports) == 0 {
		return nil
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
	for _, rp := range ports {
		name := firewallName(network, rp.rule)
		key := a.ck + "|" + name
		p.mu.Lock()
		until, ok := p.firewalls[key]
		p.mu.Unlock()
		if ok && p.opts.Now().Before(until) {
			continue
		}
		var cur firewallBody
		err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/global/firewalls/"+name, nil, nil, &cur)
		switch {
		case err == nil:
			if cur.Disabled || !strings.HasPrefix(cur.Description, firewallMarker) {
				p.log.Warn("gcp: firewall rule exists and is used as it is", "rule", name, "disabled", cur.Disabled)
			}
		case statusOf(err) == 404:
			body := ruleBody(a.project, network, name, rp)
			var op operation
			err = p.c.do(ctx, a, "compute", http.MethodPost, "projects/"+a.project+"/global/firewalls", nil, body, &op)
			if err != nil && reasonOf(err) != "alreadyExists" && reasonOf(err) != "RESOURCE_ALREADY_EXISTS" && statusOf(err) != 409 {
				return classify(err)
			}
			if err == nil {
				p.log.Info("gcp: created firewall rule", "rule", name, "network", network, "port", rp.port)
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

// FirewallPlan lists the rules ensureFirewall creates or reuses for req
// (GET calls only; nothing changes and nothing is remembered). A Shared
// VPC network gets no rules: the plan is empty with a note.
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
	ports := portsFor(req.Roles)
	if len(ports) == 0 {
		return plan, nil
	}
	netURL, err := p.subnetNetwork(ctx, a, netRegion, subnet)
	if err != nil {
		// The rules' names need the network: without it they are listed
		// by pattern.
		for _, rp := range ports {
			plan.Entries = append(plan.Entries, apiv1.CloudFirewallEntry{Name: "eridian-" + rp.rule + "-<network>", Kind: apiv1.CloudFirewallRule,
				Action: apiv1.CloudFirewallUnknown, Protocol: "tcp", Ports: []int{rp.port}, Sources: []string{apiv1.AnyIPv4},
				Roles: []apiv1.Role{rp.role}, Targets: []string{rp.tag}})
		}
		plan.Note = "could not look up the subnetwork's network (" + cloud.ErrorMessage(err) + "); missing rules are created when the servers are"
		plan.MarkPublic()
		return plan, nil
	}
	proj, network := networkProject(netURL)
	if proj != "" && proj != a.project {
		plan.Note = "Shared VPC network " + network + " of project " + proj + ": Eridian creates no firewall rules there; ask the host project's administrators to allow TCP " + portList(ports) + " to the servers (network tags " + tagList(ports) + ")"
		return plan, nil
	}
	var failed error
	for _, rp := range ports {
		name := firewallName(network, rp.rule)
		want := ruleBody(a.project, network, name, rp)
		e := apiv1.CloudFirewallEntry{Name: name, Kind: apiv1.CloudFirewallRule, Action: apiv1.CloudFirewallCreate, Protocol: "tcp",
			Ports: []int{rp.port}, Sources: want.SourceRanges, Roles: []apiv1.Role{rp.role}, Scope: "network " + network, Targets: want.TargetTags}
		var cur firewallBody
		err := p.c.do(ctx, a, "compute", http.MethodGet, "projects/"+a.project+"/global/firewalls/"+name, nil, nil, &cur)
		switch {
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

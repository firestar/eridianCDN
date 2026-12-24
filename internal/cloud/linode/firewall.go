package linode

import (
	"context"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Inbound firewall. A Linode has at most one enabled Cloud Firewall ("A
// service can have one assigned firewall enabled at a time", Create a
// firewall), so each server gets its own firewall, labelled
// FirewallLabel(token), inbound policy DROP, outbound ACCEPT, with these
// rules (IPv4 and IPv6 sources in each):
//
//	eridian-control  TCP 22, 7405 from the controller's egress addresses only
//	eridian-peer     TCP 7401 from anywhere (agent; a lookup without the agent role too)
//	eridian-lookup   TCP 7402 from anywhere (lookup)
//	eridian-edge     TCP 7403 from anywhere (edge)
//	eridian-web      TCP 80, 443 from anywhere (edges that asked for open_web)
//	eridian-dns-udp  UDP 53 from anywhere \ only while the server's
//	eridian-dns-tcp  TCP 53 from anywhere / nameserver switch is on
//
// The firewall is created before the server and attached by the create
// request itself; it is deleted with the server (lifetime
// deleted_with_server). Limits from the API reference: 25 rules per
// firewall, 255 addresses per rule (larger egress lists are split into
// eridian-control-2 …), labels 3-32 characters and unique.

// Firewall rule labels.
const (
	RuleControl = "eridian-control"
	RuleWeb     = "eridian-web"
	RuleDNSUDP  = "eridian-dns-udp"
	RuleDNSTCP  = "eridian-dns-tcp"
)

// MaxRuleAddresses is the documented address limit of one rule.
const MaxRuleAddresses = 255

type rolePort struct {
	role apiv1.Role
	rule string
	port int
}

var rolePorts = []rolePort{
	{apiv1.RoleAgent, "eridian-peer", 7401},
	{apiv1.RoleLookup, "eridian-lookup", 7402},
	{apiv1.RoleEdge, "eridian-edge", 7403},
}

func portsFor(roles []apiv1.Role) []rolePort {
	roles = cloud.PortRoles(roles)
	var out []rolePort
	for _, rp := range rolePorts {
		if slices.Contains(roles, rp.role) {
			out = append(out, rp)
		}
	}
	return out
}

type fwAddresses struct {
	IPv4 []string `json:"ipv4,omitempty"`
	IPv6 []string `json:"ipv6,omitempty"`
}

type fwRule struct {
	Label       string      `json:"label"`
	Action      string      `json:"action"`
	Protocol    string      `json:"protocol"`
	Ports       string      `json:"ports,omitempty"`
	Addresses   fwAddresses `json:"addresses"`
	Description string      `json:"description,omitempty"`
}

type fwRules struct {
	InboundPolicy  string   `json:"inbound_policy"`
	OutboundPolicy string   `json:"outbound_policy"`
	Inbound        []fwRule `json:"inbound"`
	Outbound       []fwRule `json:"outbound"`
}

type firewall struct {
	ID     int      `json:"id"`
	Label  string   `json:"label"`
	Status string   `json:"status"`
	Tags   []string `json:"tags"`
	Rules  fwRules  `json:"rules"`
}

var anywhere = fwAddresses{IPv4: []string{apiv1.AnyIPv4}, IPv6: []string{apiv1.AnyIPv6}}

// splitSources sorts CIDRs (or bare addresses) into IPv4 and IPv6.
func splitSources(sources []string) (v4, v6 []string) {
	for _, s := range sources {
		s = strings.TrimSpace(s)
		if !strings.Contains(s, "/") {
			if ip := net.ParseIP(s); ip != nil {
				if ip.To4() != nil {
					s += "/32"
				} else {
					s += "/128"
				}
			}
		}
		ip, _, err := net.ParseCIDR(s)
		switch {
		case err != nil:
			continue
		case ip.To4() != nil:
			v4 = append(v4, s)
		default:
			v6 = append(v6, s)
		}
	}
	return v4, v6
}

func ports(ps []int) string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = strconv.Itoa(p)
	}
	return strings.Join(out, ", ")
}

// controlRules open SSH and the control listener to the egress addresses.
func controlRules(ctl cloud.ControlAccess) []fwRule {
	v4, v6 := splitSources(ctl.Sources)
	all := append(append([]string(nil), v4...), v6...)
	var out []fwRule
	for i := 0; i < len(all); i += MaxRuleAddresses {
		chunk := all[i:min(i+MaxRuleAddresses, len(all))]
		a4, a6 := splitSources(chunk)
		label := RuleControl
		if i > 0 {
			label += "-" + strconv.Itoa(i/MaxRuleAddresses+1)
		}
		out = append(out, fwRule{Label: label, Action: "ACCEPT", Protocol: "TCP", Ports: ports(ctl.Ports("linux")),
			Addresses: fwAddresses{IPv4: a4, IPv6: a6}, Description: "Eridian controller: SSH and node control listener"})
	}
	return out
}

func dnsRules() []fwRule {
	return []fwRule{
		{Label: RuleDNSUDP, Action: "ACCEPT", Protocol: "UDP", Ports: "53", Addresses: anywhere, Description: "Eridian nameserver (UDP 53)"},
		{Label: RuleDNSTCP, Action: "ACCEPT", Protocol: "TCP", Ports: "53", Addresses: anywhere, Description: "Eridian nameserver (TCP 53)"},
	}
}

func isDNS(r fwRule) bool { return r.Label == RuleDNSUDP || r.Label == RuleDNSTCP }

// wantRules are a server's inbound rules (without port 53 unless dns).
func wantRules(roles []apiv1.Role, ctl cloud.ControlAccess, web, dns bool) fwRules {
	in := controlRules(ctl)
	for _, rp := range portsFor(roles) {
		in = append(in, fwRule{Label: rp.rule, Action: "ACCEPT", Protocol: "TCP", Ports: strconv.Itoa(rp.port), Addresses: anywhere,
			Description: "Eridian " + string(rp.role) + " port"})
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		in = append(in, fwRule{Label: RuleWeb, Action: "ACCEPT", Protocol: "TCP", Ports: "80, 443", Addresses: anywhere,
			Description: "Eridian edge: HTTP and HTTPS"})
	}
	if dns {
		in = append(in, dnsRules()...)
	}
	return fwRules{InboundPolicy: "DROP", OutboundPolicy: "ACCEPT", Inbound: in, Outbound: []fwRule{}}
}

func sameRules(a, b fwRules) bool {
	if a.InboundPolicy != b.InboundPolicy || a.OutboundPolicy != b.OutboundPolicy || len(a.Inbound) != len(b.Inbound) || len(a.Outbound) != len(b.Outbound) {
		return false
	}
	eq := func(x, y fwRule) bool {
		n := func(s []string) []string { c := slices.Clone(s); slices.Sort(c); return c }
		return x.Label == y.Label && x.Action == y.Action && strings.EqualFold(x.Protocol, y.Protocol) &&
			strings.ReplaceAll(x.Ports, " ", "") == strings.ReplaceAll(y.Ports, " ", "") &&
			slices.Equal(n(x.Addresses.IPv4), n(y.Addresses.IPv4)) && slices.Equal(n(x.Addresses.IPv6), n(y.Addresses.IPv6))
	}
	for i := range a.Inbound {
		if !eq(a.Inbound[i], b.Inbound[i]) {
			return false
		}
	}
	return true
}

// findFirewall looks a firewall up by label, then (when id > 0) by the
// server tag; nil when none.
func findFirewall(ctx context.Context, c *restapi.Client, label string, id int) (*firewall, error) {
	if label != "" {
		fws, err := list[firewall](withFilter(ctx, map[string]any{"label": label}), c, "/networking/firewalls")
		if err != nil {
			return nil, classify(err)
		}
		for i := range fws {
			if fws[i].Label == label {
				return &fws[i], nil
			}
		}
	}
	if id > 0 {
		tag := linodeTag(id)
		fws, err := list[firewall](withFilter(ctx, map[string]any{"tags": tag}), c, "/networking/firewalls")
		if err != nil {
			return nil, classify(err)
		}
		for i := range fws {
			if slices.Contains(fws[i].Tags, tag) {
				return &fws[i], nil
			}
		}
	}
	return nil, nil
}

// ensureFirewall makes sure token's firewall exists, is enabled and has
// the rules (keeping port 53 as it is: the nameserver sync owns it).
func (p *Provider) ensureFirewall(ctx context.Context, c *restapi.Client, token string, rules fwRules) (*firewall, error) {
	label := FirewallLabel(token)
	fw, err := findFirewall(ctx, c, label, 0)
	if err != nil {
		return nil, err
	}
	if fw == nil {
		var made firewall
		body := map[string]any{"label": label, "rules": rules, "tags": []string{"eridian", TokenTag(token)}}
		err := c.Do(ctx, http.MethodPost, "/networking/firewalls", nil, body, &made)
		if err == nil {
			p.log.Info("linode: created firewall", "firewall", label, "id", made.ID)
			return &made, nil
		}
		// A lost answer or a concurrent create: labels are unique, so look
		// again before failing.
		if fw, ferr := findFirewall(ctx, c, label, 0); ferr == nil && fw != nil {
			return p.syncFirewall(ctx, c, fw, rules)
		}
		return nil, classify(err)
	}
	return p.syncFirewall(ctx, c, fw, rules)
}

func (p *Provider) syncFirewall(ctx context.Context, c *restapi.Client, fw *firewall, rules fwRules) (*firewall, error) {
	if slices.ContainsFunc(fw.Rules.Inbound, isDNS) && !slices.ContainsFunc(rules.Inbound, isDNS) {
		rules.Inbound = append(rules.Inbound, dnsRules()...)
	}
	if !sameRules(fw.Rules, rules) {
		if err := c.Do(ctx, http.MethodPut, "/networking/firewalls/"+itoa(fw.ID)+"/rules", nil, rules, nil); err != nil {
			return nil, classify(err)
		}
		fw.Rules = rules
		p.log.Info("linode: firewall rules brought in step", "firewall", fw.Label)
	}
	if fw.Status == "disabled" {
		if err := c.Do(ctx, http.MethodPut, "/networking/firewalls/"+itoa(fw.ID), nil, map[string]any{"status": "enabled"}, nil); err != nil {
			return nil, classify(err)
		}
		fw.Status = "enabled"
	}
	return fw, nil
}

// linkFirewall tags fw with the server it belongs to, so Delete and the
// nameserver sync find it from the server ID alone.
func (p *Provider) linkFirewall(ctx context.Context, c *restapi.Client, fw *firewall, id int) error {
	tag := linodeTag(id)
	if slices.Contains(fw.Tags, tag) {
		return nil
	}
	tags := append(slices.Clone(fw.Tags), tag)
	if err := c.Do(ctx, http.MethodPut, "/networking/firewalls/"+itoa(fw.ID), nil, map[string]any{"tags": tags}, nil); err != nil {
		return classify(err)
	}
	fw.Tags = tags
	return nil
}

// ---- firewall plan (card CS7) ----

// FirewallPlan implements cloud.FirewallPlanner. It calls nothing: every
// server gets a new firewall of its own, so every entry is a create.
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	if _, err := p.account(cred); err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	if req.OS == "windows" {
		return apiv1.CloudFirewallPlan{}, invalid("image", "Akamai Linode servers are Linux only")
	}
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallDeletedWithServer, Entries: []apiv1.CloudFirewallEntry{},
		Note: "each server gets its own Cloud Firewall (a Linode can have only one), inbound policy DROP for IPv4 and IPv6, attached when the server is created and deleted with it"}
	const name = "eridian-<server>"
	entry := func(r fwRule, purpose string, roles []apiv1.Role, ps []int) apiv1.CloudFirewallEntry {
		return apiv1.CloudFirewallEntry{Name: name, Kind: apiv1.CloudFirewallObject, Rule: r.Label, Action: apiv1.CloudFirewallCreate,
			Protocol: strings.ToLower(r.Protocol), Ports: ps, Sources: append(slices.Clone(r.Addresses.IPv4), r.Addresses.IPv6...),
			Roles: roles, Scope: "per server", Purpose: purpose}
	}
	if len(req.Control.Sources) > 0 {
		for _, r := range controlRules(req.Control) {
			plan.Entries = append(plan.Entries, entry(r, apiv1.FirewallPurposeController, nil, req.Control.Ports("linux")))
		}
	}
	for _, rp := range portsFor(req.Roles) {
		r := fwRule{Label: rp.rule, Protocol: "TCP", Addresses: anywhere}
		plan.Entries = append(plan.Entries, entry(r, apiv1.FirewallPurposeRole, cloud.EntryRoles(req.Roles, rp.role), []int{rp.port}))
	}
	if req.Web && slices.Contains(req.Roles, apiv1.RoleEdge) {
		r := fwRule{Label: RuleWeb, Protocol: "TCP", Addresses: anywhere}
		plan.Entries = append(plan.Entries, entry(r, apiv1.FirewallPurposeWeb, []apiv1.Role{apiv1.RoleEdge}, []int{80, 443}))
	}
	if req.Nameserver {
		plan.Entries = append(plan.Entries, nsEntries(name, apiv1.CloudFirewallCreate)...)
	}
	plan.MarkPublic()
	return plan, nil
}

func nsEntries(name string, action apiv1.CloudFirewallAction) []apiv1.CloudFirewallEntry {
	es := cloud.NameserverEntries(name, apiv1.CloudFirewallObject, action, []string{apiv1.AnyIPv4, apiv1.AnyIPv6})
	for i := range es {
		es[i].Rule, es[i].Scope = "eridian-dns-"+es[i].Protocol, "per server"
	}
	return es
}

// ---- nameserver firewall (card D5) ----

// NameserverFirewall implements cloud.NameserverFirewall: it adds or
// removes the eridian-dns-udp/tcp rules of the server's own firewall and
// reports the public IPv4 address. The address is fixed only when it is a
// reserved IP (the API reference: "a reserved IP is a persistent, static
// address that remains assigned to your account even if the associated
// resource is deleted"); the address a Linode gets at creation is
// ephemeral, documented as kept by nothing beyond the Linode itself.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	id, err := parseID(srv.InstanceID)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	c, err := p.client(a)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	label := ""
	if srv.Token != "" {
		label = FirewallLabel(srv.Token)
	}
	fw, err := findFirewall(ctx, c, label, id)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if fw == nil {
		return cloud.NameserverAccess{}, apiv1.Errorf(apiv1.CodeNotFound, "linode: the firewall Eridian created for server %s (Linode %d) is missing", srv.Name, id)
	}
	rules := fw.Rules
	rules.Inbound = slices.DeleteFunc(slices.Clone(rules.Inbound), isDNS)
	if open {
		rules.Inbound = append(rules.Inbound, dnsRules()...)
	}
	if rules.Outbound == nil {
		rules.Outbound = []fwRule{}
	}
	if !sameRules(fw.Rules, rules) {
		if err := c.Do(ctx, http.MethodPut, "/networking/firewalls/"+itoa(fw.ID)+"/rules", nil, rules, nil); err != nil {
			return cloud.NameserverAccess{}, classify(err)
		}
	}
	acc := cloud.NameserverAccess{AddressLost: "replaced"}
	var ips struct {
		IPv4 struct {
			Public []struct {
				Address  string `json:"address"`
				Reserved bool   `json:"reserved"`
			} `json:"public"`
		} `json:"ipv4"`
	}
	if err := c.Do(ctx, http.MethodGet, "/linode/instances/"+itoa(id)+"/ips", nil, nil, &ips); err != nil {
		return cloud.NameserverAccess{}, classify(err)
	}
	if len(ips.IPv4.Public) > 0 {
		acc.Address, acc.AddressFixed = ips.IPv4.Public[0].Address, ips.IPv4.Public[0].Reserved
	}
	if open {
		acc.Entries = nsEntries(fw.Label, apiv1.CloudFirewallReuse)
	}
	return acc, nil
}

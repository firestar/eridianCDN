package digitalocean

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
	"eridian/internal/cloud/restapi"
)

// Managed cloud firewalls (contract v49 kind cloud_firewall, lifetime kept).
// DigitalOcean cloud firewalls block every packet no rule allows, inbound
// and outbound, and a Droplet's firewalls add up. Each firewall is bound to
// one tag (at most 5 tags and 50 rules per firewall; tags are not limited
// to 10 Droplets the way droplet_ids are):
//
//	eridian-control  tag eridian-node    tcp 22 and the control port from the controller's egress addresses;
//	                                     outbound tcp, udp, icmp to anywhere (nodes dial peers and origins)
//	eridian-peer     tag eridian-agent   tcp 7401 from anywhere (IPv4 and IPv6)
//	eridian-lookup   tag eridian-lookup  tcp 7402 from anywhere
//	eridian-edge     tag eridian-edge    tcp 7403 from anywhere
//	eridian-web      tag eridian-web     tcp 80, 443 from anywhere (edges that asked for it)
//	eridian-dns      tag eridian-dns     udp 53, tcp 53 from anywhere (nameserver switch on)
//
// Order in Create: the tags, then the firewalls bound to them, then the
// Droplet carrying the tags in its create request. A Droplet therefore
// never exists without the tag its firewalls are bound to. What
// DigitalOcean does not document is how fast a firewall reaches a new
// Droplet: its create request applies tags "after it is created" and a
// firewall lists pending_changes while it updates Droplets. Until then the
// Droplet has no root password (the no-password SSH key), the bootstrap
// user accepts only the controller's key from its egress addresses, and no
// Eridian listener runs. Only a real account can measure that window
// (docs/evidence/b2-digitalocean).
//
// Firewalls are found by name (GET /v2/firewalls). The controller access
// firewall follows the egress addresses and control port (PUT); role, web
// and DNS firewalls found are used as they are, so rules an operator
// narrowed stay narrowed. They are kept when servers are deleted.

// rolePort is one role's inbound port.
type rolePort struct {
	role apiv1.Role
	tag  string
	name string
	port int
}

var rolePorts = []rolePort{
	{apiv1.RoleAgent, "eridian-agent", "eridian-peer", 7401},
	{apiv1.RoleLookup, "eridian-lookup", "eridian-lookup", 7402},
	{apiv1.RoleEdge, "eridian-edge", "eridian-edge", 7403},
}

// Firewall names.
const (
	ControlFirewall = "eridian-control"
	WebFirewall     = "eridian-web"
	DNSFirewall     = "eridian-dns"
)

var anywhere = []string{apiv1.AnyIPv4, apiv1.AnyIPv6}

// portsFor are the role ports of roles (cloud.PortRoles: a lookup without
// the agent role also gets the peer port).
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

// dropletTags are the firewall tags of a server with roles.
func dropletTags(roles []apiv1.Role, web bool) []string {
	tags := []string{NodeTag}
	for _, rp := range portsFor(roles) {
		tags = append(tags, rp.tag)
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		tags = append(tags, WebTag)
	}
	return tags
}

type fwTarget struct {
	Addresses []string `json:"addresses,omitempty"`
	Tags      []string `json:"tags,omitempty"`
}

type fwRule struct {
	Protocol     string    `json:"protocol"`
	Ports        string    `json:"ports"`
	Sources      *fwTarget `json:"sources,omitempty"`
	Destinations *fwTarget `json:"destinations,omitempty"`
}

type doFirewall struct {
	ID       string   `json:"id,omitempty"`
	Name     string   `json:"name"`
	Status   string   `json:"status,omitempty"`
	Inbound  []fwRule `json:"inbound_rules"`
	Outbound []fwRule `json:"outbound_rules"`
	Tags     []string `json:"tags"`
}

// want is one managed firewall.
type want struct {
	fw      doFirewall
	sync    bool // keep inbound rules in step (controller access)
	purpose string
	roles   []apiv1.Role
	ports   []int
	proto   []string // protocols of the inbound rules, in plan order
	sources []string
}

func inbound(proto string, port int, sources []string) fwRule {
	return fwRule{Protocol: proto, Ports: strconv.Itoa(port), Sources: &fwTarget{Addresses: slices.Clone(sources)}}
}

// outboundAll lets nodes reach peers, origins, package mirrors and DNS:
// without an outbound rule a cloud firewall drops every outgoing packet.
func outboundAll() []fwRule {
	return []fwRule{
		{Protocol: "tcp", Ports: "0", Destinations: &fwTarget{Addresses: slices.Clone(anywhere)}},
		{Protocol: "udp", Ports: "0", Destinations: &fwTarget{Addresses: slices.Clone(anywhere)}},
		{Protocol: "icmp", Ports: "0", Destinations: &fwTarget{Addresses: slices.Clone(anywhere)}},
	}
}

func controlPort(ctl cloud.ControlAccess) int { return ctl.Ports("linux")[1] }

// wants are the firewalls servers with roles need.
func wants(roles []apiv1.Role, ctl cloud.ControlAccess, web bool) []want {
	port := controlPort(ctl)
	out := []want{{fw: doFirewall{Name: ControlFirewall, Tags: []string{NodeTag},
		Inbound:  []fwRule{inbound("tcp", cloud.SSHPort, ctl.Sources), inbound("tcp", port, ctl.Sources)},
		Outbound: outboundAll()}, sync: true, purpose: apiv1.FirewallPurposeController,
		ports: []int{cloud.SSHPort, port}, proto: []string{apiv1.FirewallTCP}, sources: slices.Clone(ctl.Sources)}}
	for _, rp := range portsFor(roles) {
		out = append(out, want{fw: doFirewall{Name: rp.name, Tags: []string{rp.tag}, Inbound: []fwRule{inbound("tcp", rp.port, anywhere)}},
			purpose: apiv1.FirewallPurposeRole, roles: cloud.EntryRoles(roles, rp.role), ports: []int{rp.port},
			proto: []string{apiv1.FirewallTCP}, sources: anywhere})
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		out = append(out, want{fw: doFirewall{Name: WebFirewall, Tags: []string{WebTag},
			Inbound: []fwRule{inbound("tcp", 80, anywhere), inbound("tcp", 443, anywhere)}},
			purpose: apiv1.FirewallPurposeWeb, roles: []apiv1.Role{apiv1.RoleEdge}, ports: []int{80, 443},
			proto: []string{apiv1.FirewallTCP}, sources: anywhere})
	}
	return out
}

func dnsWant() want {
	return want{fw: doFirewall{Name: DNSFirewall, Tags: []string{DNSTag},
		Inbound: []fwRule{inbound("udp", apiv1.NameserverPort, anywhere), inbound("tcp", apiv1.NameserverPort, anywhere)}},
		purpose: apiv1.FirewallPurposeRole, ports: []int{apiv1.NameserverPort}, proto: []string{apiv1.FirewallUDP, apiv1.FirewallTCP},
		sources: anywhere}
}

// listFirewalls returns the team's firewalls by name (the first of a name).
func (p *Provider) listFirewalls(ctx context.Context, a *account) (map[string]doFirewall, error) {
	type page struct {
		Firewalls []doFirewall `json:"firewalls"`
		Links     links        `json:"links"`
	}
	out := map[string]doFirewall{}
	err := list(ctx, a, "/firewalls", nil, func(r *page) *links { return &r.Links }, func(r *page) {
		for _, f := range r.Firewalls {
			if _, dup := out[f.Name]; !dup {
				out[f.Name] = f
			}
		}
	})
	return out, err
}

// inboundKey is a comparable form of inbound rules.
func inboundKey(rules []fwRule) string {
	var parts []string
	for _, r := range rules {
		var src []string
		if r.Sources != nil {
			src = slices.Clone(r.Sources.Addresses)
			slices.Sort(src)
		}
		parts = append(parts, r.Protocol+"/"+r.Ports+"<"+strings.Join(src, ","))
	}
	slices.Sort(parts)
	return strings.Join(parts, ";")
}

func outOfStep(cur, w doFirewall) bool {
	return inboundKey(cur.Inbound) != inboundKey(w.Inbound) || !slices.Contains(cur.Tags, w.Tags[0])
}

// ensureTags creates tags (POST /v2/tags answers the tag whether it is new
// or not).
func (p *Provider) ensureTags(ctx context.Context, a *account, tags ...string) error {
	for _, t := range tags {
		key := a.ck + "|tag|" + t
		if p.remembered(key) {
			continue
		}
		if err := a.c.Do(ctx, http.MethodPost, "/tags", nil, map[string]string{"name": t}, nil); err != nil {
			return classify(err)
		}
		p.remember(key)
	}
	return nil
}

func (p *Provider) remembered(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.firewalls[key]
	return ok && p.opts.Now().Before(until)
}

func (p *Provider) remember(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.firewalls[key] = p.opts.Now().Add(p.opts.FirewallTTL)
}

func wantKey(a *account, w want) string {
	h := sha256.Sum256([]byte(inboundKey(w.fw.Inbound)))
	return a.ck + "|fw|" + w.fw.Name + "|" + hex.EncodeToString(h[:8])
}

// ensureFirewalls makes sure every firewall in ws exists with its tag; the
// controller access firewall's inbound rules follow the wanted ones. Checks
// are remembered for FirewallTTL so a batch of servers looks once.
func (p *Provider) ensureFirewalls(ctx context.Context, a *account, ws []want) error {
	p.setup.Lock()
	defer p.setup.Unlock()
	var todo []want
	for _, w := range ws {
		if !p.remembered(wantKey(a, w)) {
			todo = append(todo, w)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	for _, w := range todo {
		if err := p.ensureTags(ctx, a, w.fw.Tags...); err != nil {
			return err
		}
	}
	have, err := p.listFirewalls(ctx, a)
	if err != nil {
		return classify(err)
	}
	for _, w := range todo {
		cur, ok := have[w.fw.Name]
		switch {
		case !ok:
			// POST is not retried by restapi on a lost answer: a retry of
			// the whole call lists again and finds the firewall.
			if err := a.c.Do(ctx, http.MethodPost, "/firewalls", nil, w.fw, nil); err != nil {
				return classify(err)
			}
			p.log.Info("digitalocean: created firewall", "firewall", w.fw.Name, "tag", w.fw.Tags[0], "ports", w.ports)
		case w.sync && outOfStep(cur, w.fw):
			up := w.fw
			up.Tags = mergeTags(cur.Tags, w.fw.Tags)
			if len(cur.Outbound) > 0 {
				up.Outbound = cur.Outbound
			}
			if err := a.c.Do(ctx, http.MethodPut, "/firewalls/"+cur.ID, nil, up, nil); err != nil {
				return classify(err)
			}
			p.log.Info("digitalocean: controller access firewall follows the egress addresses", "firewall", w.fw.Name, "sources", w.sources)
		case !slices.Contains(cur.Tags, w.fw.Tags[0]):
			p.log.Warn("digitalocean: firewall exists without its tag and is used as it is", "firewall", w.fw.Name, "tag", w.fw.Tags[0])
		}
		p.remember(wantKey(a, w))
	}
	return nil
}

func mergeTags(cur, add []string) []string {
	out := slices.Clone(cur)
	for _, t := range add {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// ---- firewall plan (CS7) ----

func entries(w want, action apiv1.CloudFirewallAction) []apiv1.CloudFirewallEntry {
	var out []apiv1.CloudFirewallEntry
	for _, proto := range w.proto {
		out = append(out, apiv1.CloudFirewallEntry{Name: w.fw.Name, Kind: apiv1.CloudFirewallObject, Action: action, Protocol: proto,
			Ports: slices.Clone(w.ports), Sources: slices.Clone(w.sources), Roles: w.roles, Purpose: w.purpose,
			Scope: "every region (team firewall)", Targets: []string{"tag " + w.fw.Tags[0]}})
	}
	return out
}

func currentSources(f doFirewall) []string {
	var out []string
	for _, r := range f.Inbound {
		if r.Sources != nil {
			for _, s := range r.Sources.Addresses {
				if !slices.Contains(out, s) {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// FirewallPlan lists the firewalls Create makes or reuses (GET only).
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	if req.OS == "windows" {
		return apiv1.CloudFirewallPlan{}, cloud.Permanent(apiv1.NewError(apiv1.CodeInvalidArgument, "digitalocean: Droplets run Linux only").WithField("image"))
	}
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallKept, Entries: []apiv1.CloudFirewallEntry{},
		Note: "DigitalOcean cloud firewalls bound to tags; eridian-control also allows all outbound traffic (a cloud firewall blocks what no rule allows)"}
	ws := wants(req.Roles, req.Control, req.Web)
	if req.Nameserver {
		ws = append(ws, dnsWant())
	}
	have, err := p.listFirewalls(ctx, a)
	if err != nil {
		for _, w := range ws {
			plan.Entries = append(plan.Entries, entries(w, apiv1.CloudFirewallUnknown)...)
		}
		plan.Note += "; could not list firewalls (" + cloud.ErrorMessage(classify(err)) + "): missing ones are created with the servers"
		plan.MarkPublic()
		return plan, nil
	}
	for _, w := range ws {
		cur, ok := have[w.fw.Name]
		switch {
		case !ok:
			plan.Entries = append(plan.Entries, entries(w, apiv1.CloudFirewallCreate)...)
		case w.sync && outOfStep(cur, w.fw):
			es := entries(w, apiv1.CloudFirewallCreate)
			for i := range es {
				es[i].Note = "updates the existing firewall to the controller's egress addresses (was " + strings.Join(currentSources(cur), ", ") + ")"
			}
			plan.Entries = append(plan.Entries, es...)
		default:
			es := entries(w, apiv1.CloudFirewallReuse)
			for i := range es {
				es[i].Sources, es[i].Note = currentSources(cur), "existing firewall is used as it is"
				if !slices.Contains(cur.Tags, w.fw.Tags[0]) {
					es[i].Note = "existing firewall is not bound to tag " + w.fw.Tags[0] + ": it reaches no new server until the tag is added"
				}
			}
			plan.Entries = append(plan.Entries, es...)
		}
	}
	plan.MarkPublic()
	return plan, nil
}

// ---- nameserver firewall (card D5) ----

// NameserverFirewall opens UDP and TCP 53 on one Droplet by adding the
// eridian-dns tag (its firewall is made first) or closes it by removing the
// tag. Tagging needs droplet:update (optional scope). The address is fixed
// only when a reserved IP is assigned to the Droplet (reserved_ip:read,
// optional): DigitalOcean documents that "Droplets do not have a dedicated
// IP address"; the reserved IP is the static one.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if !idRe.MatchString(srv.InstanceID) {
		return cloud.NameserverAccess{}, invalid("instance_id", "digitalocean: %q is not a Droplet ID", srv.InstanceID)
	}
	d, err := p.droplet(ctx, a, srv.InstanceID)
	if err != nil {
		return cloud.NameserverAccess{}, classify(err)
	}
	if d == nil {
		return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "digitalocean: Droplet %s no longer exists", srv.InstanceID))
	}
	w := dnsWant()
	tagged := slices.Contains(d.Tags, DNSTag)
	res := map[string]any{"resources": []map[string]string{{"resource_id": srv.InstanceID, "resource_type": "droplet"}}}
	switch {
	case open:
		if err := p.ensureFirewalls(ctx, a, []want{w}); err != nil {
			return cloud.NameserverAccess{}, err
		}
		if !tagged {
			if err := a.c.Do(ctx, http.MethodPost, "/tags/"+DNSTag+"/resources", nil, res, nil); err != nil {
				return cloud.NameserverAccess{}, classify(err)
			}
		}
	case tagged:
		err := a.c.Do(ctx, http.MethodDelete, "/tags/"+DNSTag+"/resources", nil, res, nil)
		if err != nil && restapi.Status(err) != http.StatusNotFound {
			return cloud.NameserverAccess{}, classify(err)
		}
	}
	acc := cloud.NameserverAccess{Address: d.publicV4(), AddressLost: "stopped or replaced"}
	if open {
		acc.Entries = entries(w, apiv1.CloudFirewallReuse)
	}
	type page struct {
		ReservedIPs []struct {
			IP      string `json:"ip"`
			Droplet *struct {
				ID int `json:"id"`
			} `json:"droplet"`
		} `json:"reserved_ips"`
		Links links `json:"links"`
	}
	fixed := ""
	err = list(ctx, a, "/reserved_ips", nil, func(r *page) *links { return &r.Links }, func(r *page) {
		for _, rip := range r.ReservedIPs {
			if rip.Droplet != nil && strconv.Itoa(rip.Droplet.ID) == srv.InstanceID && fixed == "" {
				fixed = rip.IP
			}
		}
	})
	switch {
	case restapi.Status(err) == http.StatusForbidden:
		acc.Note = "the token lacks reserved_ip:read: whether a reserved IP is assigned is not known"
	case err != nil:
		acc.Note = "could not list reserved IPs: " + cloud.ErrorMessage(classify(err))
	case fixed != "":
		acc.Address, acc.AddressFixed, acc.AddressLost = fixed, true, ""
	}
	return acc, nil
}

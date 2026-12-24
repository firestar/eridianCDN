package hetzner

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
	"eridian/internal/cloud/restapi"
)

// Managed firewalls (kind cloud_firewall, kept). Hetzner Cloud firewalls
// are project objects applied to servers' public interfaces; a firewall
// without an inbound rule drops all inbound traffic (IPv4 and IPv6), and
// rules take IPv4 and IPv6 CIDRs. Every server gets, at create:
//
//	eridian-control             tcp 22 and the node control port (7405) from the controller's egress addresses only
//	eridian-roles-<roles>       the roles' ports from anywhere, IPv4 and IPv6:
//	                            tcp 7401 (agent peer, also lookups: cloud.PortRoles), 7402 (lookup), 7403 (edge)
//	eridian-web                 tcp 80 and 443 from anywhere, only edges that asked for it (open_web)
//
// and, while its nameserver switch is on (NameserverFirewall):
//
//	eridian-dns                 udp 53 and tcp 53 from anywhere, IPv4 and IPv6
//
// Firewalls have fixed names, carry the labels eridian-managed=true and
// eridian-firewall=<purpose>, are created on first use and kept when
// servers are deleted. Eridian changes only the control firewall's rules,
// and only on firewalls it created (labelled), to follow the egress
// addresses; firewalls with these names created by someone else are used
// as they are. A server holds at most four of them.

// Firewall names.
const (
	ControlFirewall = "eridian-control"
	WebFirewall     = "eridian-web"
	DNSFirewall     = "eridian-dns"
	rolesPrefix     = "eridian-roles-"
)

// AnySources are the "whole internet" sources (IPv4 and IPv6).
var AnySources = []string{apiv1.AnyIPv4, apiv1.AnyIPv6}

type rolePort struct {
	role apiv1.Role
	port int
}

var rolePorts = []rolePort{{apiv1.RoleAgent, 7401}, {apiv1.RoleLookup, 7402}, {apiv1.RoleEdge, 7403}}

type hRule struct {
	Description string   `json:"description,omitempty"`
	Direction   string   `json:"direction"`
	Protocol    string   `json:"protocol"`
	Port        string   `json:"port,omitempty"`
	SourceIPs   []string `json:"source_ips"`
}

type hFirewall struct {
	ID        int64             `json:"id"`
	Name      string            `json:"name"`
	Labels    map[string]string `json:"labels"`
	Rules     []hRule           `json:"rules"`
	AppliedTo []struct {
		Type   string `json:"type"`
		Server *struct {
			ID int64 `json:"id"`
		} `json:"server"`
	} `json:"applied_to"`
}

// fwSpec is one managed firewall.
type fwSpec struct {
	name    string
	purpose string
	rules   []hRule
	sync    bool // keep rules in step (controller access)
	roles   []apiv1.Role
}

func rule(proto string, port int, sources []string, why string) hRule {
	return hRule{Description: why, Direction: "in", Protocol: proto, Port: strconv.Itoa(port), SourceIPs: slices.Clone(sources)}
}

// wantFirewalls are the managed firewalls a server with roles needs.
func wantFirewalls(roles []apiv1.Role, ctl cloud.ControlAccess, web bool) []fwSpec {
	var out []fwSpec
	if len(ctl.Sources) > 0 {
		ports := ctl.Ports("linux")
		f := fwSpec{name: ControlFirewall, purpose: apiv1.FirewallPurposeController, sync: true}
		for _, port := range ports {
			f.rules = append(f.rules, rule("tcp", port, ctl.Sources, "Eridian controller access (SSH, node control)"))
		}
		out = append(out, f)
	}
	portRoles := cloud.PortRoles(roles)
	var names []string
	rf := fwSpec{purpose: apiv1.FirewallPurposeRole}
	for _, rp := range rolePorts {
		if slices.Contains(portRoles, rp.role) {
			names = append(names, string(rp.role))
			rf.rules = append(rf.rules, rule("tcp", rp.port, AnySources, "Eridian "+string(rp.role)+" port"))
			rf.roles = append(rf.roles, rp.role)
		}
	}
	if len(rf.rules) > 0 {
		rf.name = rolesPrefix + strings.Join(names, "-")
		out = append(out, rf)
	}
	if web && slices.Contains(roles, apiv1.RoleEdge) {
		out = append(out, fwSpec{name: WebFirewall, purpose: apiv1.FirewallPurposeWeb, roles: []apiv1.Role{apiv1.RoleEdge},
			rules: []hRule{rule("tcp", 80, AnySources, "HTTP to Eridian edges (ACME http-01)"), rule("tcp", 443, AnySources, "HTTPS to Eridian edges")}})
	}
	return out
}

func dnsSpec() fwSpec {
	return fwSpec{name: DNSFirewall, purpose: apiv1.FirewallPurposeRole,
		rules: []hRule{rule("udp", apiv1.NameserverPort, AnySources, "DNS to Eridian nameservers"),
			rule("tcp", apiv1.NameserverPort, AnySources, "DNS over TCP to Eridian nameservers")}}
}

func (p *Provider) firewallNamed(ctx context.Context, a *account, name string) (*hFirewall, error) {
	var r struct {
		Firewalls []hFirewall `json:"firewalls"`
	}
	if err := a.c.Do(ctx, http.MethodGet, "/firewalls", url.Values{"name": {name}}, nil, &r); err != nil {
		return nil, classify(err)
	}
	for i := range r.Firewalls {
		if r.Firewalls[i].Name == name {
			return &r.Firewalls[i], nil
		}
	}
	return nil, nil
}

// rulesKey is a comparable form of rules (order-insensitive sources).
func rulesKey(rules []hRule) string {
	var parts []string
	for _, r := range rules {
		src := slices.Clone(r.SourceIPs)
		slices.Sort(src)
		parts = append(parts, r.Direction+"/"+r.Protocol+"/"+r.Port+"/"+strings.Join(src, ","))
	}
	slices.Sort(parts)
	return strings.Join(parts, ";")
}

func managed(f *hFirewall) bool { return f != nil && f.Labels[ManagedLabel] == "true" }

// ensureFirewall returns the ID of spec's firewall, creating it when
// missing and bringing a synced firewall's rules in step.
func (p *Provider) ensureFirewall(ctx context.Context, a *account, spec fwSpec) (int64, error) {
	key := "fw|" + spec.name + "|" + rulesKey(spec.rules)
	if id, ok := p.cached(a, key); ok {
		return id, nil
	}
	cur, err := p.firewallNamed(ctx, a, spec.name)
	if err != nil {
		return 0, err
	}
	if cur == nil {
		var r struct {
			Firewall hFirewall `json:"firewall"`
		}
		labels := map[string]string{ManagedLabel: "true", PurposeLabel: spec.purpose}
		err = a.c.Do(ctx, http.MethodPost, "/firewalls", nil, map[string]any{"name": spec.name, "labels": labels, "rules": spec.rules}, &r)
		if hcode(err) == "uniqueness_error" || restapi.Status(err) == http.StatusConflict { // created concurrently
			if cur, err = p.firewallNamed(ctx, a, spec.name); err != nil {
				return 0, err
			}
			if cur == nil {
				return 0, apiv1.NewError(apiv1.CodeUnavailable, "hetzner: firewall "+spec.name+" exists but is not listed yet; retrying")
			}
		} else if err != nil {
			return 0, classify(err)
		} else {
			p.log.Info("hetzner: created firewall", "firewall", spec.name, "rules", len(spec.rules))
			p.remember(a, key, r.Firewall.ID)
			return r.Firewall.ID, nil
		}
	}
	switch {
	case spec.sync && managed(cur) && rulesKey(cur.Rules) != rulesKey(spec.rules):
		var r struct {
			Actions []hAction `json:"actions"`
		}
		if err := a.c.Do(ctx, http.MethodPost, "/firewalls/"+strconv.FormatInt(cur.ID, 10)+"/actions/set_rules", nil,
			map[string]any{"rules": spec.rules}, &r); err != nil {
			return 0, classify(err)
		}
		for _, act := range r.Actions {
			if err := p.waitAction(ctx, a, act); err != nil {
				if _, running := err.(actionRunning); !running {
					return 0, err
				}
			}
		}
		p.log.Info("hetzner: controller access firewall follows the egress addresses", "firewall", spec.name)
	case !managed(cur):
		p.log.Warn("hetzner: firewall exists and was not created by Eridian; it is used as it is", "firewall", spec.name)
	}
	p.remember(a, key, cur.ID)
	return cur.ID, nil
}

// ensureFirewalls returns the IDs of the firewalls a new server gets.
func (p *Provider) ensureFirewalls(ctx context.Context, a *account, roles []apiv1.Role, ctl cloud.ControlAccess, web bool) ([]int64, error) {
	var ids []int64
	for _, spec := range wantFirewalls(roles, ctl, web) {
		id, err := p.ensureFirewall(ctx, a, spec)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// ---- firewall plan (card CS7) ----

// entries turns a spec into plan entries, one per protocol.
func (spec fwSpec) entries(action apiv1.CloudFirewallAction, note string) []apiv1.CloudFirewallEntry {
	var out []apiv1.CloudFirewallEntry
	for _, proto := range []string{apiv1.FirewallUDP, apiv1.FirewallTCP} {
		e := apiv1.CloudFirewallEntry{Name: spec.name, Kind: apiv1.CloudFirewallObject, Action: action, Protocol: proto,
			Roles: spec.roles, Scope: "project (applied per server)", Purpose: spec.purpose, Note: note}
		for _, r := range spec.rules {
			if r.Protocol != proto {
				continue
			}
			port, _ := strconv.Atoi(r.Port)
			e.Ports = append(e.Ports, port)
			for _, s := range r.SourceIPs {
				if !slices.Contains(e.Sources, s) {
					e.Sources = append(e.Sources, s)
				}
			}
		}
		if len(e.Ports) > 0 {
			out = append(out, e)
		}
	}
	return out
}

// FirewallPlan lists the firewalls Create creates, updates or reuses for
// req (GET calls only; nothing changes).
func (p *Provider) FirewallPlan(ctx context.Context, cred cloud.Credential, req cloud.FirewallRequest) (apiv1.CloudFirewallPlan, error) {
	a, err := p.account(cred)
	if err != nil {
		return apiv1.CloudFirewallPlan{}, err
	}
	if req.Network != "" && req.Network != Network {
		return apiv1.CloudFirewallPlan{}, invalid("network", "hetzner: network %q is not offered (only %q)", req.Network, Network)
	}
	plan := apiv1.CloudFirewallPlan{Lifetime: apiv1.FirewallKept, Entries: []apiv1.CloudFirewallEntry{}}
	specs := wantFirewalls(req.Roles, req.Control, req.Web)
	if req.Nameserver {
		specs = append(specs, dnsSpec())
	}
	var failed error
	for _, spec := range specs {
		action, note := apiv1.CloudFirewallCreate, ""
		cur, err := p.firewallNamed(ctx, a, spec.name)
		switch {
		case err != nil:
			action, failed = apiv1.CloudFirewallUnknown, err
		case cur == nil:
		case spec.sync && managed(cur) && rulesKey(cur.Rules) != rulesKey(spec.rules):
			action, note = apiv1.CloudFirewallReuse, "updates the existing firewall's rules to the controller's egress addresses"
		case !managed(cur):
			action, note = apiv1.CloudFirewallReuse, "existing firewall not created by Eridian is used as it is"
		default:
			action, note = apiv1.CloudFirewallReuse, "existing firewall is used as it is"
		}
		if spec.name == DNSFirewall {
			note = joinNote(note, "nameserver: applied only while the server's nameserver switch is on")
		}
		es := spec.entries(action, note)
		if cur != nil && action == apiv1.CloudFirewallReuse && !(spec.sync && managed(cur)) {
			// A reused firewall lists its current sources.
			for i := range es {
				es[i].Sources = nil
				for _, r := range cur.Rules {
					if r.Direction == "in" && r.Protocol == es[i].Protocol {
						for _, s := range r.SourceIPs {
							if !slices.Contains(es[i].Sources, s) {
								es[i].Sources = append(es[i].Sources, s)
							}
						}
					}
				}
			}
		}
		plan.Entries = append(plan.Entries, es...)
	}
	plan.Note = "servers are created powered off with these firewalls and powered on only once Hetzner reports every firewall applied; inbound traffic not listed is dropped (IPv4 and IPv6)"
	if failed != nil {
		plan.Note = joinNote(plan.Note, "could not read existing firewalls ("+cloud.ErrorMessage(failed)+"); missing ones are created when the servers are")
	}
	plan.MarkPublic()
	return plan, nil
}

// ---- nameserver firewall (card D5) ----

// NameserverFirewall applies eridian-dns (udp and tcp 53 from anywhere,
// IPv4 and IPv6) to the server while open, removes it otherwise. The
// address is fixed only when the server's primary IPv4 has auto_delete
// off: the spec documents that a primary IP stays assigned until it is
// unassigned (only possible while the server is off) and that auto_delete
// deletes it with the server; auto-created primary IPs (auto_delete on)
// survive stop/start but are lost when the server is replaced.
func (p *Provider) NameserverFirewall(ctx context.Context, cred cloud.Credential, srv cloud.NameserverServer, open bool) (cloud.NameserverAccess, error) {
	a, err := p.account(cred)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if !serverIDRe.MatchString(srv.InstanceID) {
		return cloud.NameserverAccess{}, invalid("instance_id", "hetzner: %q is not a server ID", srv.InstanceID)
	}
	s, err := p.getServer(ctx, a, srv.InstanceID)
	if err != nil {
		return cloud.NameserverAccess{}, err
	}
	if s == nil {
		return cloud.NameserverAccess{}, cloud.Permanent(apiv1.Errorf(apiv1.CodeNotFound, "hetzner: server %s no longer exists", srv.InstanceID))
	}
	spec := dnsSpec()
	var fwID int64
	if open {
		if fwID, err = p.ensureFirewall(ctx, a, spec); err != nil {
			return cloud.NameserverAccess{}, err
		}
	} else {
		cur, err := p.firewallNamed(ctx, a, spec.name)
		if err != nil {
			return cloud.NameserverAccess{}, err
		}
		if cur != nil {
			fwID = cur.ID
		}
	}
	has := false
	for _, fw := range s.PublicNet.Firewalls {
		has = has || (fwID != 0 && fw.ID == fwID)
	}
	if fwID != 0 && open != has {
		verb, field := "remove_from_resources", "remove_from"
		if open {
			verb, field = "apply_to_resources", "apply_to"
		}
		body := map[string]any{field: []map[string]any{{"type": "server", "server": map[string]int64{"id": s.ID}}}}
		var r struct {
			Actions []hAction `json:"actions"`
		}
		err := a.c.Do(ctx, http.MethodPost, "/firewalls/"+strconv.FormatInt(fwID, 10)+"/actions/"+verb, nil, body, &r)
		switch c := hcode(err); {
		case err == nil:
			for _, act := range r.Actions {
				if werr := p.waitAction(ctx, a, act); werr != nil {
					if _, running := werr.(actionRunning); !running {
						return cloud.NameserverAccess{}, werr
					}
				}
			}
			p.log.Info("hetzner: nameserver firewall changed", "server", s.Name, "open", open)
		case c == "firewall_already_applied" || c == "firewall_already_removed":
		default:
			return cloud.NameserverAccess{}, classify(err)
		}
	}
	acc := cloud.NameserverAccess{}
	if open {
		for _, e := range cloud.NameserverEntries(spec.name, apiv1.CloudFirewallObject, apiv1.CloudFirewallReuse, AnySources) {
			e.Scope = "server " + s.Name
			acc.Entries = append(acc.Entries, e)
		}
	}
	acc.AddressLost = "replaced"
	if s.PublicNet.IPv4 != nil && s.PublicNet.IPv4.IP != "" {
		acc.Address = s.PublicNet.IPv4.IP
		var r struct {
			PrimaryIP hPrimaryIP `json:"primary_ip"`
		}
		if err := a.c.Do(ctx, http.MethodGet, "/primary_ips/"+strconv.FormatInt(s.PublicNet.IPv4.ID, 10), nil, nil, &r); err == nil && !r.PrimaryIP.AutoDelete {
			acc.AddressFixed, acc.AddressLost = true, ""
		}
	}
	return acc, nil
}

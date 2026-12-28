package mcpdns

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// NameserversIn lists the servers' nameserver state.
type NameserversIn struct {
	NodeID string `json:"node_id,omitempty" jsonschema:"only this server (node_...)"`
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// NameserversOut is a page of servers.
type NameserversOut struct {
	// The domain of automatic names (setting dns.nameserver_domain).
	NameserverDomainID   string                `json:"nameserver_domain_id,omitempty" jsonschema:"the domain whose ns1, ns2, ... names servers get automatically (setting dns.nameserver_domain); absent: names are typed on each server"`
	NameserverDomainName string                `json:"nameserver_domain_name,omitempty"`
	Items                []apiv1.DNSNameserver `json:"items" jsonschema:"public_name is the name in effect; public_name_source manual or auto; number the N of ns<N>; record_state in_sync, pending, clash or error of the name's A/AAAA records in the nameserver domain, record_error why, record_found what holds the name, can_take_over whether take_over_records can replace it"`
	NextCursor           string                `json:"next_cursor,omitempty"`
	HasMore              bool                  `json:"has_more"`
}

// NameserverChangeIn turns a server's nameserver on or off or sets its
// public name or listen address (node settings of that server).
type NameserverChangeIn struct {
	NodeID     string `json:"node_id" jsonschema:"the server (node_...)"`
	Action     string `json:"action" jsonschema:"enable, disable, set_public_name, set_listen or take_over_records"`
	PublicName string `json:"public_name,omitempty" jsonschema:"set_public_name: host name such as ns1.example.com, which overrides the automatic name (empty: remove the server's value, back to the automatic name when a nameserver domain is chosen)"`
	Listen     string `json:"listen,omitempty" jsonschema:"set_listen: host:port for UDP and TCP, e.g. 203.0.113.5:53 when another DNS service holds port 53 on other addresses (empty: default :53)"`
	Note       string `json:"note,omitempty" jsonschema:"why, kept with the settings version"`
	Confirm    string `json:"confirm,omitempty"`
}

// NameserverPreview shows the server before the change and the setting.
type NameserverPreview struct {
	Server  apiv1.DNSNameserver `json:"server"`
	Key     string              `json:"key"`
	Value   json.RawMessage     `json:"value,omitempty" jsonschema:"null or absent: the server's own value is removed (inherits)"`
	Domains []string            `json:"domains,omitempty" jsonschema:"hosted domains this server answers for"`
}

func (m *module) nameservers(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_dns_nameservers", Title: "Nameserver servers", Group: group,
		Permissions: []string{permDNSRead}, ReadOnly: true,
		Description: "Every approved server's nameserver state: whether its build has the nameserver (supported), the resolved settings " +
			"(enabled, public_name, listen), the public addresses glue would use, the domains it is assigned to, problems (no public name, " +
			"port 53 not reachable from the controller, another DNS service holds port 53, internal exposure), host_firewall (eridian-nftables: " +
			"no cloud security group filters the server; its own nftables opens port 53 while the switch is on, so a server not answering " +
			"usually has systemd-resolved on 127.0.0.53:53 and, before 1.5.0, needs nameserver.listen set to its public address) and its last " +
			"report (listening, per-domain state and serial, query counters). With automatic names on (nameserver_domain_name, cluster setting " +
			"dns.nameserver_domain) every server with the nameserver on is ns<number>.<domain> unless it has a name of its own " +
			"(public_name_source auto or manual), and record_state says whether that name's address records are in_sync, pending, held by " +
			"other records (clash: record_found, can_take_over) or in error (record_error). Paged.",
		Schema: mcpserver.PageSchema},
		func(ctx context.Context, c *mcpserver.Call, in NameserversIn) (NameserversOut, error) {
			out := NameserversOut{Items: []apiv1.DNSNameserver{}}
			var l apiv1.DNSNameserverList
			if err := get(ctx, c, "/api/v1/dns/nameservers", nil, &l); err != nil {
				return out, err
			}
			items := l.Items
			if in.NodeID != "" {
				items = nil
				for _, s := range l.Items {
					if s.NodeID == in.NodeID {
						items = append(items, s)
					}
				}
				if len(items) == 0 {
					return out, apiv1.Errorf(apiv1.CodeNotFound, "no approved server %s", in.NodeID).WithField("node_id")
				}
			}
			p, err := mcpserver.PaginateSlice(items, in.Cursor, in.Limit)
			if err != nil {
				return out, err
			}
			out.Items, out.NextCursor, out.HasMore = p.Items, p.NextCursor, p.HasMore
			out.NameserverDomainID, out.NameserverDomainName = l.NameserverDomainID, l.NameserverDomainName
			return out, nil
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_dns_nameserver_change", Title: "Switch a server's nameserver", Group: group,
		Permissions: []string{permClusterEdit, permDNSRead}, Destructive: true,
		Description: "Change one server's nameserver settings (its own node settings record; groups and the cluster default are set with " +
			"eridian_settings_set): enable turns nameserver.enabled on (it answers on UDP and TCP port 53 for the domains assigned to it); " +
			"when a nameserver domain is chosen (cluster setting dns.nameserver_domain) it needs no name: the server gets the lowest free " +
			"ns<N>.<domain> and Eridian keeps its A and AAAA records. disable turns it off and frees that number. set_public_name sets " +
			"nameserver.public_name (the NS name registrars and resolvers use, such as ns1.example.com), overriding the automatic name; an " +
			"empty public_name returns to the automatic one. set_listen sets nameserver.listen (default :53). Taking a server that answers for hosted domains out of " +
			"service (disable, a new public name or listen address), or typing a name another server has automatically (that one gets another number), returns the affected domains and a confirmation code first, " +
			"as the console asks; call again with confirm=<code>. take_over_records (also needs dns.edit) replaces the address records " +
			"found at the server's name in the nameserver domain (setting dns.nameserver_domain) when eridian_dns_nameservers shows " +
			"record_state clash and can_take_over; it is always confirmed. Assign servers to a domain with eridian_dns_domain_change.",
		Schema: schemas(confirmSchema, enumOf("action", "enable", "disable", "set_public_name", "set_listen", "take_over_records"))},
		m.nameserverChange)
}

func (m *module) nameserverChange(ctx context.Context, c *mcpserver.Call, in NameserverChangeIn) (Change[NameserverPreview, apiv1.DNSNameserver], error) {
	type out = Change[NameserverPreview, apiv1.DNSNameserver]
	if err := apiv1.ValidateID(in.NodeID, apiv1.PrefixNode); err != nil {
		return out{}, invalid("node_id", "node_id must be a server ID (node_...)")
	}
	var key string
	var value json.RawMessage
	switch in.Action {
	case "enable", "disable":
		if in.PublicName != "" || in.Listen != "" {
			return out{}, invalid("action", "%s takes no public_name or listen", in.Action)
		}
		key, value = apiv1.NodeKeyNameserverEnabled, json.RawMessage(`false`)
		if in.Action == "enable" {
			value = json.RawMessage(`true`)
		}
	case "set_public_name":
		if in.Listen != "" {
			return out{}, invalid("listen", "listen applies to set_listen")
		}
		key = apiv1.NodeKeyNameserverPublicName
		if in.PublicName != "" {
			value, _ = json.Marshal(strings.TrimSuffix(strings.TrimSpace(in.PublicName), "."))
		}
	case "set_listen":
		if in.PublicName != "" {
			return out{}, invalid("public_name", "public_name applies to set_public_name")
		}
		key = apiv1.NodeKeyNameserverListen
		if in.Listen != "" {
			value, _ = json.Marshal(strings.TrimSpace(in.Listen))
		}
	case "take_over_records":
		return m.takeOverRecords(ctx, c, in)
	default:
		return out{}, invalid("action", "action must be enable, disable, set_public_name, set_listen or take_over_records, got %q", in.Action)
	}
	if value != nil {
		v, err := apiv1.CheckNameserverValue(key, value)
		if err != nil {
			field := "public_name"
			if key == apiv1.NodeKeyNameserverListen {
				field = "listen"
			}
			if e, ok := err.(*apiv1.Error); ok {
				return out{}, e.WithField(field)
			}
			return out{}, err
		}
		value = v
	}
	srv, all, err := nameserverIn(ctx, c, in.NodeID)
	if err != nil {
		return out{}, err
	}
	domain := all.NameserverDomainName
	var rec apiv1.NodeAgentSettings
	path := "/api/v1/nodes/" + esc(in.NodeID) + "/agent-settings"
	if err := get(ctx, c, path, nil, &rec); err != nil {
		return out{}, err
	}
	body := rec.Override
	body.Schema, body.Imported, body.UpdatedAt, body.UpdatedBy, body.Note = apiv1.SchemaAgentSettings, nil, nil, "", in.Note
	vals := map[string]json.RawMessage{}
	for k, v := range body.Values {
		vals[k] = v
	}
	if value == nil {
		delete(vals, key)
	} else {
		vals[key] = value
	}
	body.Values = vals
	// The name the server has without one of its own ("": none).
	auto := ""
	switch {
	case domain != "" && srv.Number > 0:
		auto = apiv1.AutoNameserverName(srv.Number, domain)
	case domain != "":
		auto = "the lowest free ns<N>." + domain
	}
	// The server that has the typed name automatically and gets another one.
	takenFrom := ""
	imp := Impact{Action: in.Action + " nameserver on " + srv.NodeName}
	switch in.Action {
	case "enable":
		imp.Summary = []string{"the server answers DNS on UDP and TCP " + orDefault(srv.Listen, apiv1.DefaultNameserverListen) +
			" for the hosted domains assigned to it (authoritative only, never recursive)"}
		if !srv.Supported {
			imp.Warnings = append(imp.Warnings, "this server's build has no nameserver (version "+srv.Version+"): the setting has no effect until it runs 1.3 or later")
		}
		switch {
		case srv.PublicName != "":
		case auto != "":
			imp.Summary = append(imp.Summary, "its name is automatic: "+auto+"; Eridian keeps the name's A and AAAA records (see record_state in eridian_dns_nameservers)")
		default:
			imp.Warnings = append(imp.Warnings, "no public name yet: set one (set_public_name) before assigning the server to a domain, "+
				"or choose a nameserver domain (cluster setting dns.nameserver_domain) for automatic names")
		}
		imp.Warnings = append(imp.Warnings, enablePortWarning(srv))
	case "disable":
		imp.Summary = []string{"the server stops answering DNS"}
		if srv.PublicNameSource == apiv1.NameSourceAuto {
			imp.Warnings = append(imp.Warnings, "its automatic name "+srv.PublicName+" is freed: the next server whose nameserver is switched on may get it")
		}
	case "set_public_name":
		next := strings.Trim(string(value), `"`)
		for _, o := range all.Items {
			if next != "" && o.NodeID != in.NodeID && o.PublicName == next && o.PublicNameSource == apiv1.NameSourceAuto {
				takenFrom = o.NodeName
			}
		}
		if next == "" && auto != "" {
			next = auto + " (automatic)"
		}
		imp.Summary = []string{"public name " + orDefault(srv.PublicName, "(none)") + " → " + orDefault(next, "(none)") +
			": the domains' NS records change and the registrar must list the new name (and glue, when it is inside the domain)"}
	case "set_listen":
		imp.Summary = []string{"listen " + orDefault(srv.Listen, apiv1.DefaultNameserverListen) + " → " + orDefault(strings.Trim(string(value), `"`), apiv1.DefaultNameserverListen) +
			": the server rebinds; resolvers only use port 53"}
	}
	disruptive := len(srv.DomainIDs) > 0 && srv.Enabled && in.Action != "enable"
	if disruptive {
		imp.Disruptive = true
		imp.Warnings = append(imp.Warnings, "the server answers for "+strings.Join(srv.DomainIDs, ", ")+
			": until it serves again, those domains depend on their other nameservers (take it out of the domains first with eridian_dns_domain_change)")
	}
	if takenFrom != "" {
		disruptive, imp.Disruptive = true, true
		imp.Warnings = append(imp.Warnings, takenFrom+" has this name automatically and gets another ns<N>."+domain+" (a typed name wins): "+
			"the registrars of the domains it answers for must list its new name")
	}
	pv := NameserverPreview{Server: srv, Key: key, Value: value, Domains: srv.DomainIDs}
	return run(ctx, m, c, in.Confirm, plan[NameserverPreview, apiv1.DNSNameserver]{impact: imp, preview: pv, direct: !disruptive,
		bind: []any{in.NodeID, rec.Override.Revision, key, string(value), srv.DomainIDs, takenFrom},
		apply: func(ctx context.Context) (apiv1.DNSNameserver, error) {
			var q url.Values
			if disruptive {
				// The user approved taking an assigned nameserver out of
				// service, or taking a name from another one: the same
				// confirmation the console sends.
				q = url.Values{"confirm_nameserver": {"true"}}
			}
			if err := send(ctx, c, http.MethodPut, path, q, rec.Override.Revision, body, nil); err != nil {
				return apiv1.DNSNameserver{}, err
			}
			return nameserver(ctx, c, in.NodeID)
		}})
}

func nameserver(ctx context.Context, c *mcpserver.Call, id string) (apiv1.DNSNameserver, error) {
	srv, _, err := nameserverIn(ctx, c, id)
	return srv, err
}

// nameserverIn is server id's state and the whole list.
func nameserverIn(ctx context.Context, c *mcpserver.Call, id string) (apiv1.DNSNameserver, apiv1.DNSNameserverList, error) {
	var l apiv1.DNSNameserverList
	if err := get(ctx, c, "/api/v1/dns/nameservers", nil, &l); err != nil {
		return apiv1.DNSNameserver{}, l, err
	}
	for _, s := range l.Items {
		if s.NodeID == id {
			return s, l, nil
		}
	}
	return apiv1.DNSNameserver{}, l, apiv1.Errorf(apiv1.CodeNotFound, "no approved server %s (eridian_dns_nameservers lists them)", id).WithField("node_id")
}

// enablePortWarning is the port 53 advice when a server's nameserver is
// turned on: servers filtered only by Eridian's nftables (OVHcloud without
// security group quota, card B11) need no cloud rule but often have
// systemd-resolved on 127.0.0.53:53.
func enablePortWarning(srv apiv1.DNSNameserver) string {
	if srv.HostFirewall == apiv1.HostFirewallEridian {
		addr := "203.0.113.5"
		if len(srv.Addresses) > 0 {
			addr = srv.Addresses[0]
		}
		return "no cloud security group to change: this server's own firewall (nftables table inet eridian) opens UDP and TCP 53 while the switch is on; " +
			"if it then reports not listening because systemd-resolved holds 127.0.0.53:53, set nameserver.listen to the public address (set_listen listen=" +
			net.JoinHostPort(addr, "53") + ")"
	}
	return "port 53 (UDP and TCP) must be open to the internet on this server's public address; see the guide topic troubleshoot-dns"
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

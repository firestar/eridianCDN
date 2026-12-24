package mcpdns

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// DomainsIn lists domains or reads one.
type DomainsIn struct {
	Domain  string `json:"domain,omitempty" jsonschema:"read one domain (dnsd_... ID or name) with its nameservers' status; omit to list"`
	Backend string `json:"backend,omitempty" jsonschema:"list only: eridian (hosted on Eridian nameservers) or provider (at a DNS provider)"`
	Q       string `json:"q,omitempty" jsonschema:"list only: part of the name"`
	Cursor  string `json:"cursor,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

// DomainsOut is a page of domains, or one domain with its status.
type DomainsOut struct {
	Items      []apiv1.DNSDomain `json:"items"`
	NextCursor string            `json:"next_cursor,omitempty"`
	HasMore    bool              `json:"has_more"`
	// Domain and Status are set when one domain was asked for; Status
	// (hosted domains) is each assigned server's view: serving, loading,
	// stale, expired, error, not_serving, offline or unsupported.
	Domain *apiv1.DNSDomain       `json:"domain,omitempty"`
	Status *apiv1.DNSDomainStatus `json:"status,omitempty"`
}

// SOAFields are a hosted domain's SOA settings (0/empty: default).
type SOAFields struct {
	PrimaryNS   *string `json:"primary_ns,omitempty" jsonschema:"SOA MNAME; empty: the first nameserver's public name"`
	Contact     *string `json:"contact,omitempty" jsonschema:"responsible mailbox as an email address; empty: hostmaster@<domain>"`
	Refresh     *int    `json:"refresh,omitempty" jsonschema:"seconds, 60-2419200 (0: 3600)"`
	Retry       *int    `json:"retry,omitempty" jsonschema:"seconds, 60-86400 (0: 600)"`
	Expire      *int    `json:"expire,omitempty" jsonschema:"seconds, 3600-2419200 (0: 1209600); also how long nameservers answer without the controller"`
	NegativeTTL *int    `json:"negative_ttl,omitempty" jsonschema:"seconds, 30-86400 (0: 300): how long resolvers cache 'no such name'"`
}

// DomainFields are the domain request's fields. On update, absent fields
// keep their value.
type DomainFields struct {
	Name    string `json:"name,omitempty" jsonschema:"create only: the domain, e.g. example.com or sub.example.com (Unicode is converted to punycode); cannot change"`
	Backend string `json:"backend,omitempty" jsonschema:"create only: eridian (Eridian servers answer) or provider (records stay at a DNS provider); cannot change"`
	// ProviderID: backend provider.
	ProviderID string `json:"provider_id,omitempty" jsonschema:"backend provider: the DNS provider (dnsp_...) whose zones include exactly this name"`
	// NameserverNodeIDs: backend eridian, in NS order; [] removes all.
	NameserverNodeIDs []string   `json:"nameserver_node_ids,omitempty" jsonschema:"backend eridian: the servers answering for the domain (node_...), in NS order, 0-13; each needs the nameserver feature and nameserver.public_name (eridian_dns_nameservers). Use at least two"`
	DefaultTTL        *int       `json:"default_ttl,omitempty" jsonschema:"TTL of records without one: 0 (3600) or 30-604800 seconds"`
	SOA               *SOAFields `json:"soa,omitempty" jsonschema:"backend eridian: SOA settings"`
}

// DomainChangeIn creates, updates or deletes a domain.
type DomainChangeIn struct {
	Action           string       `json:"action" jsonschema:"create, update or delete"`
	Domain           string       `json:"domain,omitempty" jsonschema:"update/delete: dnsd_... ID or name"`
	Fields           DomainFields `json:"fields,omitempty"`
	ExpectedRevision uint64       `json:"expected_revision,omitempty" jsonschema:"update/delete: the revision you showed the user; fails when the domain changed since"`
	Confirm          string       `json:"confirm,omitempty"`
}

// DomainPreview is the request a change sends and the domain before it.
type DomainPreview struct {
	Before  *apiv1.DNSDomain        `json:"before,omitempty"`
	Request *apiv1.DNSDomainRequest `json:"request,omitempty"`
}

func (m *module) domains(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_dns_domains", Title: "DNS domains", Group: group,
		Permissions: []string{permDNSRead}, ReadOnly: true,
		Description: "List DNS domains (name, backend eridian or provider, nameserver servers, serial, record count, last delegation state) " +
			"filtered by backend or name, paged; or, with domain, read one domain and (hosted domains) each assigned nameserver's state " +
			"(serving with its serial, loading, stale, expired, error, not_serving, offline, unsupported)."},
		func(ctx context.Context, c *mcpserver.Call, in DomainsIn) (DomainsOut, error) {
			out := DomainsOut{Items: []apiv1.DNSDomain{}}
			if in.Domain != "" {
				if in.Backend != "" || in.Q != "" || in.Cursor != "" {
					return out, invalid("domain", "domain reads one domain; backend, q and cursor apply to the list")
				}
				d, err := resolveDomain(ctx, c, in.Domain)
				if err != nil {
					return out, err
				}
				out.Domain = &d
				if d.Backend == apiv1.DNSBackendEridian {
					var st apiv1.DNSDomainStatus
					if err := get(ctx, c, domainPath(d.ID)+"/status", nil, &st); err != nil {
						return out, err
					}
					out.Status = &st
				}
				return out, nil
			}
			n, err := pageLimit(in.Limit)
			if err != nil {
				return out, err
			}
			q := url.Values{"limit": {strconv.Itoa(n)}}
			for k, v := range map[string]string{"backend": in.Backend, "q": in.Q, "cursor": in.Cursor} {
				if v != "" {
					q.Set(k, v)
				}
			}
			var p apiv1.Page[apiv1.DNSDomain]
			if err := get(ctx, c, "/api/v1/dns/domains", q, &p); err != nil {
				return out, err
			}
			if p.Items != nil {
				out.Items = p.Items
			}
			out.NextCursor, out.HasMore = p.NextCursor, p.NextCursor != ""
			return out, nil
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_dns_domain_change", Title: "Create, update or delete a DNS domain", Group: group,
		Permissions: []string{permDNSEdit}, Destructive: true,
		Description: "create adds a domain (applies at once): backend eridian with nameserver_node_ids (servers with the nameserver on and a " +
			"public name; at least two) or backend provider with provider_id. Nothing answers on the internet until the registrar delegates " +
			"to the nameservers (eridian_dns_delegation). update changes nameservers, default TTL or SOA (fields absent keep their value; " +
			"name and backend never change: moving a domain is a new domain plus eridian_dns_import); dropping a nameserver needs " +
			"confirmation. delete needs confirmation: a hosted domain's records and history are removed and its nameservers stop " +
			"answering; a provider domain is only forgotten (the provider keeps its records).",
		Schema: schemas(confirmSchema, enumOf("action", "create", "update", "delete"), enumOf("fields.backend", "eridian", "provider"))},
		m.domainChange)
}

func (m *module) domainChange(ctx context.Context, c *mcpserver.Call, in DomainChangeIn) (Change[DomainPreview, apiv1.DNSDomain], error) {
	type out = Change[DomainPreview, apiv1.DNSDomain]
	switch in.Action {
	case "create":
		if in.Domain != "" || in.ExpectedRevision != 0 {
			return out{}, invalid("domain", "create takes fields.name; domain and expected_revision apply to update and delete")
		}
		req := apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: in.Fields.Name, Backend: apiv1.DNSBackend(in.Fields.Backend),
			ProviderID: in.Fields.ProviderID, NameserverNodeIDs: in.Fields.NameserverNodeIDs}
		if in.Fields.DefaultTTL != nil {
			req.DefaultTTL = *in.Fields.DefaultTTL
		}
		applySOA(&req.SOA, in.Fields.SOA)
		if err := req.Validate(); err != nil {
			return out{}, fieldsErr(err)
		}
		imp := Impact{Action: "create DNS domain " + req.Name + " (" + string(req.Backend) + ")"}
		if req.Backend == apiv1.DNSBackendEridian {
			imp.Summary = append(imp.Summary, fmt.Sprintf("hosted on %d Eridian nameserver(s); nothing answers on the internet until the registrar "+
				"delegates to them (eridian_dns_delegation gives what to enter)", len(req.NameserverNodeIDs)))
			if len(req.NameserverNodeIDs) < 2 {
				imp.Warnings = append(imp.Warnings, "fewer than two nameservers: one failure takes the domain offline; registries usually require two")
			}
		} else {
			imp.Summary = append(imp.Summary, "records stay at DNS provider "+req.ProviderID+" and are edited through its API; Eridian keeps no copy and no history")
		}
		return run(ctx, m, c, in.Confirm, plan[DomainPreview, apiv1.DNSDomain]{impact: imp, preview: DomainPreview{Request: &req}, direct: true,
			apply: func(ctx context.Context) (apiv1.DNSDomain, error) {
				var d apiv1.DNSDomain
				err := post(ctx, c, "/api/v1/dns/domains", req, &d)
				return d, err
			}})
	case "update", "delete":
	default:
		return out{}, invalid("action", "action must be create, update or delete, got %q", in.Action)
	}
	d, err := resolveDomain(ctx, c, in.Domain)
	if err != nil {
		return out{}, err
	}
	if err := expect(d, in.ExpectedRevision); err != nil {
		return out{}, err
	}
	if in.Action == "delete" {
		if in.Fields.Name != "" || in.Fields.Backend != "" || in.Fields.ProviderID != "" || in.Fields.NameserverNodeIDs != nil ||
			in.Fields.DefaultTTL != nil || in.Fields.SOA != nil {
			return out{}, invalid("fields", "delete takes no fields")
		}
		imp := Impact{Action: "delete DNS domain " + d.Name, Disruptive: true}
		if d.Backend == apiv1.DNSBackendEridian {
			imp.Summary = []string{
				fmt.Sprintf("removes its %d record sets, their content on the nameservers and the change history (audit events stay)", d.RecordSets),
				fmt.Sprintf("its %d nameserver(s) stop answering for %s at once: if the registrar still delegates to them the domain stops "+
					"resolving once resolver caches expire", len(d.NameserverNodeIDs), d.Name),
			}
			if d.Delegation == apiv1.DelegationOK || d.Delegation == apiv1.DelegationStaleSerial || d.Delegation == apiv1.DelegationMismatch {
				imp.Warnings = append(imp.Warnings, "the last delegation check found the domain delegated to Eridian (state "+string(d.Delegation)+
					"): move it away at the registrar first")
			}
		} else {
			imp.Summary = []string{"Eridian forgets the domain; its records stay at the DNS provider untouched"}
		}
		return run(ctx, m, c, in.Confirm, plan[DomainPreview, apiv1.DNSDomain]{impact: imp, preview: DomainPreview{Before: &d},
			bind: []any{"delete", d.ID, d.Revision},
			apply: func(ctx context.Context) (apiv1.DNSDomain, error) {
				if err := send(ctx, c, http.MethodDelete, domainPath(d.ID), nil, d.Revision, nil, nil); err != nil {
					return apiv1.DNSDomain{}, err
				}
				return d, nil
			}})
	}
	// update
	req := apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: d.Name, Backend: d.Backend, ProviderID: d.ProviderID,
		NameserverNodeIDs: slices.Clone(d.NameserverNodeIDs), DefaultTTL: d.DefaultTTL, SOA: d.SOA}
	if in.Fields.Name != "" {
		if n, err := apiv1.NormalizeDNSName(in.Fields.Name, apiv1.NameHost); err != nil || n != d.Name {
			return out{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "a domain's name never changes: create a new domain and import the records").WithField("fields.name")
		}
	}
	if in.Fields.Backend != "" && apiv1.DNSBackend(in.Fields.Backend) != d.Backend {
		return out{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "a domain's backend never changes: create a new domain with the other backend and import the records "+
			"(see the guide topic dns-hosting, moving a domain)").WithField("fields.backend")
	}
	if in.Fields.ProviderID != "" {
		req.ProviderID = in.Fields.ProviderID
	}
	if in.Fields.NameserverNodeIDs != nil {
		req.NameserverNodeIDs = in.Fields.NameserverNodeIDs
	}
	if in.Fields.DefaultTTL != nil {
		req.DefaultTTL = *in.Fields.DefaultTTL
	}
	applySOA(&req.SOA, in.Fields.SOA)
	if err := req.Validate(); err != nil {
		return out{}, fieldsErr(err)
	}
	imp := Impact{Action: "update DNS domain " + d.Name}
	if req.ProviderID != d.ProviderID {
		imp.Summary = append(imp.Summary, "provider "+d.ProviderID+" → "+req.ProviderID)
	}
	var dropped, added []string
	for _, id := range d.NameserverNodeIDs {
		if !slices.Contains(req.NameserverNodeIDs, id) {
			dropped = append(dropped, id)
		}
	}
	for _, id := range req.NameserverNodeIDs {
		if !slices.Contains(d.NameserverNodeIDs, id) {
			added = append(added, id)
		}
	}
	if !slices.Equal(req.NameserverNodeIDs, d.NameserverNodeIDs) {
		imp.Summary = append(imp.Summary, "nameservers "+strings.Join(orNone(d.NameserverNodeIDs), ", ")+" → "+strings.Join(orNone(req.NameserverNodeIDs), ", ")+
			"; the apex NS records follow, and the registrar must list the same names (check with eridian_dns_delegation_check)")
	}
	if len(dropped) > 0 {
		imp.Disruptive = true
		imp.Warnings = append(imp.Warnings, "servers "+strings.Join(dropped, ", ")+" stop answering for "+d.Name+
			"; resolvers that still ask them get no answer until the registrar no longer lists them")
	}
	if len(added) > 0 {
		imp.Warnings = append(imp.Warnings, "new servers answer only once they report the domain as serving (eridian_dns_domains with domain shows it)")
	}
	if d.Backend == apiv1.DNSBackendEridian && len(req.NameserverNodeIDs) < 2 {
		imp.Warnings = append(imp.Warnings, "fewer than two nameservers: one failure takes the domain offline")
	}
	if req.DefaultTTL != d.DefaultTTL {
		imp.Summary = append(imp.Summary, fmt.Sprintf("default TTL %d → %d s", d.EffectiveTTL(), effTTL(req.DefaultTTL)))
	}
	if req.SOA != d.SOA {
		imp.Summary = append(imp.Summary, "SOA settings change (serial goes up)")
	}
	if len(imp.Summary) == 0 {
		imp.Summary = []string{"nothing changes"}
	}
	return run(ctx, m, c, in.Confirm, plan[DomainPreview, apiv1.DNSDomain]{impact: imp, preview: DomainPreview{Before: &d, Request: &req},
		direct: !imp.Disruptive, bind: []any{"update", d.ID, d.Revision, req},
		apply: func(ctx context.Context) (apiv1.DNSDomain, error) {
			var nd apiv1.DNSDomain
			err := send(ctx, c, http.MethodPut, domainPath(d.ID), nil, d.Revision, req, &nd)
			return nd, err
		}})
}

func effTTL(n int) int {
	if n == 0 {
		return apiv1.DefaultDomainTTL
	}
	return n
}

func orNone(s []string) []string {
	if len(s) == 0 {
		return []string{"(none)"}
	}
	return s
}

func applySOA(s *apiv1.DNSSOA, f *SOAFields) {
	if f == nil {
		return
	}
	if f.PrimaryNS != nil {
		s.PrimaryNS = *f.PrimaryNS
	}
	if f.Contact != nil {
		s.Contact = *f.Contact
	}
	for _, p := range []struct {
		dst *int
		src *int
	}{{&s.Refresh, f.Refresh}, {&s.Retry, f.Retry}, {&s.Expire, f.Expire}, {&s.NegativeTTL, f.NegativeTTL}} {
		if p.src != nil {
			*p.dst = *p.src
		}
	}
}

// fieldsErr places a request validation error under fields.
func fieldsErr(err error) error {
	if e, ok := err.(*apiv1.Error); ok && e.Field != "" {
		return e.WithField("fields." + e.Field)
	}
	return err
}

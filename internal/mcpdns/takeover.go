package mcpdns

import (
	"context"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// takeOverRecords is action take_over_records of
// eridian_dns_nameserver_change (contract v50): it replaces the records
// found at a server's nameserver name with the server's addresses. The
// preview names them; the confirmation binds what was found.
func (m *module) takeOverRecords(ctx context.Context, c *mcpserver.Call, in NameserverChangeIn) (Change[NameserverPreview, apiv1.DNSNameserver], error) {
	type out = Change[NameserverPreview, apiv1.DNSNameserver]
	if in.PublicName != "" || in.Listen != "" {
		return out{}, invalid("action", "take_over_records takes no public_name or listen")
	}
	srv, err := nameserver(ctx, c, in.NodeID)
	if err != nil {
		return out{}, err
	}
	if srv.RecordState != apiv1.NSRecordClash {
		return out{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "nothing to take over: the records of %s are %s", orDefault(srv.PublicName, srv.NodeName),
			orDefault(string(srv.RecordState), "not kept by Eridian")).WithDetail("reason", "no_clash")
	}
	imp := Impact{Action: "take over the records at " + srv.PublicName, Disruptive: true,
		Summary:  []string{srv.PublicName + " points at the server's public addresses, kept up to date from then on"},
		Warnings: []string{srv.RecordError, "whatever uses the current records at " + srv.PublicName + " reaches the nameserver instead"}}
	return run(ctx, m, c, in.Confirm, plan[NameserverPreview, apiv1.DNSNameserver]{impact: imp, preview: NameserverPreview{Server: srv, Domains: srv.DomainIDs},
		bind: []any{in.NodeID, in.Action, srv.PublicName, srv.RecordFound},
		apply: func(ctx context.Context) (apiv1.DNSNameserver, error) {
			if err := post(ctx, c, "/api/v1/dns/nameservers/"+esc(in.NodeID)+"/take-over", nil, nil); err != nil {
				return apiv1.DNSNameserver{}, err
			}
			return nameserver(ctx, c, in.NodeID)
		}})
}

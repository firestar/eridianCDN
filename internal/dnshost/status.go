package dnshost

import (
	"context"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/dnsports"
	"eridian/internal/store"
)

// serverState is server sv's state for domain dom (controller view when
// the server's own report has nothing better).
func serverState(sv *server, dom *apiv1.DNSDomain, alias bool) apiv1.DNSDomainServer {
	out := apiv1.DNSDomainServer{NodeID: sv.n.ID, NodeName: sv.n.Name, Name: sv.set.PublicName}
	if !sv.view.ReportedAt.IsZero() {
		t := sv.view.ReportedAt
		out.ReportedAt = &t
	}
	switch {
	case !sv.supported() || (alias && !sv.view.Report.Has(apiv1.FeatureDNSAlias)):
		out.State = apiv1.NSUnsupported
		return out
	case sv.view.Conn != apiv1.ConnOnline:
		out.State = apiv1.NSOffline
		return out
	case !sv.set.Enabled || !sv.view.Report.Listening:
		out.State = apiv1.NSNotServing
		if sv.view.Report.LastError != "" {
			out.Error = sv.view.Report.LastError
		}
		return out
	}
	for _, d := range sv.view.Report.Domains {
		if d.ID != dom.ID {
			continue
		}
		out.State, out.Serial, out.Error = d.State, d.Serial, d.Error
		if d.State == apiv1.NSServing && d.Serial != dom.Serial {
			out.State = apiv1.NSStale // still answering the previous copy
		}
		return out
	}
	out.State = apiv1.NSLoading // delivered, not reported yet
	return out
}

// Status is each assigned server's state for hosted domain id.
func (s *Service) Status(ctx context.Context, id string) (apiv1.DNSDomainStatus, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.DNSDomainStatus{}, err
	}
	var out apiv1.DNSDomainStatus
	err = st.View(ctx, func(r *store.ReadTx) error {
		state, err := s.readState(r, id)
		if err != nil {
			return err
		}
		if !state.hosted() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "domain %s is kept at a DNS provider", state.dom.Name)
		}
		out = domainStatus(state)
		return nil
	})
	return out, err
}

func domainStatus(st *state) apiv1.DNSDomainStatus {
	out := apiv1.DNSDomainStatus{Schema: apiv1.SchemaDNSDomainStatus, DomainID: st.dom.ID, Serial: st.dom.Serial, SHA256: st.dom.SHA256,
		Servers: []apiv1.DNSDomainServer{}}
	alias := slices.ContainsFunc(st.cur, func(rs apiv1.DNSRecordSet) bool { return rs.Type == apiv1.RecordALIAS })
	for _, id := range st.dom.NameserverNodeIDs {
		sv := st.f.byID[id]
		if sv == nil {
			out.Servers = append(out.Servers, apiv1.DNSDomainServer{NodeID: id, State: apiv1.NSOffline, Error: "the server does not exist any more"})
			continue
		}
		out.Servers = append(out.Servers, serverState(sv, st.dom, alias))
	}
	return out
}

// Nameservers lists every approved server as a nameserver candidate.
func (s *Service) Nameservers(ctx context.Context) (apiv1.DNSNameserverList, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.DNSNameserverList{}, err
	}
	out := apiv1.DNSNameserverList{Schema: apiv1.SchemaDNSNameserverList, Items: []apiv1.DNSNameserver{}}
	err = st.View(ctx, func(r *store.ReadTx) error {
		f, err := s.readFleet(r)
		if err != nil {
			return err
		}
		ds, err := liveDomains(r)
		if err != nil {
			return err
		}
		firewalls, err := dnsports.HostFirewalls(r)
		if err != nil {
			return err
		}
		states, err := nameStates(r, f)
		if err != nil {
			return err
		}
		if f.names.On() {
			out.NameserverDomainID, out.NameserverDomainName = f.names.Domain.ID, f.names.Domain.Name
		}
		for _, id := range f.order {
			sv := f.byID[id]
			if sv.n.Membership != apiv1.MembershipApproved {
				continue
			}
			ns := apiv1.DNSNameserver{NodeID: id, NodeName: sv.n.Name, Version: sv.view.Version, Supported: sv.supported(),
				Enabled: sv.set.Enabled, PublicName: sv.set.PublicName, Listen: sv.set.Listen, Addresses: sv.addrs(),
				Problems: slices.Clone(sv.problems), Report: sv.view.Report, HostFirewall: firewalls[id]}
			if !sv.view.ReportedAt.IsZero() {
				t := sv.view.ReportedAt
				ns.ReportedAt = &t
			}
			for _, d := range ds {
				if d.Backend == apiv1.DNSBackendEridian && slices.Contains(d.NameserverNodeIDs, id) {
					ns.DomainIDs = append(ns.DomainIDs, d.ID)
				}
			}
			switch {
			case sv.set.PublicName != "":
			case !f.names.On():
				ns.Problems = append(ns.Problems, "nameserver.public_name is not set on this server")
			case sv.set.Enabled:
				ns.Problems = append(ns.Problems, "the automatic nameserver name is not assigned yet")
			}
			addNameState(&ns, f, sv, states)
			if sv.set.GroupPublicName {
				ns.Problems = append(ns.Problems, "nameserver.public_name is set on a group or the cluster default; it only counts on the server's own settings")
			}
			if len(ns.Addresses) == 0 {
				ns.Problems = append(ns.Problems, "no public IP address (add a reach record with role dns)")
			}
			if sv.internal {
				ns.Problems = append(ns.Problems, "exposure internal: resolvers on the internet cannot reach it")
			}
			if sv.view.Report != nil && sv.view.Report.LastError != "" {
				e := sv.view.Report.LastError
				if strings.Contains(e, "address already in use") && strings.Contains(e, ":53") {
					e = "another DNS service (often systemd-resolved) holds port 53: set nameserver.listen to the public address (such as 203.0.113.5:53) or turn off its stub listener"
				}
				ns.Problems = append(ns.Problems, e)
			}
			if s.opts.PortProblems != nil {
				ns.Problems = append(ns.Problems, s.opts.PortProblems(id)...)
			}
			// The port checks (D5) also turn the last report error into a
			// problem: the same text is listed once.
			ns.Problems = uniqueProblems(ns.Problems)
			out.Items = append(out.Items, ns)
		}
		return nil
	})
	return out, err
}

// uniqueProblems drops repeated problems, keeping the first of each.
func uniqueProblems(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, p := range in {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

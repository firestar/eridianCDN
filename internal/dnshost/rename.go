package dnshost

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// ReasonNameserverRenamed is the details reason of a refused change of
// setting dns.nameserver_domain that renames nameservers.
const ReasonNameserverRenamed = "nameserver_renamed"

// Limits of what a refusal lists.
const (
	maxRenamesInMessage = 10
	maxRenamesInDetails = 100
)

// Rename is one server whose nameserver name changes (details servers, a
// JSON array). To is empty when the server is left without a name.
type Rename struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	From     string `json:"from"`
	To       string `json:"to"`
}

// renames are the servers whose nameserver name changes when next replaces
// the current automatic names.
func renames(f *fleet, next nsauto.Names) []Rename {
	var out []Rename
	for _, id := range f.order {
		sv := f.byID[id]
		if sv.n.Membership != apiv1.MembershipApproved || !sv.set.Enabled || sv.set.PublicName == "" || sv.set.Source != apiv1.NameSourceAuto {
			continue // a typed name stays; no name is no loss
		}
		if to, _ := next.Effective(id, "", true); to != sv.set.PublicName {
			out = append(out, Rename{NodeID: id, NodeName: serverLabel(f, id), From: sv.set.PublicName, To: to})
		}
	}
	return out
}

// checkNameChange refuses (failed_precondition, details reason
// nameserver_renamed) to store another dns.nameserver_domain when that
// renames or un-names at least one server. target answers the new value (ok
// false: unknown, the route refuses it). A caller without dns.edit is let
// through to the route, which refuses the change without naming servers.
func (s *Service) checkNameChange(ctx context.Context, target func(r *store.ReadTx) (id string, ok bool, err error)) error {
	if p, ok := auth.PrincipalFrom(ctx); ok && !p.Can(auth.PermDNSEdit) {
		return nil
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	var (
		rens           []Rename
		used, orphaned []string // hosted domains with a renamed nameserver; those left with none
	)
	if err := st.View(ctx, func(r *store.ReadTx) error {
		id, ok, err := target(r)
		if err != nil || !ok {
			return err
		}
		names, err := nsauto.Read(r)
		if err != nil || !names.On() || names.Domain.ID == id {
			return err // off: no server has an automatic name yet
		}
		next := nsauto.Names{Numbers: names.Numbers}
		f, err := s.readFleet(r)
		if err != nil {
			return err
		}
		if id != "" {
			if next.Domain, err = nsauto.ReadDomain(r, id); err != nil || next.Domain == nil {
				return err // no such domain: the route refuses it
			}
			next.Numbers = nsauto.Assign(next.Domain.Name, candidates(f), names.Numbers)
		}
		rens = renames(f, next)
		to := map[string]string{}
		for _, rn := range rens {
			to[rn.NodeID] = rn.To
		}
		ds, err := liveDomains(r)
		if err != nil {
			return err
		}
		for _, d := range ds {
			if d.Backend != apiv1.DNSBackendEridian {
				continue
			}
			touched, left := false, false
			for _, id := range d.NameserverNodeIDs {
				name, renamed := to[id]
				if !renamed && f.byID[id] != nil {
					name = f.byID[id].set.PublicName
				}
				touched, left = touched || renamed, left || name != ""
			}
			if touched {
				used = append(used, d.Name)
				if !left {
					orphaned = append(orphaned, d.Name)
				}
			}
		}
		return nil
	}); err != nil || len(rens) == 0 {
		return err
	}
	slices.Sort(used)
	slices.Sort(orphaned)
	list := make([]string, 0, maxRenamesInMessage)
	for i, rn := range rens {
		if i == maxRenamesInMessage {
			list = append(list, fmt.Sprintf("and %d more", len(rens)-i))
			break
		}
		to := rn.To
		if to == "" {
			to = "no name"
		}
		list = append(list, fmt.Sprintf("%s (%s to %s)", rn.NodeName, rn.From, to))
	}
	msg := fmt.Sprintf("this changes the name of %d nameserver(s): %s", len(rens), strings.Join(list, ", "))
	if len(orphaned) > 0 {
		msg += fmt.Sprintf("; %s would have no nameserver left and stop being answered", strings.Join(orphaned, ", "))
	}
	if len(used) > 0 {
		msg += fmt.Sprintf("; the registrars of %s must list the new names", strings.Join(used, ", "))
	}
	return apiv1.NewError(apiv1.CodeFailedPrecondition, msg+"; confirm to go on").WithField(ConfirmNameserver).
		WithDetail("reason", ReasonNameserverRenamed).WithDetail("domains", strings.Join(used, ",")).
		WithDetail("domains_without_nameservers", strings.Join(orphaned, ",")).
		WithDetail("server_count", fmt.Sprint(len(rens))).WithDetail("servers", string(mustJSON(rens[:min(len(rens), maxRenamesInDetails)])))
}

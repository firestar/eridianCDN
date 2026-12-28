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

// Changes that give automatic nameservers other names (contract v50, 22.1
// and 22.2). settingChange and typedChange work out what a write would do
// with the same assignment that follows it (nsauto.Assign), so the refusal,
// the warning of validate and the names servers get afterwards agree.

// ReasonNameserverRenamed is the details reason of a refused change that
// renames nameservers: another setting dns.nameserver_domain, or a name
// typed on a server that another server has automatically.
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

// nameChange is what a write does to automatic nameserver names.
type nameChange struct {
	renames []Rename
	// domains are the hosted domains with a renamed nameserver, orphaned
	// those of them left without any named one.
	domains, orphaned []string
}

// nameChangeTo compares the names in effect with those of next. scope is a
// server whose own typed name is what changes ("": none): it is not listed.
func nameChangeTo(r *store.ReadTx, f *fleet, next nsauto.Names, scope string) (nameChange, error) {
	var c nameChange
	to := map[string]string{}
	for _, id := range f.order {
		sv := f.byID[id]
		if id == scope || sv.n.Membership != apiv1.MembershipApproved || !sv.set.Enabled || sv.set.PublicName == "" || sv.set.Source != apiv1.NameSourceAuto {
			continue // a typed name stays; no name is no loss
		}
		if name, _ := next.Effective(id, "", true); name != sv.set.PublicName {
			to[id] = name
			c.renames = append(c.renames, Rename{NodeID: id, NodeName: serverLabel(f, id), From: sv.set.PublicName, To: name})
		}
	}
	if len(c.renames) == 0 {
		return c, nil
	}
	ds, err := liveDomains(r)
	if err != nil {
		return c, err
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
			c.domains = append(c.domains, d.Name)
			if !left {
				c.orphaned = append(c.orphaned, d.Name)
			}
		}
	}
	slices.Sort(c.domains)
	slices.Sort(c.orphaned)
	return c, nil
}

// settingChange is what storing dns.nameserver_domain = id does.
func (s *Service) settingChange(r *store.ReadTx, id string) (nameChange, error) {
	names, err := nsauto.Read(r)
	if err != nil || !names.On() || names.Domain.ID == id {
		return nameChange{}, err // off: no server has an automatic name yet
	}
	next := nsauto.Names{Numbers: names.Numbers}
	f, err := s.readFleet(r)
	if err != nil {
		return nameChange{}, err
	}
	if id != "" {
		if next.Domain, err = nsauto.ReadDomain(r, id); err != nil || next.Domain == nil {
			return nameChange{}, err // no such domain: the route refuses it
		}
		next.Numbers = nsauto.Assign(next.Domain.Name, candidates(f), names.Numbers)
	}
	return nameChangeTo(r, f, next, "")
}

// typedChange is what storing rec as server id's own settings does to the
// other servers: a name typed there that one of them has automatically is
// taken from it.
func (s *Service) typedChange(r *store.ReadTx, id string, rec apiv1.AgentSettings) (nameChange, error) {
	typed := nsauto.TypedName(rec)
	if typed == "" {
		return nameChange{}, nil
	}
	names, err := nsauto.Read(r)
	if err != nil || !names.On() || apiv1.NameserverNumber(typed, names.Domain.Name) == 0 {
		return nameChange{}, err
	}
	f, err := s.readFleet(r)
	if err != nil {
		return nameChange{}, err
	}
	sv := f.byID[id]
	if sv == nil || sv.n.Membership != apiv1.MembershipApproved || (sv.set.Source == apiv1.NameSourceManual && sv.set.PublicName == typed) {
		return nameChange{}, nil
	}
	cands := slices.DeleteFunc(candidates(f), func(c nsauto.Candidate) bool { return c.NodeID == id })
	cands = append(cands, nsauto.Candidate{NodeID: id, NodeName: sv.n.Name, Manual: typed, Off: !sv.set.Enabled})
	next := nsauto.Names{Domain: names.Domain, Numbers: nsauto.Assign(names.Domain.Name, cands, names.Numbers)}
	return nameChangeTo(r, f, next, id)
}

// message says what changes ("": nothing).
func (c nameChange) message() string {
	if len(c.renames) == 0 {
		return ""
	}
	list := make([]string, 0, maxRenamesInMessage+1)
	for i, rn := range c.renames {
		if i == maxRenamesInMessage {
			list = append(list, fmt.Sprintf("and %d more", len(c.renames)-i))
			break
		}
		to := rn.To
		if to == "" {
			to = "no name"
		}
		list = append(list, fmt.Sprintf("%s (%s to %s)", rn.NodeName, rn.From, to))
	}
	msg := fmt.Sprintf("this changes the name of %d nameserver(s): %s", len(c.renames), strings.Join(list, ", "))
	if len(c.orphaned) > 0 {
		msg += fmt.Sprintf("; %s would have no nameserver left and stop being answered", strings.Join(c.orphaned, ", "))
	}
	if len(c.domains) > 0 {
		msg += fmt.Sprintf("; the registrars of %s must list the new names", strings.Join(c.domains, ", "))
	}
	return msg
}

// refusal is the failed_precondition a change gets until it is confirmed
// (nil: it renames nobody).
func (c nameChange) refusal() error {
	if len(c.renames) == 0 {
		return nil
	}
	return apiv1.NewError(apiv1.CodeFailedPrecondition, c.message()+"; confirm to go on").WithField(ConfirmNameserver).
		WithDetail("reason", ReasonNameserverRenamed).WithDetail("domains", strings.Join(c.domains, ",")).
		WithDetail("domains_without_nameservers", strings.Join(c.orphaned, ",")).
		WithDetail("server_count", fmt.Sprint(len(c.renames))).
		WithDetail("servers", string(mustJSON(c.renames[:min(len(c.renames), maxRenamesInDetails)])))
}

func mayEditDNS(ctx context.Context) bool {
	p, ok := auth.PrincipalFrom(ctx)
	return !ok || p.Can(auth.PermDNSEdit)
}

// checkNameChange refuses (failed_precondition, details reason
// nameserver_renamed) to store another dns.nameserver_domain when that
// renames or un-names at least one server. target answers the new value (ok
// false: unknown, the route refuses it). A caller without dns.edit is let
// through to the route, which refuses the change without naming servers.
func (s *Service) checkNameChange(ctx context.Context, target func(r *store.ReadTx) (id string, ok bool, err error)) error {
	if !mayEditDNS(ctx) {
		return nil
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	var c nameChange
	if err := st.View(ctx, func(r *store.ReadTx) error {
		id, ok, err := target(r)
		if err == nil && ok {
			c, err = s.settingChange(r, id)
		}
		return err
	}); err != nil {
		return err
	}
	return c.refusal()
}

// checkTypedName refuses, with the same reason, to store settings of server
// id whose typed name another server has automatically: that one gets
// another number. (A name typed on two servers is refused by the settings
// themselves.)
func (s *Service) checkTypedName(ctx context.Context, id string, rec apiv1.AgentSettings) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	var c nameChange
	if err := st.View(ctx, func(r *store.ReadTx) error {
		c, err = s.typedChange(r, id, rec)
		return err
	}); err != nil {
		return err
	}
	return c.refusal()
}

// NameserverDomainWarning is the warning of validating the cluster settings
// with dns.nameserver_domain = id ("": none): exactly when storing it needs
// the confirmation (clustersettings.SetNameserverCheck). A caller without
// dns.edit learns how many nameservers change, not which.
func (s *Service) NameserverDomainWarning(ctx context.Context, r *store.ReadTx, id string) (string, error) {
	c, err := s.settingChange(r, id)
	if err != nil || len(c.renames) == 0 {
		return "", err
	}
	msg := fmt.Sprintf("this changes the name of %d nameserver(s)", len(c.renames))
	if mayEditDNS(ctx) {
		msg = c.message()
	}
	return msg + "; the address records Eridian created for the old names are removed", nil
}

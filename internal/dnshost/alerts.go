package dnshost

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Alerts (contract 8.5 and dns_move.go): raised through the ops inbox only
// after a condition lasted its grace period, resolved automatically when
// it clears. Keys are "<kind>:<domain or node id>".

// condition is one alert's state in an evaluation.
type condition struct {
	key, kind string
	grace     time.Duration
	active    bool
	subject   apiv1.Subject
	message   string
}

// addressWindow bounds how long a changed nameserver address is reported.
const addressWindow = 7 * 24 * time.Hour

// EvaluateAlerts raises and resolves the DNS alerts of every hosted domain
// and assigned server.
func (s *Service) EvaluateAlerts(ctx context.Context) error {
	if s.opts.Alerts == nil {
		return nil
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	var conds []condition
	err = st.View(ctx, func(r *store.ReadTx) error {
		ds, err := liveDomains(r)
		if err != nil {
			return err
		}
		f, err := s.readFleet(r)
		if err != nil {
			return err
		}
		used := map[string][]apiv1.DNSDomain{}
		for _, d := range ds {
			if d.Backend != apiv1.DNSBackendEridian {
				continue
			}
			sets, err := loadSets(r, d.ID)
			if err != nil {
				return err
			}
			state := &state{dom: &d, cur: sets, f: f, ts: targets(f, &d)}
			stat := domainStatus(state)
			var down, stale []string
			for _, sv := range stat.Servers {
				label := sv.NodeName
				if label == "" {
					label = sv.NodeID
				}
				switch sv.State {
				case apiv1.NSServing:
				case apiv1.NSStale, apiv1.NSLoading:
					stale = append(stale, fmt.Sprintf("%s (%s, serial %d)", label, sv.State, sv.Serial))
				default:
					down = append(down, fmt.Sprintf("%s (%s)", label, sv.State))
				}
			}
			subj := apiv1.Subject{Kind: apiv1.ResourceDNSDomain, ID: d.ID}
			conds = append(conds,
				condition{key: apiv1.AlertDNSNameserverDown + ":" + d.ID, kind: apiv1.AlertDNSNameserverDown, grace: s.opts.DownGrace,
					active: len(down) > 0, subject: subj,
					message: fmt.Sprintf("Domain %s: nameserver(s) not answering serial %d: %s", d.Name, d.Serial, strings.Join(down, ", "))},
				condition{key: apiv1.AlertDNSCopyStale + ":" + d.ID, kind: apiv1.AlertDNSCopyStale, grace: s.opts.StaleGrace,
					active: len(stale) > 0, subject: subj,
					message: fmt.Sprintf("Domain %s: nameserver copy out of date (current serial %d): %s", d.Name, d.Serial, strings.Join(stale, ", "))})
			check, err := readCheck(r, d.ID)
			if err != nil {
				return err
			}
			bad := check != nil && (check.State == apiv1.DelegationMismatch || check.State == apiv1.DelegationLame || check.State == apiv1.DelegationStaleSerial)
			msg := ""
			if bad {
				msg = fmt.Sprintf("Domain %s: delegation %s: %s", d.Name, check.State, check.Message)
			}
			conds = append(conds, condition{key: apiv1.AlertDNSDelegation + ":" + d.ID, kind: apiv1.AlertDNSDelegation, grace: s.opts.DelegationGrace,
				active: bad, subject: subj, message: msg})
			for _, id := range d.NameserverNodeIDs {
				used[id] = append(used[id], d)
			}
		}
		// Nameserver names whose address records cannot be kept (v50).
		states, err := nameStates(r, f)
		if err != nil {
			return err
		}
		// Changed nameserver addresses, until a check after the change
		// passed for every domain using the server.
		now := s.now()
		s.mu.Lock()
		moved := map[string]time.Time{}
		for id, at := range s.addrMoved {
			moved[id] = at
		}
		s.mu.Unlock()
		for _, id := range f.order {
			sv := f.byID[id]
			at, ok := moved[id]
			active := false
			var doms []string
			if ok && len(used[id]) > 0 && now.Sub(at) < addressWindow {
				for _, d := range used[id] {
					c, err := readCheck(r, d.ID)
					if err != nil {
						return err
					}
					if c == nil || c.CheckedAt.Before(at) || c.State != apiv1.DelegationOK {
						active = true
						doms = append(doms, d.Name)
					}
				}
			}
			conds = append(conds, condition{key: apiv1.AlertDNSNameserverAddress + ":" + id, kind: apiv1.AlertDNSNameserverAddress,
				grace: s.opts.AddressGrace, active: active, subject: apiv1.Subject{Kind: apiv1.ResourceNode, ID: id},
				message: fmt.Sprintf("Nameserver %s (%s) has a new public address %s: update its glue or address record at the registrar for %s",
					sv.n.Name, sv.set.PublicName, strings.Join(sv.addrs(), ", "), strings.Join(doms, ", "))})
			rec := states[id] // zero without a name in the nameserver domain
			node := apiv1.Subject{Kind: apiv1.ResourceNode, ID: id}
			conds = append(conds,
				condition{key: apiv1.AlertDNSNameserverClash + ":" + id, kind: apiv1.AlertDNSNameserverClash, grace: s.opts.RecordGrace,
					active: rec.state == apiv1.NSRecordClash, subject: node,
					message: fmt.Sprintf("Nameserver %s: %s", sv.n.Name, rec.reason)},
				condition{key: apiv1.AlertDNSNameserverRecord + ":" + id, kind: apiv1.AlertDNSNameserverRecord, grace: s.opts.RecordGrace,
					active: rec.state == apiv1.NSRecordError, subject: node,
					message: fmt.Sprintf("Nameserver %s (%s): its address records cannot be kept: %s", sv.n.Name, sv.set.PublicName, rec.reason)})
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, c := range conds {
		s.apply(ctx, c)
	}
	return nil
}

// apply raises c after its grace period or resolves it.
func (s *Service) apply(ctx context.Context, c condition) {
	now := s.now()
	s.mu.Lock()
	if !c.active {
		delete(s.since, c.key)
		need := s.raised[c.key] || !s.resolved[c.key]
		s.raised[c.key], s.resolved[c.key] = false, true
		s.mu.Unlock()
		if need {
			if err := s.opts.Alerts.ResolveAlert(ctx, c.key, "cleared"); err != nil {
				s.mu.Lock()
				s.resolved[c.key] = false
				s.mu.Unlock()
				s.log.Warn("DNS alert not resolved", "key", c.key, "err", err)
			}
		}
		return
	}
	since, ok := s.since[c.key]
	if !ok {
		since = now
		s.since[c.key] = now
	}
	s.mu.Unlock()
	if now.Sub(since) < c.grace {
		return
	}
	if err := s.opts.Alerts.RaiseAlert(ctx, apiv1.Alert{Key: c.key, Source: apiv1.AlertSourceDNS, Condition: apiv1.AutomationCondition(c.kind),
		Severity: apiv1.AlertWarning, Subject: c.subject, Message: truncate(c.message, 1000)}); err != nil {
		s.log.Warn("DNS alert not raised", "key", c.key, "err", err)
		return
	}
	s.mu.Lock()
	s.raised[c.key], s.resolved[c.key] = true, false
	s.mu.Unlock()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

// providerFailed and providerOK raise and resolve dns_provider_error.
func (s *Service) providerFailed(ctx context.Context, dom *apiv1.DNSDomain, err error) {
	if s.opts.Alerts == nil || slices.Contains([]apiv1.Code{apiv1.CodeInvalidArgument, apiv1.CodeNotFound}, apiv1.CodeOf(err)) {
		return
	}
	s.apply(ctx, condition{key: apiv1.AlertDNSProviderError + ":" + dom.ID, kind: apiv1.AlertDNSProviderError, active: true,
		subject: apiv1.Subject{Kind: apiv1.ResourceDNSDomain, ID: dom.ID},
		message: fmt.Sprintf("Domain %s: the DNS provider cannot be read: %s", dom.Name, errMessage(err))})
}

func (s *Service) providerOK(ctx context.Context, dom *apiv1.DNSDomain) {
	if s.opts.Alerts == nil {
		return
	}
	s.apply(ctx, condition{key: apiv1.AlertDNSProviderError + ":" + dom.ID, kind: apiv1.AlertDNSProviderError})
}

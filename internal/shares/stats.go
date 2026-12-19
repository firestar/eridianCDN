package shares

import (
	"context"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// ShareFigures are the fleet-wide live figures of every share, from one
// pass over every membership (v25 console: no call per share).
type ShareFigures struct {
	// Conflicts are open conflicts per share (shares with any): the sum
	// of its members' last reported conflict_count, the same total as
	// GET /api/v1/shares/{id}/conflicts.
	Conflicts map[string]int
	// Stalled counts members per share with a stalled transfer: active,
	// with pending replication work, and no bytes received for the share
	// for longer than apiv1.RateWindow. nil when unknown (no telemetry).
	Stalled map[string]int
}

// Figures computes ShareFigures.
func (s *Service) Figures(ctx context.Context) (ShareFigures, error) {
	out := ShareFigures{Conflicts: map[string]int{}}
	if s.opts.MovedAt != nil {
		out.Stalled = map[string]int{}
	}
	if s.opts.Reports == nil {
		return out, nil
	}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	var ms []apiv1.ShareMember
	if err := st.View(ctx, func(r *store.ReadTx) error {
		return listAll(r, apiv1.ResourceShareMember, "", func(res store.Resource) (bool, error) {
			m, err := decodeMember(res)
			ms = append(ms, m)
			return true, err
		})
	}); err != nil {
		return out, err
	}
	now := time.Now()
	reports := map[string]map[string]apiv1.ShareReport{}
	for _, m := range ms {
		reps, ok := reports[m.NodeID]
		if !ok {
			reps, _ = s.opts.Reports.ShareReports(m.NodeID)
			reports[m.NodeID] = reps
		}
		rep, ok := reps[m.ShareID]
		if !ok {
			continue
		}
		if rep.ConflictCount > 0 {
			out.Conflicts[m.ShareID] += rep.ConflictCount
		}
		if out.Stalled != nil && rep.State == apiv1.MemberActive && rep.Pending > 0 {
			if at, known := s.opts.MovedAt(m.NodeID, m.ShareID); known && now.Sub(at) > apiv1.RateWindow {
				out.Stalled[m.ShareID]++
			}
		}
	}
	return out, nil
}

// ConflictCounts returns the open conflicts of every share with any.
func (s *Service) ConflictCounts(ctx context.Context) (map[string]int, error) {
	f, err := s.Figures(ctx)
	return f.Conflicts, err
}

func sum(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// SharePage builds GET /api/v1/shares: the page plus each listed share's
// live transfer rate, open conflicts and stalled members, and the
// fleet-wide totals.
func (s *Service) SharePage(ctx context.Context, items []apiv1.Share, cursor string) apiv1.SharePage {
	p := apiv1.SharePage{Page: apiv1.Page[apiv1.Share]{Items: items, NextCursor: cursor}}
	if p.Items == nil {
		p.Items = []apiv1.Share{}
	}
	f, err := s.Figures(ctx)
	if err != nil {
		s.log.Warn("could not compute share figures", "err", err)
		f = ShareFigures{}
	} else {
		total, with := sum(f.Conflicts), len(f.Conflicts)
		p.Conflicts, p.SharesWithConflicts = &total, &with
		if f.Stalled != nil {
			n := sum(f.Stalled)
			p.StalledTransfers = &n
		}
	}
	for _, sh := range p.Items {
		st := apiv1.ShareStat{Conflicts: f.Conflicts[sh.ID]}
		if f.Stalled != nil {
			n := f.Stalled[sh.ID]
			st.StalledMembers = &n
		}
		if s.opts.TransferRate != nil {
			if v, ok := s.opts.TransferRate(sh.ID); ok {
				st.TransferBps = &v
			}
		}
		if p.Stats == nil {
			p.Stats = map[string]apiv1.ShareStat{}
		}
		p.Stats[sh.ID] = st
	}
	return p
}

package control

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/publish"
	"eridian/internal/store"
)

// Edge feature reports (contract v47). Heartbeats of nodes with the edge
// role say which edge features the node has. The last report is kept in
// control_node_edge, so a restarted controller does not take an old edge
// for one it never heard from. Snapshots leave out services an edge cannot
// protect (publish.EdgePolicy); that is for correct placement and status
// only, the wire form of snapshots is what keeps protected services off old
// edges.

// observeEdgeLocked records hb's edge report. Callers hold s.mu.
func (s *Service) observeEdgeLocked(ns *nodeState, hb *apiv1.Heartbeat) {
	if !slices.Contains(hb.Roles, apiv1.RoleEdge) {
		return
	}
	var rep apiv1.EdgeReport // an edge before v47 has none of the features
	if hb.Edge != nil {
		rep = *hb.Edge
		rep.Features = slices.Clone(rep.Features)
		slices.Sort(rep.Features)
	}
	if ns.edge != nil && ns.edge.GeoIPSHA256 == rep.GeoIPSHA256 && ns.edge.LogDropped == rep.LogDropped && slices.Equal(ns.edge.Features, rep.Features) {
		return
	}
	// Only a feature some service needs changes what the node gets.
	for f := range s.neededFeatures {
		if (ns.edge == nil || ns.edge.Has(f)) != rep.Has(f) {
			s.edgeDirty.Store(true)
		}
	}
	// Counters and another version of a loaded database change nothing that
	// a rebuild reads.
	if ns.edge == nil || !slices.Equal(ns.edge.Features, rep.Features) || (ns.edge.GeoIPSHA256 == "") != (rep.GeoIPSHA256 == "") {
		s.edgeGen++
	}
	ns.edge, ns.edgeUnsaved = &rep, true
}

// EdgeReport returns node id's last edge report (known false: never heard
// from, or not an edge).
func (s *Service) EdgeReport(id string) (rep apiv1.EdgeReport, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ns := s.nodes[id]; ns != nil && ns.edge != nil {
		return *ns.edge, true
	}
	return apiv1.EdgeReport{}, false
}

// LookupReport returns node id's last lookup report (known false: not heard
// from since this controller started, or not a lookup).
func (s *Service) LookupReport(id string) (rep apiv1.LookupReport, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ns := s.nodes[id]; ns != nil && ns.lookup != nil {
		return *ns.lookup, true
	}
	return apiv1.LookupReport{}, false
}

// edgeReports copies the reports for one rebuild, with their generation.
func (s *Service) edgeReports() (publish.EdgeReports, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reps := map[string]apiv1.EdgeReport{}
	for id, ns := range s.nodes {
		if ns.edge != nil {
			reps[id] = *ns.edge
		}
	}
	return func(id string) (apiv1.EdgeReport, bool) { r, ok := reps[id]; return r, ok }, s.edgeGen
}

// noteNeeded remembers the features cs's services need, and asks for
// another rebuild when a report changed since gen. Callers hold s.mu.
func (s *Service) noteNeededLocked(cs *clusterState, gen uint64) {
	needed := map[apiv1.EdgeFeature]bool{}
	note := func(sv *apiv1.Service) {
		for _, f := range cs.edge.Requires(sv) {
			needed[f] = true
		}
	}
	for i := range cs.services {
		note(&cs.services[i])
		cs.rollouts.Previous(cs.services[i], note)
	}
	s.neededFeatures = needed
	if s.edgeGen != gen && len(needed) > 0 {
		s.edgeDirty.Store(true)
	}
}

type edgeRow struct {
	id  string
	rep apiv1.EdgeReport
}

// takeEdgeRowsLocked returns the reports not saved yet and marks them
// saved. Callers hold s.mu.
func (s *Service) takeEdgeRowsLocked() []edgeRow {
	var out []edgeRow
	for id, ns := range s.nodes {
		if ns.edgeUnsaved {
			ns.edgeUnsaved = false
			out = append(out, edgeRow{id, *ns.edge})
		}
	}
	return out
}

// retryEdgeRows marks rows unsaved again after a failed write.
func (s *Service) retryEdgeRows(rows []edgeRow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		if ns := s.nodes[r.id]; ns != nil {
			ns.edgeUnsaved = true
		}
	}
}

func saveEdgeRows(rows []edgeRow, now time.Time) func(*store.Tx) error {
	return func(tx *store.Tx) error {
		for _, r := range rows {
			features := r.rep.Features
			if features == nil {
				features = []apiv1.EdgeFeature{}
			}
			b, err := json.Marshal(features)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO control_node_edge (node_id, features, geoip_sha256, log_dropped, reported_at) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (node_id) DO UPDATE SET features = excluded.features, geoip_sha256 = excluded.geoip_sha256,
				log_dropped = excluded.log_dropped, reported_at = excluded.reported_at`,
				r.id, string(b), r.rep.GeoIPSHA256, int64(r.rep.LogDropped&(1<<63-1)), store.Nanos(now)); err != nil {
				return err
			}
		}
		return nil
	}
}

// loadEdgeReportsLocked reads the saved reports at start. Callers hold s.mu.
func (s *Service) loadEdgeReportsLocked(ctx context.Context, r *store.ReadTx) error {
	rows, err := r.Query(`SELECT node_id, features, geoip_sha256, log_dropped FROM control_node_edge`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id, features string
			rep          apiv1.EdgeReport
			dropped      int64
		)
		if err := rows.Scan(&id, &features, &rep.GeoIPSHA256, &dropped); err != nil {
			return store.DBError(ctx, err, "read edge reports")
		}
		if json.Unmarshal([]byte(features), &rep.Features) != nil {
			continue // as if never heard from; the next heartbeat repairs it
		}
		rep.LogDropped = uint64(dropped)
		if ns := s.nodes[id]; ns != nil {
			ns.edge = &rep
		}
	}
	return store.DBError(ctx, rows.Err(), "read edge reports")
}

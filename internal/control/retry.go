package control

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// RetryReachable rebuilds snapshots, then wakes the parked control polls
// of online nodes that have not applied their current snapshot, so they
// fetch it at once (v25 console "retry reachable"). nodeIDs limits it to
// those nodes (empty: every non-decommissioned node). The retry is
// audited as config.retry_reachable.
func (s *Service) RetryReachable(ctx context.Context, actor apiv1.Actor, nodeIDs []string) (apiv1.ConfigRetryResult, error) {
	out := apiv1.ConfigRetryResult{Schema: apiv1.SchemaConfigRetryResult, Retried: []string{}, Skipped: []apiv1.ConfigRetrySkip{}}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	want := map[string]bool{}
	for _, id := range nodeIDs {
		want[id] = true
	}
	var ids []string
	if err := st.View(ctx, func(r *store.ReadTx) error {
		return listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
			n, err := decodeNode(res)
			if err == nil && n.Membership != apiv1.MembershipDecommissioned && (len(want) == 0 || want[n.ID]) {
				ids = append(ids, n.ID)
			}
			return err
		})
	}); err != nil {
		return out, err
	}
	for id := range want {
		if !slices.Contains(ids, id) {
			return out, apiv1.Errorf(apiv1.CodeNotFound, "node %s not found", id).WithField("node_ids")
		}
	}
	if err := s.Reconcile(ctx); err != nil {
		return out, err
	}
	slices.Sort(ids)
	s.mu.Lock()
	for _, id := range ids {
		ns := s.nodes[id]
		reason := ""
		switch {
		case ns == nil || ns.conn == "" || ns.conn == apiv1.ConnUnknown:
			reason = "unknown"
		case ns.conn == apiv1.ConnOffline:
			reason = "offline"
		case ns.conn == apiv1.ConnStale:
			reason = "stale"
		case ns.desired > 0 && ns.desired == ns.applied:
			reason = "in_sync"
		}
		if ns != nil && ns.desired > out.Revision {
			out.Revision = ns.desired
		}
		if reason != "" {
			out.Skipped = append(out.Skipped, apiv1.ConfigRetrySkip{NodeID: id, Reason: reason})
			continue
		}
		s.wakeLocked(ns)
		out.Retried = append(out.Retried, id)
	}
	s.mu.Unlock()
	data, _ := json.Marshal(map[string]any{"retried": len(out.Retried), "skipped": len(out.Skipped),
		"node_ids": out.Retried, "revision": out.Revision})
	ev := apiv1.Event{Type: "config.retry_reachable", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceCluster, ID: "cluster"}, Data: data}
	if err := s.write(ctx, nil, []apiv1.Event{ev}); err != nil {
		return out, err
	}
	return out, nil
}

// wakeLocked answers ns's parked control poll at once. Callers hold s.mu.
func (s *Service) wakeLocked(ns *nodeState) {
	close(ns.wake)
	ns.wake = make(chan struct{})
}

// WakeNodes answers the parked control polls of ids at once, on the
// "retry reachable" wake path but without a rebuild or audit: listener
// probe requests (ST5 follow-up) ride the next response.
func (s *Service) WakeNodes(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if ns := s.nodes[id]; ns != nil && ns.wake != nil {
			s.wakeLocked(ns)
		}
	}
}

// RetryRoutes registers POST /api/v1/config/retry-reachable (cluster.edit;
// session + CSRF through auth.Service.Protect like every write): optional
// eridian.config_retry_request/v1 body -> eridian.config_retry_result/v1.
func (s *Service) RetryRoutes(mux *http.ServeMux, a *auth.Service) {
	mux.Handle("POST /api/v1/config/retry-reachable", a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.ConfigRetryRequest
		if r.ContentLength != 0 {
			if err := readJSON(w, r, apiv1.SchemaConfigRetryRequest, &req); err != nil {
				httpapi.WriteError(w, err)
				return
			}
		}
		p, _ := auth.PrincipalFrom(r.Context())
		res, err := s.RetryReachable(r.Context(), p.Actor(), req.NodeIDs)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, res)
	})))
}

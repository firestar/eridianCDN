package shares

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// nodeMembers returns node id's memberships (IDs "<node>.<share>" are
// adjacent in key order).
func nodeMembers(r *store.ReadTx, nodeID string) ([]apiv1.ShareMember, error) {
	var out []apiv1.ShareMember
	prefix := nodeID + "."
	err := listAll(r, apiv1.ResourceShareMember, prefix, func(res store.Resource) (bool, error) {
		if !strings.HasPrefix(res.ID, prefix) {
			return false, nil
		}
		m, err := decodeMember(res)
		out = append(out, m)
		return err == nil, err
	})
	return out, err
}

func loadNode(r *store.ReadTx, id string) (apiv1.NodeIdentity, error) {
	res, err := r.Get(apiv1.ResourceNode, id)
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	var n apiv1.NodeIdentity
	if err := json.Unmarshal(res.Data, &n); err != nil {
		return n, apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
	}
	n.Revision = res.Revision
	return n, nil
}

// placement is one membership write: the share, the node and the desired
// role, path and pause flag. field prefixes error fields in batches.
type placement struct {
	shareID string
	nodeID  string
	role    apiv1.ShareRole
	path    string
	paused  bool
	field   string
}

func withField(err error, prefix string) error {
	if prefix == "" {
		return err
	}
	if e, ok := err.(*apiv1.Error); ok {
		if e.Field == "" {
			return e.WithField(strings.TrimSuffix(prefix, "."))
		}
		return e.WithField(prefix + e.Field)
	}
	return err
}

// put creates or replaces one membership inside tx. expected is the
// membership revision the caller read (0: create; force: overwrite any
// revision, used by batch assignment). It reports the member and whether
// it changed.
func put(tx *store.Tx, actor apiv1.Actor, p placement, expected uint64, force bool) (apiv1.ShareMember, bool, error) {
	r := &tx.ReadTx
	n, err := loadNode(r, p.nodeID)
	if err != nil {
		return apiv1.ShareMember{}, false, withField(err, p.field+"node_id.")
	}
	if n.Membership == apiv1.MembershipRevoked || n.Membership == apiv1.MembershipDecommissioned {
		return apiv1.ShareMember{}, false, withField(apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s is %s", n.ID, n.Membership).
			WithDetail("membership", string(n.Membership)), p.field+"node_id.")
	}
	clean, err := apiv1.CleanLocalPath(n.Platform.OS, p.path)
	if err != nil {
		return apiv1.ShareMember{}, false, withField(err.(*apiv1.Error).WithField("path"), p.field)
	}
	id := apiv1.ShareMemberID(n.ID, p.shareID)
	others, err := nodeMembers(r, n.ID)
	if err != nil {
		return apiv1.ShareMember{}, false, err
	}
	var cur *apiv1.ShareMember
	count := 0
	for i, o := range others {
		if o.ShareID == p.shareID {
			cur = &others[i]
			continue
		}
		count++
		if apiv1.LocalPathsOverlap(n.Platform.OS, clean, o.Path) {
			return apiv1.ShareMember{}, false, withField(apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"path %s overlaps %s, used by share %s on node %s; share folders on one node must not be nested", clean, o.Path, o.ShareID, n.ID).
				WithField("path").WithDetail("share_id", o.ShareID).WithDetail("conflicting_path", o.Path), p.field)
		}
	}
	if cur == nil && count >= apiv1.MaxNodeShares {
		return apiv1.ShareMember{}, false, withField(apiv1.Errorf(apiv1.CodeResourceExhausted,
			"node %s already has %d shares", n.ID, apiv1.MaxNodeShares).WithField("node_id"), p.field)
	}
	m := apiv1.ShareMember{Schema: apiv1.SchemaShareMember, ShareID: p.shareID, NodeID: n.ID, Role: p.role,
		Path: clean, OS: n.Platform.OS, Paused: p.paused}
	data := mustJSON(map[string]any{"share_id": p.shareID, "node_id": n.ID, "role": p.role, "path": clean, "paused": p.paused})
	if cur == nil {
		if expected != 0 && !force {
			return apiv1.ShareMember{}, false, apiv1.Errorf(apiv1.CodeNotFound, "node %s is not a member of share %s", n.ID, p.shareID)
		}
		m.Revision = 1
		if err := m.Validate(); err != nil {
			return m, false, withField(err, p.field)
		}
		_, err := tx.Create(apiv1.ResourceShareMember, id, mustJSON(m), store.Change{Actor: actor,
			Summary: "node " + n.ID + " added to share", EventData: data})
		return m, err == nil, err
	}
	if force {
		expected = cur.Revision
	}
	if err := apiv1.CheckRevision(apiv1.ResourceShareMember, id, expected, cur.Revision); err != nil {
		return apiv1.ShareMember{}, false, withField(err, p.field)
	}
	if cur.Role == m.Role && cur.Path == m.Path && cur.Paused == m.Paused && cur.OS == m.OS {
		return *cur, false, nil
	}
	m.Revision = cur.Revision + 1
	if err := m.Validate(); err != nil {
		return m, false, withField(err, p.field)
	}
	_, err = tx.Update(apiv1.ResourceShareMember, id, cur.Revision, mustJSON(m), store.Change{Actor: actor,
		Summary: "share membership of node " + n.ID + " changed", EventData: data})
	return m, err == nil, err
}

// remove deletes node's membership of share at expected (force: any).
// Removing a membership stops syncing that folder; files stay on the node.
func remove(tx *store.Tx, actor apiv1.Actor, shareID, nodeID string, expected uint64, force bool) (bool, error) {
	id := apiv1.ShareMemberID(nodeID, shareID)
	res, err := tx.Get(apiv1.ResourceShareMember, id)
	if err != nil {
		if force && apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return false, nil
		}
		return false, err
	}
	if force {
		expected = res.Revision
	}
	if err := apiv1.CheckRevision(apiv1.ResourceShareMember, id, expected, res.Revision); err != nil {
		return false, err
	}
	_, err = tx.Delete(apiv1.ResourceShareMember, id, expected, store.Change{Actor: actor,
		Summary: "node " + nodeID + " removed from share", EventData: mustJSON(map[string]any{"share_id": shareID, "node_id": nodeID})})
	return err == nil, err
}

// PutMember creates (expected 0) or replaces (expected = current revision)
// node's membership of share.
func (s *Service) PutMember(ctx context.Context, actor apiv1.Actor, shareID, nodeID string, expected uint64, req apiv1.ShareMemberRequest) (apiv1.ShareMember, error) {
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return apiv1.ShareMember{}, err
	}
	if err := validID(nodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return apiv1.ShareMember{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ShareMember{}, err
	}
	var (
		m       apiv1.ShareMember
		changed bool
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		if _, err := loadShare(&tx.ReadTx, shareID); err != nil {
			return err
		}
		m, changed, err = put(tx, actor, placement{shareID: shareID, nodeID: nodeID, role: req.Role, path: req.Path, paused: req.Paused}, expected, false)
		return err
	})
	if err != nil {
		return apiv1.ShareMember{}, err
	}
	if changed {
		s.changed()
	}
	return s.withStatus(m), nil
}

// DeleteMember removes node's membership of share at revision expected.
// Removing a membership stops syncing that folder; files stay on the node.
func (s *Service) DeleteMember(ctx context.Context, actor apiv1.Actor, shareID, nodeID string, expected uint64) error {
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return err
	}
	if err := validID(nodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return err
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		_, err := remove(tx, actor, shareID, nodeID, expected, false)
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

// PauseMember pauses or resumes one membership's transfers (If-Match on
// the membership revision).
func (s *Service) PauseMember(ctx context.Context, actor apiv1.Actor, shareID, nodeID string, expected uint64, p apiv1.SharePause) (apiv1.ShareMember, error) {
	cur, err := s.GetMember(ctx, shareID, nodeID)
	if err != nil {
		return apiv1.ShareMember{}, err
	}
	// PutMember re-checks expected in its transaction, so a concurrent
	// role or path change is never overwritten with this stale copy.
	return s.PutMember(ctx, actor, shareID, nodeID, expected, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: cur.Role, Path: cur.Path, Paused: p.Paused})
}

// Assign applies a ShareAssignment in one transaction: every listed node
// gets (or keeps) the membership, removed nodes lose it. Any invalid or
// overlapping path rejects the whole request.
func (s *Service) Assign(ctx context.Context, actor apiv1.Actor, shareID string, a apiv1.ShareAssignment) (apiv1.ShareAssignmentResult, error) {
	res := apiv1.ShareAssignmentResult{Schema: apiv1.SchemaShareAssignmentResult, ShareID: shareID, Members: []apiv1.ShareMember{}, Removed: []string{}}
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return res, err
	}
	st, err := s.store()
	if err != nil {
		return res, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if _, err := loadShare(&tx.ReadTx, shareID); err != nil {
			return err
		}
		// Removals first, so a folder can move between memberships in one
		// request without a transient overlap.
		for _, id := range a.Remove {
			ok, err := remove(tx, actor, shareID, id, 0, true)
			if err != nil {
				return err
			}
			if ok {
				res.Removed = append(res.Removed, id)
			}
		}
		for i, it := range a.Assign {
			m, changed, err := put(tx, actor, placement{shareID: shareID, nodeID: it.NodeID, role: it.Role, path: it.Path,
				paused: it.Paused, field: fmt.Sprintf("assign[%d].", i)}, 0, true)
			if err != nil {
				return err
			}
			if changed {
				res.Members = append(res.Members, m)
			}
		}
		return nil
	})
	if err != nil {
		return apiv1.ShareAssignmentResult{}, err
	}
	if len(res.Members)+len(res.Removed) > 0 {
		s.changed()
	}
	for i := range res.Members {
		res.Members[i] = s.withStatus(res.Members[i])
	}
	return res, nil
}

// GetMember returns node's membership of share with its live status.
func (s *Service) GetMember(ctx context.Context, shareID, nodeID string) (m apiv1.ShareMember, err error) {
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return m, err
	}
	if err := validID(nodeID, apiv1.PrefixNode, "node_id"); err != nil {
		return m, err
	}
	st, err := s.store()
	if err != nil {
		return m, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceShareMember, apiv1.ShareMemberID(nodeID, shareID))
		if err != nil {
			return err
		}
		m, err = decodeMember(res)
		return err
	})
	if err != nil {
		return m, err
	}
	return s.withStatus(m), nil
}

// ListMembers pages share's members by node ID (after = last node ID).
func (s *Service) ListMembers(ctx context.Context, shareID, after string, limit int) ([]apiv1.ShareMember, string, error) {
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return nil, "", err
	}
	if after != "" {
		if err := validID(after, apiv1.PrefixNode, "after"); err != nil {
			return nil, "", err
		}
	}
	st, err := s.store()
	if err != nil {
		return nil, "", err
	}
	limit = pageLimit(limit)
	var out []apiv1.ShareMember
	err = st.View(ctx, func(r *store.ReadTx) error {
		if _, err := loadShare(r, shareID); err != nil {
			return err
		}
		start := ""
		if after != "" {
			start = apiv1.ShareMemberID(after, "\xff") // past every key of node after
		}
		suffix := "." + shareID
		return listAll(r, apiv1.ResourceShareMember, start, func(res store.Resource) (bool, error) {
			if !strings.HasSuffix(res.ID, suffix) {
				return true, nil
			}
			m, err := decodeMember(res)
			if err != nil {
				return false, err
			}
			out = append(out, m)
			return len(out) < limit, nil
		})
	})
	if err != nil {
		return nil, "", err
	}
	cursor := ""
	if len(out) == limit {
		cursor = out[len(out)-1].NodeID
	}
	return s.withStatuses(out), cursor, nil
}

// ListNodeMembers returns every membership of node id.
func (s *Service) ListNodeMembers(ctx context.Context, nodeID string) ([]apiv1.ShareMember, error) {
	if err := validID(nodeID, apiv1.PrefixNode, "id"); err != nil {
		return nil, err
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.ShareMember
	err = st.View(ctx, func(r *store.ReadTx) error {
		if _, err := r.Get(apiv1.ResourceNode, nodeID); err != nil {
			return err
		}
		out, err = nodeMembers(r, nodeID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.withStatuses(out), nil
}

// withStatus fills in the node's last report for m.
func (s *Service) withStatus(m apiv1.ShareMember) apiv1.ShareMember {
	var (
		reps map[string]apiv1.ShareReport
		at   time.Time
	)
	if s.opts.Reports != nil {
		reps, at = s.opts.Reports.ShareReports(m.NodeID)
	}
	m.Status = status(m, reps, at)
	return m
}

func (s *Service) withStatuses(ms []apiv1.ShareMember) []apiv1.ShareMember {
	cache := map[string]struct {
		reps map[string]apiv1.ShareReport
		at   time.Time
	}{}
	for i, m := range ms {
		c, ok := cache[m.NodeID]
		if !ok && s.opts.Reports != nil {
			c.reps, c.at = s.opts.Reports.ShareReports(m.NodeID)
			cache[m.NodeID] = c
		}
		ms[i].Status = status(m, c.reps, c.at)
	}
	return ms
}

func status(m apiv1.ShareMember, reps map[string]apiv1.ShareReport, at time.Time) *apiv1.ShareMemberStatus {
	st := &apiv1.ShareMemberStatus{State: apiv1.MemberPending}
	if at.IsZero() {
		st.Message = "node has not reported since the controller started"
		return st
	}
	r, ok := reps[m.ShareID]
	t := at
	st.ReportedAt = &t
	switch {
	case !ok:
		st.Message = "node has not applied this membership yet"
	case r.MemberRevision != m.Revision:
		st.ReportedRevision = r.MemberRevision
		st.Message = fmt.Sprintf("node reported on revision %d; waiting for revision %d", r.MemberRevision, m.Revision)
	default:
		st.State, st.Message, st.ReportedRevision = r.State, r.Message, r.MemberRevision
	}
	if ok {
		st.Writable, st.WritableRoot = r.Writable, r.WritableRoot
	}
	return st
}

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	}
	return n
}

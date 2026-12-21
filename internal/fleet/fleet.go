// Package fleet is the controller's fleet management API (card 23): a
// filtered, paginated server inventory joining nodes with their live
// health and share counts, bulk node operations with per-node revision
// checks, and decommissioning. It owns no state; nodes stay in the store
// and every change goes through the owning service (enroll for membership,
// control for delivery, maintenance and placement labels, shares for
// memberships), so audit events and invariants stay in one place.
package fleet

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/control"
	"eridian/internal/store"
)

// Control is the part of control.Service the fleet uses.
type Control interface {
	HealthFor(nodes []apiv1.NodeIdentity) []apiv1.NodeHealth
	SetDelivery(ctx context.Context, actor apiv1.Actor, id string, expected uint64, d apiv1.NodeDelivery) (apiv1.NodeIdentity, error)
	SetMaintenance(ctx context.Context, actor apiv1.Actor, id string, expected uint64, m apiv1.NodeMaintenance) (apiv1.NodeIdentity, error)
	SetAssignment(ctx context.Context, actor apiv1.Actor, id string, expected uint64, a apiv1.NodeAssignment) (apiv1.NodeIdentity, error)
	Reconcile(ctx context.Context) error
	Notify()
}

// Membership is the part of enroll.Service the fleet uses.
type Membership interface {
	Approve(ctx context.Context, actor apiv1.Actor, id string, expected uint64, fingerprint string) (apiv1.NodeIdentity, error)
	Revoke(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.NodeIdentity, error)
	Decommission(ctx context.Context, actor apiv1.Actor, id string, expected uint64, reason string) (apiv1.NodeIdentity, error)
}

// Shares is the part of shares.Service the fleet uses.
type Shares interface {
	ListNodeMembers(ctx context.Context, nodeID string) ([]apiv1.ShareMember, error)
	DeleteMember(ctx context.Context, actor apiv1.Actor, shareID, nodeID string, expected uint64) error
}

// Options configure a Service.
type Options struct {
	Logger *slog.Logger
}

// Service serves the fleet API.
type Service struct {
	src auth.StoreSource
	ctl Control
	en  Membership
	sh  Shares
	log *slog.Logger
}

// New returns a Service.
func New(src auth.StoreSource, ctl Control, en Membership, sh Shares, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{src: src, ctl: ctl, en: en, sh: sh, log: opts.Logger}
}

func (s *Service) store() (*store.Store, error) {
	select {
	case <-s.src.Ready():
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

// listAll visits every live resource of kind in ID order.
func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) error) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			if err := fn(res); err != nil {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// snapshot is one consistent read of nodes and share memberships.
type snapshot struct {
	nodes   []apiv1.NodeIdentity
	shares  map[string]int             // node ID -> memberships
	byShare map[string]map[string]bool // share ID -> node IDs
}

func (s *Service) read(ctx context.Context) (snapshot, error) {
	st, err := s.store()
	if err != nil {
		return snapshot{}, err
	}
	sn := snapshot{shares: map[string]int{}, byShare: map[string]map[string]bool{}}
	err = st.View(ctx, func(r *store.ReadTx) error {
		if err := listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
			var n apiv1.NodeIdentity
			if err := json.Unmarshal(res.Data, &n); err != nil {
				return apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
			}
			n.Revision = res.Revision
			sn.nodes = append(sn.nodes, n)
			return nil
		}); err != nil {
			return err
		}
		return listAll(r, apiv1.ResourceShareMember, func(res store.Resource) error {
			var m apiv1.ShareMember
			if err := json.Unmarshal(res.Data, &m); err != nil {
				return apiv1.Wrap(apiv1.CodeInternal, err, "decode share member")
			}
			sn.shares[m.NodeID]++
			if sn.byShare[m.ShareID] == nil {
				sn.byShare[m.ShareID] = map[string]bool{}
			}
			sn.byShare[m.ShareID][m.NodeID] = true
			return nil
		})
	})
	return sn, err
}

// sortKey orders the inventory by name (case-insensitive), then ID.
func sortKey(n apiv1.NodeIdentity) string { return strings.ToLower(n.Name) + "\x00" + n.ID }

func encodeCursor(key string) string { return base64.RawURLEncoding.EncodeToString([]byte(key)) }

func decodeCursor(c string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || !strings.Contains(string(b), "\x00") {
		return "", apiv1.NewError(apiv1.CodeInvalidArgument, "malformed cursor").WithField("after")
	}
	return string(b), nil
}

func matches(q apiv1.FleetQuery, n apiv1.NodeIdentity, h apiv1.NodeHealth, sn snapshot) bool {
	if q.Membership == "" {
		if n.Membership == apiv1.MembershipDecommissioned {
			return false
		}
	} else if n.Membership != q.Membership {
		return false
	}
	switch {
	case q.SiteID == apiv1.FleetSiteNone && n.SiteID != "",
		q.SiteID != "" && q.SiteID != apiv1.FleetSiteNone && n.SiteID != q.SiteID,
		q.GroupID != "" && !slices.Contains(n.GroupIDs, q.GroupID),
		q.ShareID != "" && !sn.byShare[q.ShareID][n.ID],
		q.Delivery != "" && n.Delivery != q.Delivery,
		q.Maintenance != nil && n.Maintenance != *q.Maintenance,
		q.Connectivity != "" && h.Connectivity != q.Connectivity,
		q.Role != "" && !slices.Contains(n.Roles, q.Role),
		q.Version != "" && n.Version != q.Version,
		q.OS != "" && n.Platform.OS != q.OS,
		q.Reach != "" && reachOf(h) != q.Reach:
		return false
	}
	if q.Q != "" {
		needle := strings.ToLower(q.Q)
		hay := strings.ToLower(n.Name + "\n" + n.Hostname + "\n" + n.ID + "\n" + n.Fingerprint + "\n" + n.PeerAddress)
		if !strings.Contains(hay, needle) {
			return false
		}
	}
	return true
}

func count(c *apiv1.FleetCounts, n apiv1.NodeIdentity, h apiv1.NodeHealth) {
	switch n.Membership {
	case apiv1.MembershipDecommissioned:
		c.Decommissioned++
		return
	case apiv1.MembershipPending:
		c.Pending++
	case apiv1.MembershipApproved:
		c.Approved++
	case apiv1.MembershipRevoked:
		c.Revoked++
	}
	switch n.Delivery {
	case apiv1.DeliveryHeld:
		c.Held++
	case apiv1.DeliveryActive:
		c.Active++
	case apiv1.DeliveryDraining:
		c.Draining++
	}
	if n.Maintenance {
		c.Maintenance++
	}
	switch h.Connectivity {
	case apiv1.ConnOnline:
		c.Online++
	case apiv1.ConnStale:
		c.Stale++
	case apiv1.ConnOffline:
		c.Offline++
	default:
		c.Unknown++
	}
	if reachOf(h) == apiv1.ReachControllerDials {
		c.ControllerDials++
	} else {
		c.NodeDials++
	}
}

// reachOf is h's reach mode; node_dials when unset.
func reachOf(h apiv1.NodeHealth) apiv1.ReachMode {
	if h.ReachMode == "" {
		return apiv1.ReachNodeDials
	}
	return h.ReachMode
}

// List returns one page of the inventory. Filtering happens before the
// page is cut, so every page but the last is full and Matching counts the
// whole result.
func (s *Service) List(ctx context.Context, q apiv1.FleetQuery, after string, limit int) (apiv1.FleetPage, error) {
	if err := q.Validate(); err != nil {
		return apiv1.FleetPage{}, err
	}
	switch {
	case limit <= 0:
		limit = apiv1.DefaultFleetPage
	case limit > apiv1.MaxFleetPage:
		limit = apiv1.MaxFleetPage
	}
	var afterKey string
	if after != "" {
		k, err := decodeCursor(after)
		if err != nil {
			return apiv1.FleetPage{}, err
		}
		afterKey = k
	}
	sn, err := s.read(ctx)
	if err != nil {
		return apiv1.FleetPage{}, err
	}
	health := s.ctl.HealthFor(sn.nodes)
	p := apiv1.FleetPage{Schema: apiv1.SchemaFleetPage, Items: []apiv1.FleetNode{}, Versions: []string{}}
	type row struct {
		key string
		i   int
	}
	var rows []row
	versions := map[string]bool{}
	for i, n := range sn.nodes {
		h := health[i]
		count(&p.Counts, n, h)
		if n.Membership != apiv1.MembershipDecommissioned {
			p.Total++
			if n.Version != "" {
				versions[n.Version] = true
			}
		}
		if matches(q, n, h, sn) {
			rows = append(rows, row{sortKey(n), i})
		}
	}
	p.Matching = len(rows)
	for v := range versions {
		p.Versions = append(p.Versions, v)
	}
	slices.Sort(p.Versions)
	slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(a.key, b.key) })
	start := 0
	if afterKey != "" {
		start, _ = slices.BinarySearchFunc(rows, afterKey, func(r row, k string) int { return cmp.Compare(r.key, k) })
		if start < len(rows) && rows[start].key == afterKey {
			start++
		}
	}
	end := min(start+limit, len(rows))
	for _, r := range rows[start:end] {
		n := sn.nodes[r.i]
		p.Items = append(p.Items, apiv1.FleetNode{Schema: apiv1.SchemaFleetNode, Node: n, Health: health[r.i], Shares: sn.shares[n.ID]})
	}
	if end < len(rows) && end > start {
		p.NextCursor = encodeCursor(rows[end-1].key)
	}
	return p, nil
}

// Decommission permanently removes node id at revision expected (delivery
// must be held), then deletes its share memberships. It reports how many
// memberships were removed; a failed removal is reported in detail, the
// decommission itself stands.
func (s *Service) Decommission(ctx context.Context, actor apiv1.Actor, id string, expected uint64, reason string) (apiv1.NodeIdentity, string, error) {
	n, err := s.en.Decommission(ctx, actor, id, expected, reason)
	if err != nil {
		return n, "", err
	}
	members, err := s.sh.ListNodeMembers(ctx, id)
	if err != nil {
		return n, "share memberships not removed: " + apiv1.Envelope(err).Error.Message, nil
	}
	removed, failed := 0, 0
	for _, m := range members {
		if err := s.sh.DeleteMember(ctx, actor, m.ShareID, id, m.Revision); err != nil {
			failed++
			s.log.Warn("share membership of decommissioned node not removed", "node", id, "share", m.ShareID, "err", err)
			continue
		}
		removed++
	}
	detail := ""
	switch {
	case failed > 0:
		detail = fmt.Sprintf("removed %d share memberships; %d could not be removed", removed, failed)
	case removed > 0:
		detail = fmt.Sprintf("removed %d share memberships", removed)
	}
	return n, detail, nil
}

// Apply runs a bulk action. Nodes are changed one at a time in request
// order, each with its own revision check and audit event; failures are
// reported per node. Snapshots are rebuilt once at the end.
func (s *Service) Apply(ctx context.Context, actor apiv1.Actor, a apiv1.FleetAction) (apiv1.FleetActionResult, error) {
	if err := a.Validate(); err != nil {
		return apiv1.FleetActionResult{}, err
	}
	if _, err := s.store(); err != nil {
		return apiv1.FleetActionResult{}, err
	}
	res := apiv1.FleetActionResult{Schema: apiv1.SchemaFleetActionResult, Action: a.Action, Items: make([]apiv1.FleetActionItem, 0, len(a.Nodes))}
	bctx := control.WithBatch(ctx)
	for _, t := range a.Nodes {
		item := apiv1.FleetActionItem{ID: t.ID}
		if err := ctx.Err(); err != nil {
			item.Error = apiv1.Envelope(err).Error
			res.Items = append(res.Items, item)
			res.Failed++
			continue
		}
		n, detail, err := s.applyOne(bctx, actor, a, t)
		if err != nil {
			item.Error = apiv1.Envelope(err).Error
			res.Failed++
		} else {
			item.OK, item.Changed, item.Revision, item.Detail = true, n.Revision != t.Revision, n.Revision, detail
			res.Succeeded++
		}
		res.Items = append(res.Items, item)
	}
	if err := s.ctl.Reconcile(context.WithoutCancel(ctx)); err != nil {
		s.log.Warn("snapshot reconcile after bulk action failed; will retry", "err", err)
		s.ctl.Notify()
	}
	s.log.Info("fleet bulk action", "action", a.Action, "nodes", len(a.Nodes), "succeeded", res.Succeeded, "failed", res.Failed,
		"actor", actor.ID)
	return res, nil
}

func (s *Service) applyOne(ctx context.Context, actor apiv1.Actor, a apiv1.FleetAction, t apiv1.FleetActionTarget) (apiv1.NodeIdentity, string, error) {
	switch a.Action {
	case apiv1.FleetApprove:
		n, err := s.en.Approve(ctx, actor, t.ID, t.Revision, t.Fingerprint)
		return n, "", err
	case apiv1.FleetRevoke:
		n, err := s.en.Revoke(ctx, actor, t.ID, t.Revision)
		return n, "", err
	case apiv1.FleetDecommission:
		return s.Decommission(ctx, actor, t.ID, t.Revision, a.Reason)
	case apiv1.FleetRelease, apiv1.FleetHold, apiv1.FleetDrain:
		d := map[apiv1.FleetActionKind]apiv1.DeliveryState{
			apiv1.FleetRelease: apiv1.DeliveryActive, apiv1.FleetHold: apiv1.DeliveryHeld, apiv1.FleetDrain: apiv1.DeliveryDraining,
		}[a.Action]
		n, err := s.ctl.SetDelivery(ctx, actor, t.ID, t.Revision, apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: d, Reason: a.Reason})
		return n, "", err
	case apiv1.FleetMaintenanceOn, apiv1.FleetMaintenanceOff:
		n, err := s.ctl.SetMaintenance(ctx, actor, t.ID, t.Revision, apiv1.NodeMaintenance{Schema: apiv1.SchemaNodeMaintenance,
			Maintenance: a.Action == apiv1.FleetMaintenanceOn, Reason: a.Reason})
		return n, "", err
	case apiv1.FleetSetSite, apiv1.FleetAddGroup, apiv1.FleetRemoveGroup:
		cur, err := s.node(ctx, t.ID)
		if err != nil {
			return cur, "", err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceNode, t.ID, t.Revision, cur.Revision); err != nil {
			return cur, "", err
		}
		asg := apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: cur.SiteID, GroupIDs: slices.Clone(cur.GroupIDs)}
		switch a.Action {
		case apiv1.FleetSetSite:
			asg.SiteID = a.SiteID
		case apiv1.FleetAddGroup:
			if !slices.Contains(asg.GroupIDs, a.GroupID) {
				if len(asg.GroupIDs) >= apiv1.MaxNodeGroups {
					return cur, "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "node already has %d groups", apiv1.MaxNodeGroups)
				}
				asg.GroupIDs = append(asg.GroupIDs, a.GroupID)
			}
		case apiv1.FleetRemoveGroup:
			asg.GroupIDs = slices.DeleteFunc(asg.GroupIDs, func(g string) bool { return g == a.GroupID })
		}
		if asg.GroupIDs == nil {
			asg.GroupIDs = []string{}
		}
		n, err := s.ctl.SetAssignment(ctx, actor, t.ID, t.Revision, asg)
		return n, "", err
	}
	return apiv1.NodeIdentity{}, "", apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown action %q", a.Action)
}

func (s *Service) node(ctx context.Context, id string) (apiv1.NodeIdentity, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	var n apiv1.NodeIdentity
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceNode, id)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(res.Data, &n); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
		}
		n.Revision = res.Revision
		return nil
	})
	return n, err
}

package control

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// label is the shared shape of apiv1.Site and apiv1.Group. City, Latitude
// and Longitude are a site's location override (never set on groups).
type label struct {
	Schema      string   `json:"schema"`
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	City        string   `json:"city,omitempty"`
	Latitude    *float64 `json:"latitude,omitempty"`
	Longitude   *float64 `json:"longitude,omitempty"`
	// Exposure of a site's edges (card PD3; never set on groups).
	Exposure apiv1.Exposure `json:"exposure,omitempty"`
	Revision uint64         `json:"revision"`
}

// labelFields are the writable fields of a label.
type labelFields struct {
	name, desc, city string
	lat, lon         *float64
	exposure         apiv1.Exposure
}

func siteFields(r apiv1.SiteRequest) labelFields {
	return labelFields{name: r.Name, desc: r.Description, city: r.City, lat: r.Latitude, lon: r.Longitude, exposure: r.Exposure}
}

func (l label) site() apiv1.Site {
	return apiv1.Site{Schema: l.Schema, ID: l.ID, Name: l.Name, Description: l.Description, City: l.City,
		Latitude: l.Latitude, Longitude: l.Longitude, Exposure: l.Exposure, Revision: l.Revision}
}

func (l label) group() apiv1.Group {
	return apiv1.Group{Schema: l.Schema, ID: l.ID, Name: l.Name, Description: l.Description, Revision: l.Revision}
}

func decodeLabel(res store.Resource) (label, error) {
	var l label
	if err := json.Unmarshal(res.Data, &l); err != nil {
		return l, apiv1.Wrap(apiv1.CodeInternal, err, "decode "+string(res.Kind))
	}
	l.Revision = res.Revision
	return l, nil
}

func decodeNode(res store.Resource) (apiv1.NodeIdentity, error) {
	var n apiv1.NodeIdentity
	if err := json.Unmarshal(res.Data, &n); err != nil {
		return n, apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
	}
	n.Revision = res.Revision
	return n, nil
}

func loadNode(r *store.ReadTx, id string) (apiv1.NodeIdentity, error) {
	res, err := r.Get(apiv1.ResourceNode, id)
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	return decodeNode(res)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// labelKind describes sites or groups for the shared CRUD code.
type labelKind struct {
	kind   apiv1.ResourceKind
	prefix string
	schema string
	uses   func(apiv1.NodeIdentity, string) bool // node n references id
}

var (
	siteKind = labelKind{apiv1.ResourceSite, apiv1.PrefixSite, apiv1.SchemaSite,
		func(n apiv1.NodeIdentity, id string) bool { return n.SiteID == id }}
	groupKind = labelKind{apiv1.ResourceGroup, apiv1.PrefixGroup, apiv1.SchemaGroup,
		func(n apiv1.NodeIdentity, id string) bool {
			for _, g := range n.GroupIDs {
				if g == id {
					return true
				}
			}
			return false
		}}
)

func (s *Service) createLabel(ctx context.Context, k labelKind, actor apiv1.Actor, f labelFields) (label, error) {
	st, err := s.store()
	if err != nil {
		return label{}, err
	}
	l := label{Schema: k.schema, ID: apiv1.NewID(k.prefix), Name: f.name, Description: f.desc, City: f.city,
		Latitude: f.lat, Longitude: f.lon, Exposure: f.exposure, Revision: 1}
	name := f.name
	err = st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Create(k.kind, l.ID, mustJSON(l), store.Change{Actor: actor, Summary: string(k.kind) + " created",
			EventData: mustJSON(map[string]any{"name": name})})
		return err
	})
	return l, err
}

func (s *Service) getLabel(ctx context.Context, k labelKind, id string) (l label, err error) {
	if err := apiv1.ValidateID(id, k.prefix); err != nil {
		return l, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return l, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(k.kind, id)
		if err != nil {
			return err
		}
		l, err = decodeLabel(res)
		return err
	})
	return l, err
}

func (s *Service) listLabels(ctx context.Context, k labelKind, after string, limit int) ([]label, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []label
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.List(k.kind, after, limit)
		if err != nil {
			return err
		}
		for _, x := range res {
			l, err := decodeLabel(x)
			if err != nil {
				return err
			}
			out = append(out, l)
		}
		return nil
	})
	return out, err
}

func (s *Service) updateLabel(ctx context.Context, k labelKind, actor apiv1.Actor, id string, expected uint64, f labelFields) (label, error) {
	name := f.name
	if err := apiv1.ValidateID(id, k.prefix); err != nil {
		return label{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return label{}, err
	}
	var l label
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(k.kind, id)
		if err != nil {
			return err
		}
		if l, err = decodeLabel(res); err != nil {
			return err
		}
		if err := apiv1.CheckRevision(k.kind, id, expected, l.Revision); err != nil {
			return err
		}
		l.Name, l.Description, l.Revision = f.name, f.desc, l.Revision+1
		l.City, l.Latitude, l.Longitude, l.Exposure = f.city, f.lat, f.lon, f.exposure
		_, err = tx.Update(k.kind, id, expected, mustJSON(l), store.Change{Actor: actor, Summary: string(k.kind) + " updated",
			EventData: mustJSON(map[string]any{"name": name})})
		return err
	})
	if err == nil {
		s.reconcileAfterWrite(ctx)
	}
	return l, err
}

// deleteLabel removes an unused site or group.
func (s *Service) deleteLabel(ctx context.Context, k labelKind, actor apiv1.Actor, id string, expected uint64) error {
	if err := apiv1.ValidateID(id, k.prefix); err != nil {
		return err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(k.kind, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(k.kind, id, expected, res.Revision); err != nil {
			return err
		}
		users := 0
		if err := listAll(&tx.ReadTx, apiv1.ResourceNode, func(r store.Resource) error {
			n, err := decodeNode(r)
			if err == nil && k.uses(n, id) {
				users++
			}
			return err
		}); err != nil {
			return err
		}
		if users > 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s %s still has %d node(s); reassign them first", k.kind, id, users).
				WithDetail("nodes", strconv.Itoa(users))
		}
		_, err = tx.Delete(k.kind, id, expected, store.Change{Actor: actor, Summary: string(k.kind) + " deleted"})
		return err
	})
}

// CreateSite, GetSite, ListSites, UpdateSite, DeleteSite manage sites.
// Responses carry the resolved location and shares_affected.
func (s *Service) CreateSite(ctx context.Context, actor apiv1.Actor, req apiv1.SiteRequest) (apiv1.Site, error) {
	l, err := s.createLabel(ctx, siteKind, actor, siteFields(req))
	if err != nil {
		return l.site(), err
	}
	return s.decorateSites(ctx, []apiv1.Site{l.site()})[0], nil
}

func (s *Service) GetSite(ctx context.Context, id string) (apiv1.Site, error) {
	l, err := s.getLabel(ctx, siteKind, id)
	if err != nil {
		return l.site(), err
	}
	return s.decorateSites(ctx, []apiv1.Site{l.site()})[0], nil
}

func (s *Service) ListSites(ctx context.Context, after string, limit int) ([]apiv1.Site, error) {
	ls, err := s.listLabels(ctx, siteKind, after, limit)
	out := make([]apiv1.Site, len(ls))
	for i, l := range ls {
		out[i] = l.site()
	}
	if err != nil {
		return out, err
	}
	return s.decorateSites(ctx, out), nil
}

func (s *Service) UpdateSite(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.SiteRequest) (apiv1.Site, error) {
	l, err := s.updateLabel(ctx, siteKind, actor, id, expected, siteFields(req))
	if err != nil {
		return l.site(), err
	}
	return s.decorateSites(ctx, []apiv1.Site{l.site()})[0], nil
}

// decorateSites resolves each site's location (override or built-in) and
// counts the distinct shares with a membership on its stale or offline
// nodes (as last reported by those nodes). A store error leaves the count
// out.
func (s *Service) decorateSites(ctx context.Context, sites []apiv1.Site) []apiv1.Site {
	for i := range sites {
		sites[i] = sites[i].WithLocation()
	}
	st, err := s.store()
	if err != nil {
		return sites
	}
	bySite := map[string][]string{} // site -> node IDs
	if st.View(ctx, func(r *store.ReadTx) error {
		return listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
			n, err := decodeNode(res)
			if err == nil && n.SiteID != "" && n.Membership != apiv1.MembershipDecommissioned {
				bySite[n.SiteID] = append(bySite[n.SiteID], n.ID)
			}
			return err
		})
	}) != nil {
		return sites
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range sites {
		affected := map[string]bool{}
		for _, id := range bySite[sites[i].ID] {
			ns := s.nodes[id]
			if ns == nil || (ns.conn != apiv1.ConnStale && ns.conn != apiv1.ConnOffline) {
				continue
			}
			for sh := range ns.shares {
				affected[sh] = true
			}
		}
		sites[i].SharesAffected = len(affected)
	}
	return sites
}

func (s *Service) DeleteSite(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	return s.deleteLabel(ctx, siteKind, actor, id, expected)
}

func groupFields(r apiv1.GroupRequest) labelFields {
	return labelFields{name: r.Name, desc: r.Description}
}

// CreateGroup, GetGroup, ListGroups, UpdateGroup, DeleteGroup manage groups.
func (s *Service) CreateGroup(ctx context.Context, actor apiv1.Actor, req apiv1.GroupRequest) (apiv1.Group, error) {
	l, err := s.createLabel(ctx, groupKind, actor, groupFields(req))
	return l.group(), err
}

func (s *Service) GetGroup(ctx context.Context, id string) (apiv1.Group, error) {
	l, err := s.getLabel(ctx, groupKind, id)
	return l.group(), err
}

func (s *Service) ListGroups(ctx context.Context, after string, limit int) ([]apiv1.Group, error) {
	ls, err := s.listLabels(ctx, groupKind, after, limit)
	out := make([]apiv1.Group, len(ls))
	for i, l := range ls {
		out[i] = l.group()
	}
	return out, err
}

func (s *Service) UpdateGroup(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.GroupRequest) (apiv1.Group, error) {
	l, err := s.updateLabel(ctx, groupKind, actor, id, expected, groupFields(req))
	return l.group(), err
}

func (s *Service) DeleteGroup(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	return s.deleteLabel(ctx, groupKind, actor, id, expected)
}

// ---- node state changes ----

// updateNode applies mutate to node id at revision expected and appends
// the event it returns. mutate returning a nil event means no change: the
// node is returned as is, without a new revision.
func (s *Service) updateNode(ctx context.Context, actor apiv1.Actor, id string, expected uint64, summary string,
	mutate func(r *store.ReadTx, n *apiv1.NodeIdentity) (*apiv1.Event, error)) (apiv1.NodeIdentity, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
		return apiv1.NodeIdentity{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	var n apiv1.NodeIdentity
	changed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		if n, err = loadNode(&tx.ReadTx, id); err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceNode, id, expected, n.Revision); err != nil {
			return err
		}
		ev, err := mutate(&tx.ReadTx, &n)
		if err != nil || ev == nil {
			return err
		}
		changed = true
		n.Revision = expected + 1
		if err := n.Validate(); err != nil {
			return apiv1.Wrap(apiv1.CodeFailedPrecondition, err, err.Error())
		}
		if _, err := tx.Update(apiv1.ResourceNode, id, expected, mustJSON(n), store.Change{Actor: actor, Summary: summary,
			EventData: ev.Data}); err != nil {
			return err
		}
		ev.Revision = n.Revision
		_, err = tx.Append(*ev)
		return err
	})
	if err == nil && changed {
		s.reconcileAfterWrite(ctx)
	}
	return n, err
}

type batchKey struct{}

// WithBatch marks ctx as one write of a bulk change (card 23): node writes
// made with it skip the immediate snapshot rebuild, which costs a pass over
// every node. The caller must call Reconcile (or Notify) once the batch
// ends.
func WithBatch(ctx context.Context) context.Context { return context.WithValue(ctx, batchKey{}, true) }

// reconcileAfterWrite publishes a write's effect at once so the response
// and the waiting polls agree; Run retries on failure.
func (s *Service) reconcileAfterWrite(ctx context.Context) {
	if ctx.Value(batchKey{}) != nil {
		return
	}
	if err := s.reconcileCovering(context.WithoutCancel(ctx)); err != nil {
		s.log.Warn("snapshot reconcile after write failed; will retry", "err", err)
		s.Notify()
	}
}

func liveNode(n *apiv1.NodeIdentity) error {
	if n.Membership == apiv1.MembershipRevoked || n.Membership == apiv1.MembershipDecommissioned {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node is %s", n.Membership).WithDetail("membership", string(n.Membership))
	}
	return nil
}

// SetAssignment sets node id's site and groups; every referenced site and
// group must exist.
func (s *Service) SetAssignment(ctx context.Context, actor apiv1.Actor, id string, expected uint64, a apiv1.NodeAssignment) (apiv1.NodeIdentity, error) {
	return s.updateNode(ctx, actor, id, expected, "site and group membership changed", func(r *store.ReadTx, n *apiv1.NodeIdentity) (*apiv1.Event, error) {
		if err := liveNode(n); err != nil {
			return nil, err
		}
		if a.SiteID != "" {
			if _, err := r.Get(apiv1.ResourceSite, a.SiteID); err != nil {
				return nil, apiv1.Wrap(apiv1.CodeFailedPrecondition, err, "site "+a.SiteID+" does not exist").WithField("site_id")
			}
		}
		for _, g := range a.GroupIDs {
			if _, err := r.Get(apiv1.ResourceGroup, g); err != nil {
				return nil, apiv1.Wrap(apiv1.CodeFailedPrecondition, err, "group "+g+" does not exist").WithField("group_ids")
			}
		}
		groups := a.GroupIDs
		if len(groups) == 0 {
			groups = nil
		}
		if n.SiteID == a.SiteID && slicesEqual(n.GroupIDs, groups) {
			return nil, nil
		}
		prevSite, prevGroups := n.SiteID, n.GroupIDs
		n.SiteID, n.GroupIDs = a.SiteID, groups
		ev := nodeEvent("node.assignment_changed", actor, n.ID, map[string]any{
			"site_id": a.SiteID, "group_ids": groups, "previous_site_id": prevSite, "previous_group_ids": prevGroups})
		return &ev, nil
	})
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// SetMaintenance switches maintenance mode. Replication continues; lookups
// stop selecting the node.
func (s *Service) SetMaintenance(ctx context.Context, actor apiv1.Actor, id string, expected uint64, m apiv1.NodeMaintenance) (apiv1.NodeIdentity, error) {
	return s.updateNode(ctx, actor, id, expected, "maintenance changed", func(_ *store.ReadTx, n *apiv1.NodeIdentity) (*apiv1.Event, error) {
		if err := liveNode(n); err != nil {
			return nil, err
		}
		if n.Maintenance == m.Maintenance {
			return nil, nil
		}
		n.Maintenance = m.Maintenance
		ev := nodeEvent("node.maintenance_changed", actor, n.ID, map[string]any{"maintenance": m.Maintenance, "reason": m.Reason})
		return &ev, nil
	})
}

// SetDelivery changes delivery: only approved nodes may become active,
// only active nodes can drain, any node can be held.
func (s *Service) SetDelivery(ctx context.Context, actor apiv1.Actor, id string, expected uint64, d apiv1.NodeDelivery) (apiv1.NodeIdentity, error) {
	return s.updateNode(ctx, actor, id, expected, "delivery changed to "+string(d.Delivery), func(_ *store.ReadTx, n *apiv1.NodeIdentity) (*apiv1.Event, error) {
		if n.Delivery == d.Delivery {
			return nil, nil
		}
		switch d.Delivery {
		case apiv1.DeliveryActive:
			if n.Membership != apiv1.MembershipApproved {
				return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "node is %s; only approved nodes can be released for delivery", n.Membership).
					WithDetail("membership", string(n.Membership))
			}
		case apiv1.DeliveryDraining:
			if n.Delivery != apiv1.DeliveryActive {
				return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "node delivery is %s; only active nodes can drain", n.Delivery).
					WithDetail("delivery", string(n.Delivery))
			}
		}
		prev := n.Delivery
		n.Delivery = d.Delivery
		ev := nodeEvent("node.delivery_changed", actor, n.ID, map[string]any{"from": prev, "to": d.Delivery, "reason": d.Reason})
		return &ev, nil
	})
}

// RenameNode changes node id's operator-facing name. The name must not
// match another node's name (case-insensitively; decommissioned nodes
// aside) nor, when it is a DNS label, another node's edge label: edge host
// names derive from node names (apiv1.EdgeLabel), so renaming an edge
// changes <name>.<edge domain> on the next snapshot. Decommissioned nodes
// cannot be renamed. Audited node.renamed.
func (s *Service) RenameNode(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.NodeRename) (apiv1.NodeIdentity, error) {
	if err := req.Validate(); err != nil {
		return apiv1.NodeIdentity{}, err
	}
	return s.updateNode(ctx, actor, id, expected, "node renamed", func(r *store.ReadTx, n *apiv1.NodeIdentity) (*apiv1.Event, error) {
		if n.Membership == apiv1.MembershipDecommissioned {
			return nil, apiv1.NewError(apiv1.CodeFailedPrecondition, "node is decommissioned").WithDetail("membership", string(n.Membership))
		}
		if n.Name == req.Name {
			return nil, nil
		}
		next := *n
		next.Name = req.Name
		label := apiv1.EdgeLabel(next)
		if label != strings.ToLower(req.Name) {
			label = "" // the name is no DNS label: the host name's label stays
		}
		err := listAll(r, apiv1.ResourceNode, func(res store.Resource) error {
			o, err := decodeNode(res)
			if err != nil || o.ID == n.ID || o.Membership == apiv1.MembershipDecommissioned {
				return err
			}
			if strings.EqualFold(o.Name, req.Name) || (label != "" && apiv1.EdgeLabel(o) == label) {
				return apiv1.Errorf(apiv1.CodeAlreadyExists, "node %s is already named %q (or has that edge label)", o.ID, o.Name).
					WithField("name").WithDetail("node_id", o.ID)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		prev := n.Name
		n.Name = req.Name
		ev := nodeEvent("node.renamed", actor, n.ID, map[string]any{"from": prev, "to": req.Name})
		return &ev, nil
	})
}

// SetPeerAddress records the peer-transfer listener address node id
// reported (card 10; "" clears it). Share peers learn it from their next
// snapshot. Audited node.peer_address_changed (actor: the node).
func (s *Service) SetPeerAddress(ctx context.Context, id string, expected uint64, addr string) (apiv1.NodeIdentity, error) {
	actor := apiv1.Actor{Kind: apiv1.ActorNode, ID: id}
	return s.updateNode(ctx, actor, id, expected, "peer address changed", func(_ *store.ReadTx, n *apiv1.NodeIdentity) (*apiv1.Event, error) {
		if n.PeerAddress == addr {
			return nil, nil
		}
		prev := n.PeerAddress
		n.PeerAddress = addr
		ev := nodeEvent("node.peer_address_changed", actor, n.ID, map[string]any{"from": prev, "to": addr})
		return &ev, nil
	})
}

// SetListeners records the client-facing listener addresses node id
// reported (card 17; nil clears them); route tests reach lookups and
// edges there. Audited node.listeners_changed (actor: the node).
func (s *Service) SetListeners(ctx context.Context, id string, expected uint64, ls []apiv1.NodeListener) (apiv1.NodeIdentity, error) {
	actor := apiv1.Actor{Kind: apiv1.ActorNode, ID: id}
	return s.updateNode(ctx, actor, id, expected, "listeners changed", func(_ *store.ReadTx, n *apiv1.NodeIdentity) (*apiv1.Event, error) {
		if slices.Equal(n.Listeners, ls) {
			return nil, nil
		}
		prev := n.Listeners
		n.Listeners = slices.Clone(ls)
		ev := nodeEvent("node.listeners_changed", actor, n.ID, map[string]any{"from": prev, "to": ls})
		return &ev, nil
	})
}

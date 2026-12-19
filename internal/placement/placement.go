package placement

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"

	apiv1 "meridian/api/v1"
)

// Member is one share member as placement sees it.
type Member struct {
	NodeID   string
	SiteID   string // zone; "" = no site
	GroupIDs []string
	Role     apiv1.ShareRole
	// Lost members are skipped as copy holders until they return.
	Lost bool
}

// Zone is one site's members of a share.
type Zone struct {
	SiteID string
	// Members, Eligible and Available (eligible, not lost) in node ID
	// order.
	Members, Eligible, Available []string
}

// Plan is the placement of one share over its members. Every node that
// builds a Plan from the same policy and members computes the same
// holders for every path. Plans are read-only and safe for concurrent use.
type Plan struct {
	policy   apiv1.SharePlacement
	hashed   bool
	members  map[string]Member
	eligible map[string]bool
	zones    map[string]*Zone
	order    []string // zone IDs sorted
}

// New builds the plan of policy (nil = full replication) over members.
// Duplicate node IDs keep the first entry.
func New(policy *apiv1.SharePlacement, members []Member) *Plan {
	p := &Plan{hashed: policy.Hashed(), members: map[string]Member{}, eligible: map[string]bool{}, zones: map[string]*Zone{}}
	if policy != nil {
		p.policy = *policy
	}
	sites, groups := set(p.policy.SiteIDs), set(p.policy.GroupIDs)
	for _, m := range members {
		if _, dup := p.members[m.NodeID]; dup || m.NodeID == "" {
			continue
		}
		p.members[m.NodeID] = m
		z := p.zones[m.SiteID]
		if z == nil {
			z = &Zone{SiteID: m.SiteID}
			p.zones[m.SiteID] = z
			p.order = append(p.order, m.SiteID)
		}
		z.Members = append(z.Members, m.NodeID)
		ok := m.Role.Receives() && (len(sites) == 0 || sites[m.SiteID]) && (len(groups) == 0 || slices.ContainsFunc(m.GroupIDs, func(g string) bool { return groups[g] }))
		if !ok {
			continue
		}
		p.eligible[m.NodeID] = true
		z.Eligible = append(z.Eligible, m.NodeID)
		if !m.Lost {
			z.Available = append(z.Available, m.NodeID)
		}
	}
	sort.Strings(p.order)
	for _, z := range p.zones {
		sort.Strings(z.Members)
		sort.Strings(z.Eligible)
		sort.Strings(z.Available)
	}
	return p
}

func set(ids []string) map[string]bool {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// Hashed reports whether the plan keeps a bounded number of copies.
func (p *Plan) Hashed() bool { return p.hashed }

// Policy returns the placement policy (zero = full replication).
func (p *Plan) Policy() apiv1.SharePlacement { return p.policy }

// Member returns member id.
func (p *Plan) Member(id string) (Member, bool) { m, ok := p.members[id]; return m, ok }

// Eligible reports whether member id may hold copies (its role receives
// and the site and group filters select it), lost or not.
func (p *Plan) Eligible(id string) bool { return p.eligible[id] }

// Zones returns every zone in site ID order.
func (p *Plan) Zones() []*Zone {
	out := make([]*Zone, len(p.order))
	for i, id := range p.order {
		out[i] = p.zones[id]
	}
	return out
}

// Zone returns the zone of site (nil when no member is there).
func (p *Plan) Zone(site string) *Zone { return p.zones[site] }

// Copies is the number of copies zone z keeps of each file now: the
// policy's copies bounded by its available members, or all available
// members in full mode.
func (p *Plan) Copies(z *Zone) int {
	if z == nil {
		return 0
	}
	if p.hashed {
		return min(p.policy.Copies, len(z.Available))
	}
	return len(z.Available)
}

// Targets returns the available members of site's zone that keep path,
// highest rank first.
func (p *Plan) Targets(site, path string) []string {
	z := p.zones[site]
	if z == nil {
		return nil
	}
	if !p.hashed {
		return slices.Clone(z.Available)
	}
	return Top(path, z.Available, p.policy.Copies)
}

// IsTarget reports whether member id keeps path (it is eligible, not
// lost, and in full mode or among its zone's top copies for path).
func (p *Plan) IsTarget(id, path string) bool {
	m, ok := p.members[id]
	if !ok || !p.eligible[id] || m.Lost {
		return false
	}
	if !p.hashed {
		return true
	}
	return slices.Contains(Top(path, p.zones[m.SiteID].Available, p.policy.Copies), id)
}

// Score is the rendezvous weight of node for path: the first 8 bytes of
// SHA-256(node ID, NUL, path). It never changes for a (node, path) pair,
// so adding or losing a member only moves the paths it gains or held.
func Score(nodeID, path string) uint64 {
	h := sha256.New()
	h.Write([]byte(nodeID))
	h.Write([]byte{0})
	h.Write([]byte(path))
	var sum [sha256.Size]byte
	return binary.BigEndian.Uint64(h.Sum(sum[:0]))
}

// Top returns the k candidates with the highest Score for path, highest
// first (ties by node ID). k <= 0 or k >= len(candidates) ranks all.
func Top(path string, candidates []string, k int) []string {
	type scored struct {
		id string
		s  uint64
	}
	all := make([]scored, len(candidates))
	for i, id := range candidates {
		all[i] = scored{id, Score(id, path)}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].s != all[j].s {
			return all[i].s > all[j].s
		}
		return all[i].id < all[j].id
	})
	if k > 0 && k < len(all) {
		all = all[:k]
	}
	out := make([]string, len(all))
	for i, s := range all {
		out[i] = s.id
	}
	return out
}

// Fingerprint identifies everything the plan's decisions depend on; when
// it changes, every path must be re-evaluated.
func (p *Plan) Fingerprint() string {
	type fm struct {
		ID     string          `json:"i"`
		Site   string          `json:"s"`
		Groups []string        `json:"g"`
		Role   apiv1.ShareRole `json:"r"`
		Lost   bool            `json:"l"`
	}
	ids := make([]string, 0, len(p.members))
	for id := range p.members {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	ms := make([]fm, len(ids))
	for i, id := range ids {
		m := p.members[id]
		g := slices.Clone(m.GroupIDs)
		sort.Strings(g)
		ms[i] = fm{m.NodeID, m.SiteID, g, m.Role, m.Lost}
	}
	b, _ := json.Marshal(struct {
		P apiv1.SharePlacement `json:"p"`
		M []fm                 `json:"m"`
	}{p.policy, ms})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// LostReason says why a member does not count as available (empty: it
// does): its node never reported, its heartbeats are overdue past the
// offline threshold, or it reported the folder rejected or unavailable.
// Stale nodes still count (short blips do not move copies).
func LostReason(conn apiv1.Connectivity, state apiv1.MemberState) string {
	switch {
	case conn == "" || conn == apiv1.ConnUnknown:
		return apiv1.LostNeverConnected
	case conn == apiv1.ConnOffline:
		return apiv1.LostOffline
	case state == apiv1.MemberRejected || state == apiv1.MemberUnavailable:
		return apiv1.LostFolder
	}
	return ""
}

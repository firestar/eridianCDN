// Package dnsports is the port 53 side of Eridian nameservers (card D5,
// contract v48 section 12): which servers have their nameserver switch on
// (shared with the cloud firewall sync in internal/cloud), clear messages
// for listener failures (shared with the nameserver engine of card D1),
// reachability checks from the controller over UDP and TCP, and the
// manual firewall steps for servers Eridian does not manage.
//
// The package depends only on api/v1, the store, nsauto and auth so that the
// cloud engine and the nameserver engine can both import it.
package dnsports

import (
	"encoding/json"
	"net"
	"sort"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// Server is one approved server with its resolved nameserver settings.
type Server struct {
	NodeID   string
	Name     string
	Platform string // linux, windows
	GroupIDs []string
	Enabled  bool
	// PublicName is the effective nameserver name (its own, else the
	// automatic one: nsauto.Names.Effective).
	PublicName string
	// Listen is the resolved nameserver.listen (default ":53").
	Listen string
}

// Port is the port of Listen (53 when it cannot be parsed).
func (s Server) Port() int {
	if _, p, err := net.SplitHostPort(s.Listen); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n < 65536 {
			return n
		}
	}
	return apiv1.NameserverPort
}

// Host is the host part of Listen ("" for every interface).
func (s Server) Host() string {
	h, _, err := net.SplitHostPort(s.Listen)
	if err != nil {
		return ""
	}
	return h
}

// Servers resolves the nameserver settings of every approved server
// (pending, revoked and decommissioned servers are left out), sorted by
// node ID. Values resolve like every node key: the server's own record,
// then its defaults group (apiv1.DefaultsGroup), then the cluster record
// (apiv1.NodeDefaultsID), then the built-in default. Records are read
// without their full validation so a record one bad key invalidates still
// gives its nameserver keys; each value is checked with
// apiv1.CheckNameserverValue and ignored when invalid.
func Servers(r *store.ReadTx) ([]Server, error) {
	recs, err := readRecords(r)
	if err != nil {
		return nil, err
	}
	groups := map[string]apiv1.Group{}
	if err := each(r, apiv1.ResourceGroup, func(res store.Resource) {
		var g apiv1.Group
		if json.Unmarshal(res.Data, &g) == nil {
			g.ID = res.ID
			groups[g.ID] = g
		}
	}); err != nil {
		return nil, err
	}
	names, err := nsauto.Read(r)
	if err != nil {
		return nil, err
	}
	var nodes []apiv1.NodeIdentity
	if err := each(r, apiv1.ResourceNode, func(res store.Resource) {
		var n apiv1.NodeIdentity
		if json.Unmarshal(res.Data, &n) == nil && n.Membership == apiv1.MembershipApproved {
			nodes = append(nodes, n)
		}
	}); err != nil {
		return nil, err
	}
	names.Reserve(nodes, recs)
	var out []Server
	for _, n := range nodes {
		out = append(out, resolve(n, groups, recs, names))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out, nil
}

// EnabledNodes is the set of approved servers whose nameserver switch is
// on.
func EnabledNodes(r *store.ReadTx) (map[string]bool, error) {
	list, err := Servers(r)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, s := range list {
		if s.Enabled {
			out[s.NodeID] = true
		}
	}
	return out, nil
}

// HostFirewalls maps node ID to the host firewall its cloud install
// recorded (apiv1.CloudServer.HostFirewall, e.g. HostFirewallEridian for
// OVHcloud servers filtered only by their own nftables, card B11).
// Servers Eridian did not create are absent; deleted servers are skipped,
// so a node ID appearing in two provisions keeps the live one.
func HostFirewalls(r *store.ReadTx) (map[string]string, error) {
	out := map[string]string{}
	err := each(r, apiv1.ResourceCloudProvision, func(res store.Resource) {
		var p struct {
			Servers []apiv1.CloudServer `json:"servers"`
		}
		if json.Unmarshal(res.Data, &p) != nil {
			return
		}
		for _, sv := range p.Servers {
			if sv.NodeID != "" && sv.HostFirewall != "" && sv.State != apiv1.CloudServerDeleted {
				out[sv.NodeID] = sv.HostFirewall
			}
		}
	})
	return out, err
}

// PlannedFor reports whether a server joining groups (the placement of a
// cloud provisioning request) would have its nameserver switch on: one of
// the groups' records (the defaults group rule applies as for a server
// without its own record) or the cluster record turns it on.
func PlannedFor(r *store.ReadTx, groupIDs []string) (bool, error) {
	recs, err := readRecords(r)
	if err != nil {
		return false, err
	}
	groups := map[string]apiv1.Group{}
	for _, id := range groupIDs {
		res, err := r.Get(apiv1.ResourceGroup, id)
		if err != nil {
			continue
		}
		var g apiv1.Group
		if json.Unmarshal(res.Data, &g) == nil {
			g.ID = id
			groups[id] = g
		}
	}
	n := apiv1.NodeIdentity{ID: "", GroupIDs: groupIDs}
	// A server that does not exist yet has no name.
	return resolve(n, groups, recs, nsauto.Names{}).Enabled, nil
}

func resolve(n apiv1.NodeIdentity, groups map[string]apiv1.Group, recs map[string]apiv1.AgentSettings, names nsauto.Names) Server {
	s := Server{NodeID: n.ID, Name: n.Name, Platform: n.Platform.OS, GroupIDs: n.GroupIDs, Listen: apiv1.DefaultNameserverListen}
	var override, cluster *apiv1.AgentSettings
	if rec, ok := recs[n.ID]; ok && n.ID != "" {
		override = &rec
	}
	if rec, ok := recs[apiv1.NodeDefaultsID]; ok {
		cluster = &rec
	}
	refs := make([]apiv1.AgentGroupRef, 0, len(n.GroupIDs))
	for _, gid := range n.GroupIDs {
		g, ok := groups[gid]
		if !ok {
			continue
		}
		ref := apiv1.AgentGroupRef{GroupID: gid, Name: g.Name}
		if rec, ok := recs[gid]; ok {
			ref.Settings = &rec
		}
		refs = append(refs, ref)
	}
	var grp *apiv1.AgentSettings
	gid := apiv1.DefaultsGroup(override, refs)
	for _, ref := range refs {
		if ref.GroupID == gid {
			grp = ref.Settings
		}
	}
	value := func(key string) (json.RawMessage, bool) {
		// public_name is a server value only (contract 7.1).
		levels := []*apiv1.AgentSettings{override, grp, cluster}
		if key == apiv1.NodeKeyNameserverPublicName {
			levels = levels[:1]
		}
		for _, lvl := range levels {
			if lvl == nil {
				continue
			}
			if raw, ok := lvl.Values[key]; ok {
				if c, err := apiv1.CheckNameserverValue(key, raw); err == nil {
					return c, true
				}
			}
		}
		return nil, false
	}
	if raw, ok := value(apiv1.NodeKeyNameserverEnabled); ok {
		_ = json.Unmarshal(raw, &s.Enabled)
	}
	manual := ""
	if raw, ok := value(apiv1.NodeKeyNameserverPublicName); ok {
		_ = json.Unmarshal(raw, &manual)
	}
	s.PublicName, _ = names.Effective(n.ID, manual, s.Enabled)
	if raw, ok := value(apiv1.NodeKeyNameserverListen); ok {
		var l string
		if json.Unmarshal(raw, &l) == nil && l != "" {
			s.Listen = l
		}
	}
	return s
}

func readRecords(r *store.ReadTx) (map[string]apiv1.AgentSettings, error) {
	out := map[string]apiv1.AgentSettings{}
	err := each(r, apiv1.ResourceAgentSettings, func(res store.Resource) {
		var a apiv1.AgentSettings
		if json.Unmarshal(res.Data, &a) == nil {
			out[res.ID] = a
		}
	})
	return out, err
}

// each calls fn for every resource of kind.
func each(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource)) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			fn(res)
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

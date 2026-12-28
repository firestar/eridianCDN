// Package nsauto is the shared lookup of automatic nameserver names
// (contract v50, docs/dns-contract.md "Automatic nameserver names"): the
// cluster setting dns.nameserver_domain names a DNS domain, and every
// approved server with nameserver.enabled has a stored number N and with
// it the name ns<N>.<domain>, unless its own nameserver.public_name is set.
//
// Every place that resolves a server's nameserver name goes through
// Names.Effective: the node snapshot (internal/control), the nameserver
// list and hosted zones (internal/dnshost) and the port checks
// (internal/dnsports). internal/dnshost assigns the numbers and keeps the
// address records.
//
// It depends only on api/v1 and the store so that all of them can import
// it, and reads the setting in the caller's transaction, so a name is
// always resolved from one consistent state.
package nsauto

import (
	"encoding/json"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Names is the state of automatic names read in one transaction. The zero
// value is the feature turned off.
type Names struct {
	// Domain is the chosen domain; nil: automatic names are off.
	Domain *apiv1.DNSDomain
	// Numbers are the stored numbers by server ID (kept while the feature
	// is off, so turning it on again gives the same names).
	Numbers map[string]int
	// typed are the names typed on servers (Reserve).
	typed map[string]bool
}

// SettingDomainID is the stored value of dns.nameserver_domain ("": off).
func SettingDomainID(r *store.ReadTx) (string, error) {
	// Read in every snapshot: the history is not decoded.
	var doc struct {
		Current settingsVersion `json:"current"`
	}
	err := readSettings(r, &doc)
	return ValueDomainID(doc.Current.Values), err
}

// SettingDomainIDAt is the value of dns.nameserver_domain in revision of
// the cluster settings' history (0: nothing set), which a rollback stores
// again. ok is false when the history does not have that revision.
func SettingDomainIDAt(r *store.ReadTx, revision uint64) (id string, ok bool, err error) {
	if revision == 0 {
		return "", true, nil
	}
	var doc struct {
		History []settingsVersion `json:"history"`
	}
	if err := readSettings(r, &doc); err != nil {
		return "", false, err
	}
	for _, h := range doc.History {
		if h.Revision == revision {
			return ValueDomainID(h.Values), true, nil
		}
	}
	return "", false, nil
}

// ValueDomainID is dns.nameserver_domain in a settings document's values
// ("": not set, or not a string).
func ValueDomainID(values map[string]json.RawMessage) string {
	id := ""
	_ = json.Unmarshal(values[apiv1.SettingDNSNameserverDomain], &id)
	return id
}

// settingsVersion is what is read of one version of the cluster settings.
type settingsVersion struct {
	Revision uint64                     `json:"revision"`
	Values   map[string]json.RawMessage `json:"values"`
}

// readSettings decodes the cluster settings record into doc (left as it is
// while there is none).
func readSettings(r *store.ReadTx, doc any) error {
	res, err := r.Get(apiv1.ResourceSettings, apiv1.SettingsScopeCluster)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(res.Data, doc); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "decode settings")
	}
	return nil
}

// ReadDomain reads DNS domain id (nil: it does not exist).
func ReadDomain(r *store.ReadTx, id string) (*apiv1.DNSDomain, error) {
	res, err := r.Get(apiv1.ResourceDNSDomain, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d apiv1.DNSDomain
	if err := json.Unmarshal(res.Data, &d); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "decode dns domain")
	}
	d.ID, d.Revision = res.ID, res.Revision
	return &d, nil
}

// Read reads the chosen domain and the numbers. A setting naming a domain
// that does not exist any more (it cannot be deleted while chosen, but a
// restored database may disagree) counts as off.
func Read(r *store.ReadTx) (Names, error) {
	var n Names
	id, err := SettingDomainID(r)
	if err != nil {
		return n, err
	}
	if id != "" {
		if n.Domain, err = ReadDomain(r, id); err != nil {
			return n, err
		}
	}
	rows, err := r.Query(`SELECT node_id, number FROM dns_nameserver_numbers`)
	if err != nil {
		return n, err
	}
	defer rows.Close()
	n.Numbers = map[string]int{}
	for rows.Next() {
		var (
			node string
			num  int
		)
		if err := rows.Scan(&node, &num); err != nil {
			return n, store.DBError(r.Context(), err, "read nameserver numbers")
		}
		n.Numbers[node] = num
	}
	return n, store.DBError(r.Context(), rows.Err(), "read nameserver numbers")
}

// On reports whether automatic names are on.
func (n Names) On() bool { return n.Domain != nil }

// Number is server nodeID's number while automatic names are on (0: none).
func (n Names) Number(nodeID string) int {
	if !n.On() {
		return 0
	}
	return n.Numbers[nodeID]
}

// Reserve records the names typed on approved servers (recs: settings
// records by server ID, of which only the server's own counts), on or off:
// a typed name wins, so Effective gives it to nobody else. A server whose
// automatic name was just typed elsewhere has no name until
// internal/dnshost gives it another number, never the same one. Callers
// that resolve names of several servers call it first.
func (n *Names) Reserve(nodes []apiv1.NodeIdentity, recs map[string]apiv1.AgentSettings) {
	n.typed = map[string]bool{}
	if !n.On() {
		return
	}
	for _, node := range nodes {
		if node.Membership != apiv1.MembershipApproved {
			continue
		}
		if name := TypedName(recs[node.ID]); name != "" {
			n.typed[name] = true
		}
	}
}

// TypedName is nameserver.public_name in a server's own settings record in
// canonical form ("": not set, or not valid).
func TypedName(rec apiv1.AgentSettings) string {
	raw, ok := rec.Values[apiv1.NodeKeyNameserverPublicName]
	if !ok {
		return ""
	}
	c, err := apiv1.CheckNameserverValue(apiv1.NodeKeyNameserverPublicName, raw)
	if err != nil {
		return ""
	}
	name := ""
	_ = json.Unmarshal(c, &name)
	return name
}

// Effective is the nameserver name of server nodeID: its own
// nameserver.public_name (manual) when set, else its automatic name while
// its nameserver is enabled and nobody has typed that name (Reserve).
func (n Names) Effective(nodeID, manual string, enabled bool) (string, apiv1.NameserverNameSource) {
	if manual != "" {
		return manual, apiv1.NameSourceManual
	}
	if num := n.Number(nodeID); enabled && num > 0 {
		if name := apiv1.AutoNameserverName(num, n.Domain.Name); !n.typed[name] {
			return name, apiv1.NameSourceAuto
		}
	}
	return "", ""
}

// Candidate is one approved server with nameserver.enabled, or (Off) one
// without it that has a typed name.
type Candidate struct {
	NodeID, NodeName string
	Manual           string // its own nameserver.public_name
	// Off: its nameserver is off. It gets no number, but the number of its
	// typed name goes to nobody else, so switching it on renames nobody.
	Off bool
}

// Assign returns the numbers the candidates have in domain ("": automatic
// names are off) given the current ones:
//   - a typed name ns<N>.<domain> always wins: its server gets number N and
//     nobody else does. Of several servers with the same typed name one
//     that is on, then the one that has N, then the first gets it;
//   - a number is freed when its server is not a candidate any more;
//   - every other server keeps its number, also while another typed name
//     overrides it. One whose number was typed elsewhere loses it;
//   - a server without a number and without a typed name takes the lowest
//     free one (servers in name order, then by ID).
//
// While off nothing is assigned; numbers of candidates are kept.
func Assign(domain string, cands []Candidate, current map[string]int) map[string]int {
	out := map[string]int{}
	taken := map[int]bool{}
	cands = slices.Clone(cands)
	slices.SortFunc(cands, func(a, b Candidate) int {
		if c := strings.Compare(a.NodeName, b.NodeName); c != 0 {
			return c
		}
		return strings.Compare(a.NodeID, b.NodeID)
	})
	if domain != "" {
		rank := func(c Candidate, n int) int {
			switch {
			case c.Off:
				return 2
			case current[c.NodeID] != n:
				return 1
			}
			return 0
		}
		winner := map[int]Candidate{}
		for _, c := range cands {
			if n := apiv1.NameserverNumber(c.Manual, domain); n > 0 {
				if w, ok := winner[n]; !ok || rank(c, n) < rank(w, n) {
					winner[n] = c
				}
			}
		}
		for n, c := range winner {
			taken[n] = true
			if !c.Off {
				out[c.NodeID] = n
			}
		}
	}
	for _, c := range cands {
		if n := current[c.NodeID]; !c.Off && n > 0 && out[c.NodeID] == 0 && !taken[n] {
			out[c.NodeID], taken[n] = n, true
		}
	}
	if domain == "" {
		return out
	}
	next := 1
	for _, c := range cands {
		if c.Off || c.Manual != "" || out[c.NodeID] > 0 {
			continue
		}
		for taken[next] {
			next++
		}
		out[c.NodeID], taken[next] = next, true
	}
	return out
}

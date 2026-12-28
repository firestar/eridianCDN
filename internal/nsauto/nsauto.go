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

// Effective is the nameserver name of server nodeID: its own
// nameserver.public_name (manual) when set, else its automatic name while
// its nameserver is enabled.
func (n Names) Effective(nodeID, manual string, enabled bool) (string, apiv1.NameserverNameSource) {
	if manual != "" {
		return manual, apiv1.NameSourceManual
	}
	if num := n.Number(nodeID); enabled && num > 0 {
		return apiv1.AutoNameserverName(num, n.Domain.Name), apiv1.NameSourceAuto
	}
	return "", ""
}

// Candidate is one approved server with nameserver.enabled.
type Candidate struct {
	NodeID, NodeName string
	Manual           string // its own nameserver.public_name
}

// Assign returns the numbers the candidates have in domain ("": automatic
// names are off) given the current ones:
//   - a number is freed when its server is not a candidate any more;
//   - a manual name ns<N>.<domain> gives its server number N when N is
//     free (existing nameservers keep their numbers);
//   - a server without a manual name keeps its number, or takes the lowest
//     free one (servers in name order, then by ID). A number whose name
//     another candidate has typed counts as taken;
//   - a server with another manual name keeps a number it has (clearing the
//     manual name gives the automatic one back) but gets no new one.
//
// While off nothing is assigned; numbers of candidates are kept.
func Assign(domain string, cands []Candidate, current map[string]int) map[string]int {
	out := map[string]int{}
	owner := map[int]string{}
	for _, c := range cands {
		if n := current[c.NodeID]; n > 0 && owner[n] == "" {
			out[c.NodeID], owner[n] = n, c.NodeID
		}
	}
	if domain == "" {
		return out
	}
	cands = slices.Clone(cands)
	slices.SortFunc(cands, func(a, b Candidate) int {
		if c := strings.Compare(a.NodeName, b.NodeName); c != 0 {
			return c
		}
		return strings.Compare(a.NodeID, b.NodeID)
	})
	typed := map[int]bool{}
	for _, c := range cands {
		n := apiv1.NameserverNumber(c.Manual, domain)
		if n == 0 {
			continue
		}
		typed[n] = true
		if owner[n] == "" {
			if old := out[c.NodeID]; old > 0 {
				delete(owner, old)
			}
			out[c.NodeID], owner[n] = n, c.NodeID
		}
	}
	next := 1
	for _, c := range cands {
		if c.Manual != "" || out[c.NodeID] > 0 {
			continue
		}
		for owner[next] != "" || typed[next] {
			next++
		}
		out[c.NodeID], owner[next] = next, c.NodeID
	}
	return out
}

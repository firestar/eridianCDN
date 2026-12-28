package control

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/nsauto"
	"eridian/internal/store"
)

// Hosted DNS delivery (contract v48, docs/dns-contract.md section 7). A
// server whose build has the nameserver reports Heartbeat.nameserver; the
// last report is kept in memory and in dns_node_reports (features,
// listening or a domain state changed; never for counters alone). An
// approved server that reports feature nameserver and has
// nameserver.enabled resolved true gets ClusterSnapshot.nameserver: its
// listen address, public name and the IDs, serials and digests of the
// hosted domains assigned to it. It fetches each domain's content from GET
// /node/v1/dns/zones/{id}/{sha256} over its control connection, so the
// controller never dials a nameserver for delivery. Servers not assigned
// to a domain cost one map lookup per rebuild.

// dnsState is the nameserver report table (guarded by Service.mu).
type dnsState struct {
	reps map[string]*nsEntry
}

type nsEntry struct {
	rep     apiv1.NameserverReport
	at      time.Time
	unsaved bool
}

// dnsDelivery is what rebuilds read about hosted domains (clusterState.dns).
type dnsDelivery struct {
	// byNode are the domains with content assigned to each server, sorted
	// by ID; alias the domains that have an ALIAS set.
	byNode map[string][]apiv1.NodeDNSDomain
	alias  map[string]bool
	// ns and aliasOK are the servers whose last report lists feature
	// nameserver or alias.
	ns, aliasOK map[string]bool
	// names are the automatic nameserver names (contract v50).
	names nsauto.Names
}

func (s *Service) dnsEntriesLocked() map[string]*nsEntry {
	if s.dns.reps == nil {
		s.dns.reps = map[string]*nsEntry{}
	}
	return s.dns.reps
}

// observeNameserverLocked records hb's nameserver report. Callers hold s.mu.
func (s *Service) observeNameserverLocked(ns *nodeState, hb *apiv1.Heartbeat) {
	reps := s.dnsEntriesLocked()
	cur := reps[ns.id]
	var rep apiv1.NameserverReport
	switch {
	case hb.Nameserver != nil:
		rep = *hb.Nameserver
		rep.Features = slices.Clone(rep.Features)
		slices.Sort(rep.Features)
		rep.Domains = slices.Clone(rep.Domains)
	case cur == nil || len(cur.rep.Features) == 0:
		return // a build without the nameserver, never reported one
	default:
		rep = apiv1.NameserverReport{Features: []string{}} // downgraded: no features any more
	}
	now := s.now()
	if cur == nil {
		cur = &nsEntry{}
		reps[ns.id] = cur
	}
	if cur.rep.Has(apiv1.FeatureNameserver) != rep.Has(apiv1.FeatureNameserver) || cur.rep.Has(apiv1.FeatureDNSAlias) != rep.Has(apiv1.FeatureDNSAlias) {
		s.edgeDirty.Store(true) // delivery depends on the features: rebuild
	}
	if cur.at.IsZero() || nsSignificant(cur.rep) != nsSignificant(rep) {
		cur.unsaved = true
	}
	cur.rep, cur.at = rep, now
}

// nsSignificant is the part of a report worth persisting (no counters).
func nsSignificant(r apiv1.NameserverReport) string {
	type dom struct {
		ID     string
		Serial uint32
		SHA    string
		State  apiv1.NameserverDomainState
		Err    string
	}
	ds := make([]dom, len(r.Domains))
	for i, d := range r.Domains {
		ds[i] = dom{d.ID, d.Serial, d.SHA256, d.State, d.Error}
	}
	b, _ := json.Marshal([]any{r.Features, r.Listening, r.Listen, ds, r.LastError})
	return string(b)
}

type dnsRow struct {
	id  string
	rep apiv1.NameserverReport
	at  time.Time
}

// takeDNSRowsLocked returns the reports not saved yet. Callers hold s.mu.
func (s *Service) takeDNSRowsLocked() []dnsRow {
	var out []dnsRow
	for id, e := range s.dns.reps {
		if e.unsaved {
			e.unsaved = false
			out = append(out, dnsRow{id, e.rep, e.at})
		}
	}
	return out
}

// retryDNSRows marks rows unsaved again after a failed write.
func (s *Service) retryDNSRows(rows []dnsRow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		if e := s.dns.reps[r.id]; e != nil {
			e.unsaved = true
		}
	}
}

func saveDNSRows(rows []dnsRow) func(*store.Tx) error {
	return func(tx *store.Tx) error {
		for _, r := range rows {
			features := r.rep.Features
			if features == nil {
				features = []string{}
			}
			f, _ := json.Marshal(features)
			rep, _ := json.Marshal(r.rep)
			if _, err := tx.Exec(`INSERT INTO dns_node_reports (node_id, features, report, reported_at) VALUES (?, ?, ?, ?)
				ON CONFLICT (node_id) DO UPDATE SET features = excluded.features, report = excluded.report, reported_at = excluded.reported_at`,
				r.id, string(f), string(rep), store.Nanos(r.at)); err != nil {
				return err
			}
		}
		return nil
	}
}

// loadDNSReportsLocked reads the saved reports at start. Callers hold s.mu.
func (s *Service) loadDNSReportsLocked(ctx context.Context, r *store.ReadTx) error {
	rows, err := r.Query(`SELECT node_id, report, reported_at FROM dns_node_reports`)
	if err != nil {
		return err
	}
	defer rows.Close()
	reps := s.dnsEntriesLocked()
	for rows.Next() {
		var (
			id, rep string
			at      int64
		)
		if err := rows.Scan(&id, &rep, &at); err != nil {
			return store.DBError(ctx, err, "read nameserver reports")
		}
		var e nsEntry
		if json.Unmarshal([]byte(rep), &e.rep) != nil {
			continue // as if never heard from; the next heartbeat repairs it
		}
		e.at = store.FromNanos(at)
		reps[id] = &e
	}
	return store.DBError(ctx, rows.Err(), "read nameserver reports")
}

// readDNS reads the hosted domains' delivery in the snapshot transaction.
// It runs after edgeDirty was cleared, so a report changing meanwhile asks
// for another rebuild.
func (s *Service) readDNS(r *store.ReadTx, cs *clusterState) error {
	d := &dnsDelivery{byNode: map[string][]apiv1.NodeDNSDomain{}, alias: map[string]bool{}, ns: map[string]bool{}, aliasOK: map[string]bool{}}
	cs.dns = d
	s.mu.Lock()
	for id, e := range s.dns.reps {
		if e.rep.Has(apiv1.FeatureNameserver) {
			d.ns[id] = true
		}
		if e.rep.Has(apiv1.FeatureDNSAlias) {
			d.aliasOK[id] = true
		}
	}
	s.mu.Unlock()
	var err error
	if d.names, err = nsauto.Read(r); err != nil {
		return err
	}
	type content struct {
		serial uint32
		sha    string
		size   int64
	}
	contents := map[string]content{}
	rows, err := r.Query(`SELECT domain_id, serial, sha256, length(content) FROM dns_zone_content`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var (
			id     string
			c      content
			serial int64
		)
		if err := rows.Scan(&id, &serial, &c.sha, &c.size); err != nil {
			rows.Close()
			return store.DBError(r.Context(), err, "read zone content")
		}
		c.serial = uint32(serial)
		contents[id] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return store.DBError(r.Context(), err, "read zone content")
	}
	if len(contents) == 0 {
		return nil // no hosted domain with content: nothing to deliver
	}
	rows, err = r.Query(`SELECT DISTINCT domain_id FROM dns_records WHERE type = 'ALIAS'`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return store.DBError(r.Context(), err, "read alias records")
		}
		d.alias[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return store.DBError(r.Context(), err, "read alias records")
	}
	return listAll(r, apiv1.ResourceDNSDomain, func(res store.Resource) error {
		var dom apiv1.DNSDomain
		if json.Unmarshal(res.Data, &dom) != nil || dom.Backend != apiv1.DNSBackendEridian {
			return nil // a bad record must not block snapshots
		}
		c, ok := contents[res.ID]
		if !ok || c.size <= 0 || c.size > apiv1.MaxNameserverZoneSize {
			return nil
		}
		for _, nid := range dom.NameserverNodeIDs {
			d.byNode[nid] = append(d.byNode[nid], apiv1.NodeDNSDomain{ID: res.ID, Name: dom.Name, Serial: c.serial, SHA256: c.sha, Size: c.size})
		}
		return nil // listAll walks IDs in order, so every list is sorted
	})
}

// nodeNameserver is n's ClusterSnapshot.nameserver (nil: none). Only
// servers reporting the feature with nameserver.enabled resolved true get
// one. The name is the effective one: the server's own
// nameserver.public_name, else its automatic name.
func nodeNameserver(cs *clusterState, n apiv1.NodeIdentity) *apiv1.NodeNameserver {
	if cs.dns == nil || !cs.dns.ns[n.ID] {
		return nil
	}
	set := NameserverSettings(resolveNode(*cs, n), n.ID, cs.dns.names)
	if !set.Enabled {
		return nil
	}
	out := &apiv1.NodeNameserver{Listen: set.Listen, PublicName: set.PublicName}
	for _, d := range cs.dns.byNode[n.ID] {
		if cs.dns.alias[d.ID] && !cs.dns.aliasOK[n.ID] {
			continue // the server cannot answer the ALIAS (status: unsupported)
		}
		out.Domains = append(out.Domains, d)
	}
	if out.Validate() != nil {
		return nil // never hand a node a field it refuses
	}
	return out
}

// NameserverSetting are a server's resolved nameserver settings.
type NameserverSetting struct {
	Enabled bool
	// PublicName is the effective name and Source where it comes from
	// (nsauto.Names.Effective).
	PublicName string
	Source     apiv1.NameserverNameSource
	Listen     string
	// GroupPublicName: a group or the cluster default sets
	// nameserver.public_name, which only counts on server records.
	GroupPublicName bool
}

// NameserverSettings reads the nameserver keys of server nodeID's
// resolution; names gives its automatic name when it has none of its own.
func NameserverSettings(res apiv1.NodeResolution, nodeID string, names nsauto.Names) NameserverSetting {
	out := NameserverSetting{Listen: apiv1.DefaultNameserverListen}
	if v, ok := res.Values[apiv1.NodeKeyNameserverEnabled]; ok {
		out.Enabled = bytes.Equal(bytes.TrimSpace(v), []byte("true"))
	}
	if v, ok := res.Values[apiv1.NodeKeyNameserverListen]; ok {
		var l string
		if json.Unmarshal(v, &l) == nil && l != "" {
			out.Listen = l
		}
	}
	manual := ""
	if v, ok := res.Values[apiv1.NodeKeyNameserverPublicName]; ok {
		var p string
		_ = json.Unmarshal(v, &p)
		if res.ValueSources[apiv1.NodeKeyNameserverPublicName] == apiv1.AgentSourceNode {
			manual = p
		} else if p != "" {
			out.GroupPublicName = true
		}
	}
	out.PublicName, out.Source = names.Effective(nodeID, manual, out.Enabled)
	return out
}

// NameserverView is the controller's view of one server's nameserver.
type NameserverView struct {
	// Report is the last nameserver report (nil: never reported one, so
	// the build has no nameserver); ReportedAt its time.
	Report     *apiv1.NameserverReport
	ReportedAt time.Time
	// Conn and LastHeartbeat are the server's liveness.
	Conn          apiv1.Connectivity
	LastHeartbeat time.Time
	Version       string
	// Delivered is the nameserver field of its current snapshot (nil:
	// none: off, unsupported or not approved).
	Delivered *apiv1.NodeNameserver
}

// Nameserver returns server id's nameserver view.
func (s *Service) Nameserver(id string) NameserverView {
	s.mu.Lock()
	defer s.mu.Unlock()
	var v NameserverView
	if e := s.dns.reps[id]; e != nil {
		rep := e.rep
		v.Report, v.ReportedAt = &rep, e.at
	}
	if ns := s.nodes[id]; ns != nil {
		v.Conn, v.LastHeartbeat, v.Version = ns.conn, ns.lastHB, ns.version
		if ns.snap != nil && ns.snap.Nameserver != nil {
			d := *ns.snap.Nameserver
			v.Delivered = &d
		}
	}
	if v.Conn == "" {
		v.Conn = apiv1.ConnUnknown
	}
	return v
}

// nodeDNSRoutes registers the zone content download on the node listener:
//
//	GET /node/v1/dns/zones/{id}/{sha256}   eridian.nameserver_zone/v1 bytes
//
// A server gets only content its current snapshot names.
func (s *Service) nodeDNSRoutes(mux *http.ServeMux, na NodeAuth, from NodeFrom) {
	mux.Handle("GET /node/v1/dns/zones/{id}/{sha256}", na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		n, ok := from(r.Context())
		if !ok {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "node identity required"))
			return
		}
		id, sum := r.PathValue("id"), r.PathValue("sha256")
		if apiv1.ValidateID(id, apiv1.PrefixDNSDomain) != nil || !apiv1.ValidSHA256Hex(sum) {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "a domain ID and 64 lowercase hex digits are required"))
			return
		}
		s.mu.Lock()
		named := false
		if ns := s.nodes[n.ID]; ns != nil && ns.snap != nil && ns.snap.Nameserver != nil {
			named = slices.ContainsFunc(ns.snap.Nameserver.Domains, func(d apiv1.NodeDNSDomain) bool { return d.ID == id && d.SHA256 == sum })
		}
		s.mu.Unlock()
		if !named {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodePermissionDenied, "this server's snapshot does not name that domain content"))
			return
		}
		st, err := s.store()
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		var body []byte
		err = st.View(r.Context(), func(rt *store.ReadTx) error {
			var have string
			err := rt.QueryRow(`SELECT sha256, content FROM dns_zone_content WHERE domain_id = ?`, id).Scan(&have, &body)
			if err == sql.ErrNoRows || (err == nil && have != sum) {
				return apiv1.NewError(apiv1.CodeNotFound, "the domain's content moved on; the next snapshot names the current one")
			}
			return store.DBError(r.Context(), err, "read zone content")
		})
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"`+sum+`"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})))
}

package agentsettings

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// Node settings (card ST3): the cluster default record
// (apiv1.NodeDefaultsID), the node keys held in AgentSettings.Values and
// the one-time import of the values a node's configuration file sets.

// valueWarnings explains risky node value changes.
func valueWarnings(cur, next map[string]json.RawMessage) []apiv1.TransportProblem {
	var out []apiv1.TransportProblem
	num := func(raw json.RawMessage) (int64, bool) {
		if raw == nil {
			return 0, false
		}
		n, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
		return n, err == nil
	}
	if a, ok := num(cur[apiv1.NodeKeyCacheMax]); ok {
		if b, ok := num(next[apiv1.NodeKeyCacheMax]); ok && b < a {
			out = append(out, apiv1.TransportProblem{Field: "values." + apiv1.NodeKeyCacheMax,
				Message: "a smaller proxy cache evicts the least recently used entries at once"})
		}
	}
	if string(next[apiv1.NodeKeyLogLevel]) == `"debug"` && string(cur[apiv1.NodeKeyLogLevel]) != `"debug"` {
		out = append(out, apiv1.TransportProblem{Field: "values." + apiv1.NodeKeyLogLevel,
			Message: "debug logging is verbose; turn it back off after troubleshooting"})
	}
	if _, ok := next[apiv1.NodeKeyOriginNetworks]; ok {
		var nets []string
		_ = json.Unmarshal(next[apiv1.NodeKeyOriginNetworks], &nets)
		for _, n := range nets {
			if n == "0.0.0.0/0" || n == "::/0" {
				out = append(out, apiv1.TransportProblem{Field: "values." + apiv1.NodeKeyOriginNetworks,
					Message: n + " allows every address, including loopback and link-local"})
			}
		}
	}
	return out
}

// typedFile maps a typed card 42b knob's catalog key to its field.
func typedFile(a *apiv1.AgentSettings, key string) **int {
	switch key {
	case apiv1.NodeKeyTransferCap:
		return &a.TransferCapMiB
	case apiv1.NodeKeyReportInterval:
		return &a.ReportIntervalSeconds
	case apiv1.NodeKeyScanIntervalMins:
		return &a.ScanIntervalMinutes
	}
	return nil
}

func typedEff(e apiv1.AgentEffective, key string) int {
	switch key {
	case apiv1.NodeKeyTransferCap:
		return e.TransferCapMiB
	case apiv1.NodeKeyReportInterval:
		return e.ReportIntervalSeconds
	case apiv1.NodeKeyScanIntervalMins:
		return e.ScanIntervalMinutes
	}
	return 0
}

// fileState is node id's configuration file view: what the file sets and
// which of those values the effective settings shadow.
func (s *Service) fileState(id string, res apiv1.NodeResolution) apiv1.NodeFileState {
	var out apiv1.NodeFileState
	if s.opts.Config == nil {
		return out
	}
	rep, ok := s.opts.Config(id)
	if !ok {
		return out
	}
	out.Reported = true
	out.Values = rep.FileSettings
	out.CertificateFiles, out.CertificateNames = rep.CertificateFiles, rep.CertificateNames
	out.Roots, out.OriginCredentialNames = rep.Roots, rep.OriginCredentialNames
	for k, v := range rep.FileSettings {
		var shadowed bool
		if typedFile(&apiv1.AgentSettings{}, k) != nil {
			var n int
			_ = json.Unmarshal(v, &n)
			e := typedEff(res.Effective, k)
			shadowed = e != 0 && e != n
		} else if eff, ok := res.Values[k]; ok {
			c, err := apiv1.CheckNodeValue(k, v)
			shadowed = err != nil || !bytes.Equal(c, eff)
		}
		if shadowed {
			out.Shadowed = append(out.Shadowed, k)
		}
	}
	sort.Strings(out.Shadowed)
	return out
}

// Import imports the values node nodeID's configuration file sets (card
// ST3), once per key: a key not imported yet is recorded in the node's
// record as imported and, when the file value differs from what the node
// would otherwise resolve to and the record does not set the key, set in
// the record. After that the file is a seed only. Returns the keys set.
func (s *Service) Import(ctx context.Context, nodeID string, rep apiv1.NodeConfigReport) ([]string, error) {
	if len(rep.FileSettings) == 0 {
		return nil, nil
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	actor := apiv1.Actor{Kind: apiv1.ActorSystem, ID: apiv1.SettingsImportActor}
	var set []string
	wrote := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		set, wrote = nil, false
		w, err := load(&tx.ReadTx)
		if err != nil {
			return err
		}
		n, err := w.node(nodeID)
		if err != nil || !live(n) {
			return err
		}
		cur, exists := w.recs[nodeID]
		if !exists {
			if _, gerr := tx.Get(apiv1.ResourceAgentSettings, nodeID); gerr == nil {
				return nil // unreadable record: leave it to the operator
			}
			cur = blank()
		}
		res, _ := w.resolveFull(n)
		next := cur
		next.Values = cloneValues(cur.Values)
		next.Imported = slices.Clone(cur.Imported)
		keys := make([]string, 0, len(rep.FileSettings))
		for k := range rep.FileSettings {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		defaults := apiv1.KeyIndex(apiv1.NodeSettingKeys())
		for _, k := range keys {
			if slices.Contains(next.Imported, k) || len(next.Imported) >= 64 {
				continue
			}
			raw := rep.FileSettings[k]
			if p := typedFile(&next, k); p != nil {
				var v int
				if json.Unmarshal(raw, &v) != nil {
					continue
				}
				next.Imported = append(next.Imported, k)
				if *p == nil && typedEff(res.Effective, k) != v {
					*p = &v
					set = append(set, k)
				}
				continue
			}
			c, err := apiv1.CheckNodeValue(k, raw)
			if err != nil {
				continue // the catalog bounds it more tightly: leave the file in charge
			}
			next.Imported = append(next.Imported, k)
			if _, has := next.Values[k]; has {
				continue
			}
			would, ok := res.Values[k]
			if !ok {
				would = defaults[k].Default
			}
			if bytes.Equal(c, would) {
				continue
			}
			if next.Values == nil {
				next.Values = map[string]json.RawMessage{}
			}
			next.Values[k] = c
			set = append(set, k)
		}
		if len(next.Imported) == len(cur.Imported) {
			return nil
		}
		if next.Validate() != nil {
			return nil
		}
		summary := "imported from the configuration file: nothing differed"
		if len(set) > 0 {
			summary = "imported from the configuration file: " + apiv1.AgentSummary(apiv1.DiffAgentSettings(&cur, &next))
		}
		hist, err := readHistory(&tx.ReadTx, nodeID)
		if err != nil {
			return err
		}
		next.Note = "imported from the configuration file"
		wrote = true
		return s.writeRec(tx, actor, apiv1.SettingsImportUpdater, nodeID, exists, cur, hist, next, summary)
	})
	if err != nil {
		return nil, err
	}
	if wrote {
		s.opts.Logger.Info("node settings imported from the configuration file", "node_id", nodeID, "set", set)
		if s.opts.Changed != nil {
			s.opts.Changed()
		}
	}
	return set, nil
}

func cloneValues(m map[string]json.RawMessage) map[string]json.RawMessage {
	if m == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// GetDefaults returns the cluster default record's view.
func (s *Service) GetDefaults(ctx context.Context) (apiv1.NodeDefaults, error) {
	w, err := s.view(ctx)
	if err != nil {
		return apiv1.NodeDefaults{}, err
	}
	out := apiv1.NodeDefaults{Schema: apiv1.SchemaNodeDefaults, Settings: w.record(apiv1.NodeDefaultsID),
		Keys: apiv1.NodeSettingKeys(), HeartbeatLimit: s.heartbeat()}
	for _, n := range w.nodes {
		if n.Membership != apiv1.MembershipApproved {
			continue
		}
		out.Servers++
		res, _ := w.resolveFull(n)
		inherits := false
		for _, src := range res.ValueSources {
			inherits = inherits || src == apiv1.AgentSourceCluster
		}
		for _, src := range []apiv1.AgentSource{res.Sources.TransferCapMiB, res.Sources.ReportIntervalSeconds, res.Sources.ScanIntervalMinutes} {
			inherits = inherits || src == apiv1.AgentSourceCluster
		}
		if inherits {
			out.Inheriting++
		}
	}
	return out, nil
}

// DefaultsRoutes registers the cluster default record (card ST3):
//
//	GET  /api/v1/settings/node           cluster.read  eridian.node_defaults/v1 + ETag
//	POST /api/v1/settings/node/validate  cluster.read  eridian.agent_settings/v1 -> eridian.agent_settings_validation/v1
//	PUT  /api/v1/settings/node           cluster.edit  If-Match + eridian.agent_settings/v1 -> eridian.node_defaults/v1
//	GET  /api/v1/settings/node/history   cluster.read  eridian.agent_settings_history/v1
//	POST /api/v1/settings/node/rollback  cluster.edit  If-Match + eridian.version_rollback/v1 -> eridian.node_defaults/v1
func (s *Service) DefaultsRoutes(mux *http.ServeMux, a *auth.Service, handle func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler) {
	mux.Handle("GET /api/v1/settings/node/history", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.History(r.Context(), apiv1.NodeDefaultsID, false)
		if err != nil {
			return err
		}
		write(w, 0, v)
		return nil
	}))
	mux.Handle("POST /api/v1/settings/node/rollback", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, rb, err := readRollback(w, r)
		if err != nil {
			return err
		}
		p, _ := auth.PrincipalFrom(r.Context())
		if err := s.Rollback(r.Context(), p.Actor(), apiv1.NodeDefaultsID, false, rev, rb); err != nil {
			return err
		}
		v, err := s.GetDefaults(r.Context())
		if err != nil {
			return err
		}
		write(w, v.Settings.Revision, v)
		return nil
	}))
	mux.Handle("GET /api/v1/settings/node", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.GetDefaults(r.Context())
		if err != nil {
			return err
		}
		write(w, v.Settings.Revision, v)
		return nil
	}))
	mux.Handle("POST /api/v1/settings/node/validate", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		next, err := readSettings(w, r)
		if err != nil {
			return err
		}
		v, err := s.Validate(r.Context(), apiv1.NodeDefaultsID, false, next)
		if err != nil {
			return err
		}
		write(w, 0, v)
		return nil
	}))
	mux.Handle("PUT /api/v1/settings/node", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		next, err := readSettings(w, r)
		if err != nil {
			return err
		}
		p, _ := auth.PrincipalFrom(r.Context())
		if err := s.Put(r.Context(), p.Actor(), apiv1.NodeDefaultsID, false, rev, next); err != nil {
			return err
		}
		v, err := s.GetDefaults(r.Context())
		if err != nil {
			return err
		}
		write(w, v.Settings.Revision, v)
		return nil
	}))
}

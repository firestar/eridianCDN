package control

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// Node settings and stored origin credentials (card ST3).
//
// Snapshots of approved nodes carry the node's resolved node settings
// (ClusterSnapshot.node_settings, from the agent settings records incl.
// the cluster default record apiv1.NodeDefaultsID) and, for edges, the
// references of the stored origin.s3 credentials their services use
// (never the keys). Edges fetch the keys over the node listener
// (POST /node/v1/origin-credentials); the controller answers only the
// references in the edge's current snapshot, so an edge that stops
// serving a service loses access with the next rebuild.

// readOriginCredentials lists the stored origin.s3 credentials (metadata
// only) by ID.
func readOriginCredentials(r *store.ReadTx) (map[string]apiv1.NodeOriginCredential, error) {
	out := map[string]apiv1.NodeOriginCredential{}
	err := listAll(r, apiv1.ResourceStoredCredential, func(res store.Resource) error {
		var sc apiv1.StoredCredential
		if json.Unmarshal(res.Data, &sc) != nil || sc.Kind != apiv1.CredentialKindOriginS3 {
			return nil
		}
		out[res.ID] = apiv1.NodeOriginCredential{ID: res.ID, Name: sc.Name, Revision: res.Revision}
		return nil
	})
	return out, err
}

// expandRegistry adds stored origin credentials to the card 26b owner
// registry: a credential referenced by ID is bound to the customers of
// its name.
func expandRegistry(reg map[string][]string, creds map[string]apiv1.NodeOriginCredential) map[string][]string {
	if len(creds) == 0 {
		return reg
	}
	out := make(map[string][]string, len(reg)+len(creds))
	for k, v := range reg {
		out[k] = v
	}
	for id, c := range creds {
		if owners, ok := reg[c.Name]; ok {
			out[id] = owners
		}
	}
	return out
}

// ResolveOriginRef maps a credential_ref to a stored origin credential:
// by ID, else by name (an imported file credential). ok false: the edge's
// own file credential applies.
func ResolveOriginRef(ref string, creds map[string]apiv1.NodeOriginCredential) (apiv1.NodeOriginCredential, bool) {
	if ref == "" {
		return apiv1.NodeOriginCredential{}, false
	}
	if c, ok := creds[ref]; ok {
		return c, true
	}
	var best apiv1.NodeOriginCredential
	found := false
	for _, c := range creds {
		if c.Name == ref && (!found || c.ID < best.ID) {
			best, found = c, true
		}
	}
	return best, found
}

// originRefs lists the stored credentials a node's delivered services use.
func originRefs(services []apiv1.NodeService, creds map[string]apiv1.NodeOriginCredential) []apiv1.NodeOriginCredential {
	if len(creds) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []apiv1.NodeOriginCredential
	for _, sv := range services {
		for _, e := range sv.Endpoints {
			if c, ok := ResolveOriginRef(e.CredentialRef, creds); ok && !seen[c.ID] {
				seen[c.ID] = true
				out = append(out, c)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > apiv1.MaxNodeOriginCredentials {
		out = out[:apiv1.MaxNodeOriginCredentials]
	}
	return out
}

// resolveNode is n's full node settings resolution (cards 42b and ST3).
func resolveNode(cs clusterState, n apiv1.NodeIdentity) apiv1.NodeResolution {
	var override, cluster *apiv1.AgentSettings
	if rec, ok := cs.agent[n.ID]; ok {
		override = &rec
	}
	if rec, ok := cs.agent[apiv1.NodeDefaultsID]; ok {
		cluster = &rec
	}
	refs := make([]apiv1.AgentGroupRef, 0, len(n.GroupIDs))
	for _, g := range n.GroupIDs {
		grp, ok := cs.groups[g]
		if !ok {
			continue
		}
		ref := apiv1.AgentGroupRef{GroupID: g, Name: grp.Name}
		if rec, ok := cs.agent[g]; ok {
			ref.Settings = &rec
		}
		refs = append(refs, ref)
	}
	return apiv1.ResolveNode(override, refs, cluster)
}

func valuesOf(snap *apiv1.ClusterSnapshot) string { return snap.NodeSettings.Hash() }

// ---- configuration reports ----

// NodeConfig returns node id's last configuration report (ok false: none
// since this controller started).
func (s *Service) NodeConfig(id string) (apiv1.NodeConfigReport, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	if ns == nil || ns.config == nil {
		return apiv1.NodeConfigReport{}, false
	}
	return *ns.config, true
}

// NodeConfigs returns every node's last configuration report.
func (s *Service) NodeConfigs() map[string]apiv1.NodeConfigReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]apiv1.NodeConfigReport{}
	for id, ns := range s.nodes {
		if ns.config != nil {
			out[id] = *ns.config
		}
	}
	return out
}

// observeConfigLocked records hb's configuration report; it returns the
// report when it changed (then Options.ConfigReported runs). Callers hold
// s.mu.
func (ns *nodeState) observeConfigLocked(hb apiv1.Heartbeat) *apiv1.NodeConfigReport {
	if hb.Config == nil {
		return nil
	}
	b, _ := json.Marshal(hb.Config)
	h := string(b)
	if h == ns.configKey {
		return nil
	}
	c := *hb.Config
	ns.config, ns.configKey = &c, h
	return &c
}

// ---- origin credential delivery ----

// OriginCredentialEdges maps each stored origin credential ID to the
// nodes whose current snapshot references it.
func (s *Service) OriginCredentialEdges() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]string{}
	for id, ns := range s.nodes {
		if ns.snap == nil {
			continue
		}
		for _, c := range ns.snap.OriginCredentials {
			out[c.ID] = append(out[c.ID], id)
		}
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

// allowedOriginCreds returns the references in node id's current
// snapshot (only approved nodes).
func (s *Service) allowedOriginCreds(id string) map[string]apiv1.NodeOriginCredential {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.nodes[id]
	if ns == nil || ns.snap == nil || ns.snap.Node.Membership != apiv1.MembershipApproved {
		return nil
	}
	out := make(map[string]apiv1.NodeOriginCredential, len(ns.snap.OriginCredentials))
	for _, c := range ns.snap.OriginCredentials {
		out[c.ID] = c
	}
	return out
}

// FetchOriginCredentials answers an edge's fetch: the keys of the
// requested credentials its current snapshot references.
func (s *Service) FetchOriginCredentials(ctx context.Context, nodeID string, req apiv1.OriginCredentialFetch) (apiv1.OriginCredentialBundle, error) {
	out := apiv1.OriginCredentialBundle{Schema: apiv1.SchemaOriginCredentialBundle, Credentials: []apiv1.OriginCredentialMaterial{}}
	if s.opts.OriginCredentialKeys == nil {
		return out, apiv1.NewError(apiv1.CodeUnavailable, "stored origin credentials are not available on this controller")
	}
	allowed := s.allowedOriginCreds(nodeID)
	var ids []string
	for _, id := range req.IDs {
		if _, ok := allowed[id]; ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		} else if !ok {
			out.Missing = append(out.Missing, id)
		}
	}
	for _, id := range ids {
		keys, err := s.opts.OriginCredentialKeys(ctx, id)
		if err != nil || !keys.Valid() {
			s.log.Warn("stored origin credential unreadable", "credential", id, "node_id", nodeID, "err", err)
			out.Missing = append(out.Missing, id)
			continue
		}
		c := allowed[id]
		out.Credentials = append(out.Credentials, apiv1.OriginCredentialMaterial{ID: id, Name: c.Name, Revision: c.Revision, OriginKeys: keys})
	}
	s.log.Info("origin credentials delivered", "node_id", nodeID, "count", len(out.Credentials), "refused", len(out.Missing))
	return out, nil
}

// ---- import from edge ----

// OriginImportTTL bounds how long an import request waits for the edge's
// upload; later it reports failed (expired) and the edge is no longer
// asked.
const OriginImportTTL = 24 * time.Hour

func importKey(nodeID, name string) string { return nodeID + "/" + name }

// RequestOriginUpload asks node nodeID to upload its file credential name
// with its next snapshot (actor/factor are the requester's, kept for the
// stored credential's audit). The request is persisted in
// control_origin_imports first, so it survives a controller restart.
func (s *Service) RequestOriginUpload(ctx context.Context, nodeID, name string, actor apiv1.Actor, factor string) (apiv1.OriginCredentialImportState, error) {
	st := apiv1.OriginCredentialImportState{NodeID: nodeID, Name: name, State: apiv1.OriginImportPending,
		RequestedBy: actor.ID, RequestedAt: s.now().UTC().Truncate(time.Second)}
	im := &originImport{state: st, actor: actor, factor: factor}
	if err := s.persistImport(ctx, im); err != nil {
		return apiv1.OriginCredentialImportState{}, err
	}
	s.mu.Lock()
	if s.imports == nil {
		s.imports = map[string]*originImport{}
	}
	s.imports[importKey(nodeID, name)] = im
	s.mu.Unlock()
	s.forceRebuild()
	return st, nil
}

type originImport struct {
	state  apiv1.OriginCredentialImportState
	actor  apiv1.Actor
	factor string
}

// expired: a pending request older than OriginImportTTL.
func (im *originImport) expired(now time.Time) bool {
	return im.state.State == apiv1.OriginImportPending && now.Sub(im.state.RequestedAt) > OriginImportTTL
}

// view is the request's reported state (an expired request reports
// failed).
func (im *originImport) view(now time.Time) apiv1.OriginCredentialImportState {
	st := im.state
	if im.expired(now) {
		st.State = apiv1.OriginImportFailed
		st.Error = string(apiv1.CodeDeadlineExceeded) + ": the edge did not upload the credential within " + OriginImportTTL.String() + "; request the import again"
	}
	return st
}

// OriginImports lists import requests (newest first).
func (s *Service) OriginImports() []apiv1.OriginCredentialImportState {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]apiv1.OriginCredentialImportState, 0, len(s.imports))
	for _, im := range s.imports {
		out = append(out, im.view(now))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].RequestedAt.Equal(out[j].RequestedAt) {
			return out[i].RequestedAt.After(out[j].RequestedAt)
		}
		return importKey(out[i].NodeID, out[i].Name) < importKey(out[j].NodeID, out[j].Name)
	})
	return out
}

// pendingUploadsLocked lists pending (unexpired) upload names by node.
// Callers hold s.mu.
func (s *Service) pendingUploadsLocked() map[string][]string {
	now := s.now()
	out := map[string][]string{}
	for _, im := range s.imports {
		if im.state.State == apiv1.OriginImportPending && !im.expired(now) {
			out[im.state.NodeID] = append(out[im.state.NodeID], im.state.Name)
		}
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

// UploadOriginCredential stores an upload a pending import asked for.
func (s *Service) UploadOriginCredential(ctx context.Context, nodeID string, up apiv1.OriginCredentialUpload) (apiv1.OriginCredentialImportState, error) {
	key := importKey(nodeID, up.Name)
	s.mu.Lock()
	im := s.imports[key]
	if im == nil || im.state.State != apiv1.OriginImportPending || im.expired(s.now()) {
		s.mu.Unlock()
		return apiv1.OriginCredentialImportState{}, apiv1.NewError(apiv1.CodePermissionDenied, "no pending import asks this node for that credential")
	}
	actor, factor := im.actor, im.factor
	s.mu.Unlock()
	var (
		id  string
		err error
	)
	if s.opts.OriginCredentialImported == nil {
		err = apiv1.NewError(apiv1.CodeUnavailable, "stored origin credentials are not available on this controller")
	} else {
		id, err = s.opts.OriginCredentialImported(ctx, actor, factor, up)
	}
	s.mu.Lock()
	var (
		st   apiv1.OriginCredentialImportState
		save *originImport
	)
	if im = s.imports[key]; im != nil {
		if err != nil {
			im.state.State, im.state.Error = apiv1.OriginImportFailed, string(apiv1.CodeOf(err))+": "+errMessage(err)
		} else {
			im.state.State, im.state.CredentialID, im.state.Error = apiv1.OriginImportDone, id, ""
		}
		st = im.state
		c := *im
		save = &c
	}
	s.mu.Unlock()
	if save != nil {
		// The credential (if any) is stored already; a lost outcome row
		// only leaves the request pending, and a repeated upload is then
		// refused as a duplicate name.
		if perr := s.persistImport(ctx, save); perr != nil {
			s.log.Warn("origin credential import outcome not persisted", "node_id", nodeID, "name", up.Name, "err", perr)
		}
	}
	s.forceRebuild()
	return st, err
}

const upsertImport = `INSERT INTO control_origin_imports (node_id, name, state, error, credential_id, requested_by, requested_at,
	actor, factor, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (node_id, name) DO UPDATE SET state = excluded.state, error = excluded.error,
	credential_id = excluded.credential_id, requested_by = excluded.requested_by, requested_at = excluded.requested_at,
	actor = excluded.actor, factor = excluded.factor, updated_at = excluded.updated_at`

// persistImport writes im's row (metadata only; no store: in memory only,
// unit tests).
func (s *Service) persistImport(ctx context.Context, im *originImport) error {
	if s.src == nil {
		return nil
	}
	actor, _ := json.Marshal(im.actor)
	st := im.state
	return s.write(ctx, nil, nil, func(tx *store.Tx) error {
		_, err := tx.Exec(upsertImport, st.NodeID, st.Name, st.State, st.Error, st.CredentialID, st.RequestedBy,
			store.Nanos(st.RequestedAt), string(actor), im.factor, store.Nanos(s.now()))
		return err
	})
}

// loadOriginImports reads control_origin_imports into s.imports (Start,
// before the first rebuild, so pending requests are asked again).
// Callers hold s.mu.
func (s *Service) loadOriginImportsLocked(ctx context.Context, r *store.ReadTx) error {
	rows, err := r.Query(`SELECT node_id, name, state, error, credential_id, requested_by, requested_at, actor, factor
		FROM control_origin_imports`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			im    originImport
			at    int64
			actor string
		)
		if err := rows.Scan(&im.state.NodeID, &im.state.Name, &im.state.State, &im.state.Error, &im.state.CredentialID,
			&im.state.RequestedBy, &at, &actor, &im.factor); err != nil {
			return store.DBError(ctx, err, "read origin credential imports")
		}
		im.state.RequestedAt = store.FromNanos(at).UTC()
		_ = json.Unmarshal([]byte(actor), &im.actor)
		if s.imports == nil {
			s.imports = map[string]*originImport{}
		}
		s.imports[importKey(im.state.NodeID, im.state.Name)] = &im
	}
	return store.DBError(ctx, rows.Err(), "read origin credential imports")
}

func errMessage(err error) string {
	if ae, ok := err.(*apiv1.Error); ok {
		return ae.Message
	}
	return "upload failed"
}

// nodeOriginRoutes registers the edge endpoints on the node listener:
//
//	POST /node/v1/origin-credentials         eridian.origin_credential_fetch/v1 -> eridian.origin_credential_bundle/v1
//	POST /node/v1/origin-credentials/upload  eridian.origin_credential_upload/v1 -> 204
func (s *Service) nodeOriginRoutes(mux *http.ServeMux, na NodeAuth, from NodeFrom) {
	mux.Handle("POST /node/v1/origin-credentials", na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		n, ok := from(r.Context())
		if !ok {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "node identity required"))
			return
		}
		var req apiv1.OriginCredentialFetch
		if err := readJSONLimit(w, r, 64<<10, apiv1.SchemaOriginCredentialFetch, &req); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		out, err := s.FetchOriginCredentials(r.Context(), n.ID, req)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
	})))
	mux.Handle("POST /node/v1/origin-credentials/upload", na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		n, ok := from(r.Context())
		if !ok {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "node identity required"))
			return
		}
		var up apiv1.OriginCredentialUpload
		if err := readJSONLimit(w, r, 64<<10, apiv1.SchemaOriginCredentialUpload, &up); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		if _, err := s.UploadOriginCredential(r.Context(), n.ID, up); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})))
}

// forceRebuild rebuilds snapshots soon even when the event log did not
// move (import requests are not events).
func (s *Service) forceRebuild() {
	s.modeDirty.Store(true)
	s.Notify()
}

package shares

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// Conflicts, retained versions and operator actions (card 24). Content
// never passes through the controller: members report their open
// conflicts and retained versions in heartbeats, and execute restore and
// resolve actions delivered with their snapshots; every resulting change
// replicates between members as a normal edit.

// maxListedActions bounds GET .../actions.
const maxListedActions = 500

func decodeAction(res store.Resource) (apiv1.ShareActionRecord, error) {
	var rec apiv1.ShareActionRecord
	if err := json.Unmarshal(res.Data, &rec); err != nil {
		return rec, apiv1.Wrap(apiv1.CodeInternal, err, "decode share action")
	}
	rec.Revision = res.Revision
	return rec, nil
}

// shareMembers lists share's memberships (node ID order).
func shareMembers(r *store.ReadTx, shareID string) ([]apiv1.ShareMember, error) {
	var out []apiv1.ShareMember
	suffix := "." + shareID
	err := listAll(r, apiv1.ResourceShareMember, "", func(res store.Resource) (bool, error) {
		if !strings.HasSuffix(res.ID, suffix) {
			return true, nil
		}
		m, err := decodeMember(res)
		out = append(out, m)
		return err == nil, err
	})
	return out, err
}

// CreateAction asks member req.NodeID of share to restore a retained
// version or resolve a conflict it reported.
func (s *Service) CreateAction(ctx context.Context, actor apiv1.Actor, shareID string, req apiv1.ShareActionRequest) (apiv1.ShareActionRecord, error) {
	var rec apiv1.ShareActionRecord
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return rec, err
	}
	if err := req.Validate(); err != nil {
		return rec, err
	}
	st, err := s.store()
	if err != nil {
		return rec, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if _, err := loadShare(&tx.ReadTx, shareID); err != nil {
			return err
		}
		res, err := tx.Get(apiv1.ResourceShareMember, apiv1.ShareMemberID(req.NodeID, shareID))
		if err != nil {
			if apiv1.CodeOf(err) == apiv1.CodeNotFound {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s is not a member of share %s", req.NodeID, shareID).WithField("node_id")
			}
			return err
		}
		m, err := decodeMember(res)
		if err != nil {
			return err
		}
		if !m.Role.Receives() {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "member %s is %s: only receiving members keep versions and conflicts", req.NodeID, m.Role).WithField("node_id")
		}
		pending := 0
		if err := listAll(&tx.ReadTx, apiv1.ResourceShareAction, "", func(res store.Resource) (bool, error) {
			o, err := decodeAction(res)
			if err == nil && o.State == apiv1.ActionPending && o.NodeID == req.NodeID && o.ShareID == shareID {
				pending++
			}
			return err == nil, err
		}); err != nil {
			return err
		}
		if pending >= apiv1.MaxNodeShareActions {
			return apiv1.Errorf(apiv1.CodeResourceExhausted, "member %s already has %d pending actions in share %s", req.NodeID, pending, shareID)
		}
		rec = apiv1.ShareActionRecord{Schema: apiv1.SchemaShareAction, ShareID: shareID, NodeID: req.NodeID,
			Action: apiv1.ShareAction{ID: apiv1.NewID(apiv1.PrefixShareAction), Kind: req.Kind, Path: req.Path,
				VersionID: req.VersionID, ConflictID: req.ConflictID, Resolution: req.Resolution},
			State: apiv1.ActionPending, CreatedAt: tx.Now().UTC(), Actor: actor, Revision: 1}
		data := map[string]any{"share_id": shareID, "node_id": req.NodeID, "kind": req.Kind, "path": req.Path}
		if req.Resolution != "" {
			data["resolution"] = req.Resolution
		}
		_, err = tx.Create(apiv1.ResourceShareAction, rec.Action.ID, mustJSON(rec), store.Change{Actor: actor,
			Summary: "share " + string(req.Kind) + " requested", EventData: mustJSON(data)})
		return err
	})
	if err == nil {
		s.changed()
	}
	return rec, err
}

// GetAction returns one action of share.
func (s *Service) GetAction(ctx context.Context, shareID, id string) (rec apiv1.ShareActionRecord, err error) {
	if err := validID(id, apiv1.PrefixShareAction, "id"); err != nil {
		return rec, err
	}
	st, err := s.store()
	if err != nil {
		return rec, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceShareAction, id)
		if err != nil {
			return err
		}
		rec, err = decodeAction(res)
		if err == nil && rec.ShareID != shareID {
			return apiv1.Errorf(apiv1.CodeNotFound, "share action %s not found", id)
		}
		return err
	})
	return rec, err
}

// ListActions lists share's actions, newest first.
func (s *Service) ListActions(ctx context.Context, shareID string) (apiv1.ShareActionList, error) {
	out := apiv1.ShareActionList{Schema: apiv1.SchemaShareActionList, ShareID: shareID, Items: []apiv1.ShareActionRecord{}}
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return out, err
	}
	st, err := s.store()
	if err != nil {
		return out, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		if _, err := loadShare(r, shareID); err != nil {
			return err
		}
		return listAll(r, apiv1.ResourceShareAction, "", func(res store.Resource) (bool, error) {
			rec, err := decodeAction(res)
			if err == nil && rec.ShareID == shareID {
				out.Items = append(out.Items, rec)
			}
			return err == nil, err
		})
	})
	slices.SortFunc(out.Items, func(a, b apiv1.ShareActionRecord) int { return b.CreatedAt.Compare(a.CreatedAt) })
	if len(out.Items) > maxListedActions {
		out.Items = out.Items[:maxListedActions]
	}
	return out, err
}

// RecordActionResults stores the outcomes node reported for its pending
// actions (control.Options.ShareActions). Results for other nodes'
// actions, unknown or finished actions are ignored.
func (s *Service) RecordActionResults(ctx context.Context, nodeID string, results map[string][]apiv1.ShareActionResult) {
	st, err := s.store()
	if err != nil {
		return
	}
	changed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		for shareID, rs := range results {
			for _, res := range rs {
				if apiv1.ValidateID(res.ID, apiv1.PrefixShareAction) != nil || (res.State != apiv1.ActionDone && res.State != apiv1.ActionFailed) {
					continue
				}
				row, err := tx.Get(apiv1.ResourceShareAction, res.ID)
				if err != nil {
					continue
				}
				rec, err := decodeAction(row)
				if err != nil || rec.State != apiv1.ActionPending || rec.NodeID != nodeID || rec.ShareID != shareID {
					continue
				}
				at := res.At.UTC()
				if at.IsZero() {
					at = tx.Now().UTC()
				}
				rec.State, rec.FinishedAt = res.State, &at
				rec.Message = res.Message
				if len(rec.Message) > 1024 {
					rec.Message = rec.Message[:1024]
				}
				rec.Revision = row.Revision + 1
				node := apiv1.Actor{Kind: apiv1.ActorNode, ID: nodeID}
				if _, err := tx.Update(apiv1.ResourceShareAction, rec.Action.ID, row.Revision, mustJSON(rec), store.Change{Actor: node,
					Summary:   "share " + string(rec.Action.Kind) + " " + string(res.State),
					EventData: mustJSON(map[string]any{"share_id": shareID, "node_id": nodeID, "state": res.State, "message": rec.Message})}); err != nil {
					return err
				}
				changed = true
			}
		}
		return nil
	})
	if err != nil {
		s.log.Warn("could not record share action results", "node_id", nodeID, "err", err)
		return
	}
	if changed {
		s.changed()
	}
}

// reportsOf returns each member's last report for share.
func (s *Service) reportsOf(ctx context.Context, shareID string) ([]apiv1.ShareMember, map[string]apiv1.ShareReport, error) {
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return nil, nil, err
	}
	st, err := s.store()
	if err != nil {
		return nil, nil, err
	}
	var ms []apiv1.ShareMember
	err = st.View(ctx, func(r *store.ReadTx) error {
		if _, err := loadShare(r, shareID); err != nil {
			return err
		}
		ms, err = shareMembers(r, shareID)
		return err
	})
	reps := map[string]apiv1.ShareReport{}
	if err != nil || s.opts.Reports == nil {
		return ms, reps, err
	}
	for _, m := range ms {
		if all, _ := s.opts.Reports.ShareReports(m.NodeID); all != nil {
			if rep, ok := all[shareID]; ok {
				reps[m.NodeID] = rep
			}
		}
	}
	return ms, reps, nil
}

// Conflicts lists the open conflicts the share's members last reported,
// newest first.
func (s *Service) Conflicts(ctx context.Context, shareID string) (apiv1.ShareConflicts, error) {
	out := apiv1.ShareConflicts{Schema: apiv1.SchemaShareConflicts, ShareID: shareID, Items: []apiv1.NodeConflict{}}
	ms, reps, err := s.reportsOf(ctx, shareID)
	if err != nil {
		return out, err
	}
	for _, m := range ms {
		rep := reps[m.NodeID]
		out.Total += rep.ConflictCount
		for _, c := range rep.Conflicts {
			out.Items = append(out.Items, apiv1.NodeConflict{NodeID: m.NodeID, ShareConflict: c})
		}
	}
	slices.SortStableFunc(out.Items, func(a, b apiv1.NodeConflict) int { return b.DetectedAt.Compare(a.DetectedAt) })
	return out, nil
}

// Versions lists the retained versions the share's members last
// reported, newest first, optionally for one node and/or path.
func (s *Service) Versions(ctx context.Context, shareID, nodeID, path string) (apiv1.ShareVersions, error) {
	out := apiv1.ShareVersions{Schema: apiv1.SchemaShareVersions, ShareID: shareID, Items: []apiv1.NodeVersion{}}
	if nodeID != "" {
		if err := validID(nodeID, apiv1.PrefixNode, "node_id"); err != nil {
			return out, err
		}
	}
	ms, reps, err := s.reportsOf(ctx, shareID)
	if err != nil {
		return out, err
	}
	for _, m := range ms {
		if nodeID != "" && m.NodeID != nodeID {
			continue
		}
		rep := reps[m.NodeID]
		if path == "" {
			out.Total += rep.VersionCount
			out.Bytes += rep.RetainedBytes
		}
		for _, v := range rep.Versions {
			if path == "" || v.Path == path {
				out.Items = append(out.Items, apiv1.NodeVersion{NodeID: m.NodeID, RetainedVersion: v})
				if path != "" {
					out.Total++
					out.Bytes += v.Size
				}
			}
		}
	}
	slices.SortStableFunc(out.Items, func(a, b apiv1.NodeVersion) int { return b.RetainedAt.Compare(a.RetainedAt) })
	return out, nil
}

// Files lists the paths the share's members reported their current
// versions of (PG3), most recently changed first, each with its state
// across members; with path, only that path and every member's copy with
// its relation to the newest version.
func (s *Service) Files(ctx context.Context, shareID, path string) (apiv1.ShareFiles, error) {
	out := apiv1.ShareFiles{Schema: apiv1.SchemaShareFiles, ShareID: shareID, Items: []apiv1.ShareFile{}}
	ms, reps, err := s.reportsOf(ctx, shareID)
	if err != nil {
		return out, err
	}
	byPath := map[string][]apiv1.NodeFileVersion{}
	for _, m := range ms {
		rep, ok := reps[m.NodeID]
		if !ok || len(rep.FileVersions) == 0 {
			out.Silent = append(out.Silent, m.NodeID)
			continue
		}
		out.Reporting++
		for _, fv := range rep.FileVersions {
			if path == "" || fv.Path == path {
				byPath[fv.Path] = append(byPath[fv.Path], apiv1.NodeFileVersion{NodeID: m.NodeID, FileVersion: fv})
			}
		}
	}
	for p, copies := range byPath {
		out.Items = append(out.Items, shareFile(p, copies, path != ""))
	}
	slices.SortFunc(out.Items, func(a, b apiv1.ShareFile) int {
		switch {
		case a.LatestModTime == nil && b.LatestModTime != nil:
			return 1
		case a.LatestModTime != nil && b.LatestModTime == nil:
			return -1
		case a.LatestModTime != nil && !a.LatestModTime.Equal(*b.LatestModTime):
			return b.LatestModTime.Compare(*a.LatestModTime)
		}
		return strings.Compare(a.Path, b.Path)
	})
	out.Total = len(out.Items)
	if len(out.Items) > apiv1.MaxListedShareFiles {
		out.Items = out.Items[:apiv1.MaxListedShareFiles]
	}
	return out, nil
}

// shareFile summarizes one path's reported copies.
func shareFile(p string, copies []apiv1.NodeFileVersion, withCopies bool) apiv1.ShareFile {
	state, latest := apiv1.RelateVersions(copies)
	f := apiv1.ShareFile{Path: p, State: state, Members: len(copies), Latest: latest, Deleted: true}
	distinct := map[string]bool{}
	for _, c := range copies {
		distinct[c.Version.String()+"|"+c.Hash+"|"+strconv.FormatBool(c.Deleted)] = true
		if c.Relation == apiv1.RelationAncestor {
			continue
		}
		if !c.Deleted {
			f.Deleted = false
		}
		if c.ModTime != nil && (f.LatestModTime == nil || c.ModTime.After(*f.LatestModTime)) {
			t := *c.ModTime
			f.LatestModTime = &t
		}
	}
	f.Versions = len(distinct)
	if withCopies {
		rank := map[apiv1.FileRelation]int{apiv1.RelationConcurrent: 0, apiv1.RelationLatest: 1, apiv1.RelationAncestor: 2}
		slices.SortStableFunc(copies, func(a, b apiv1.NodeFileVersion) int {
			if d := rank[a.Relation] - rank[b.Relation]; d != 0 {
				return d
			}
			return strings.Compare(a.NodeID, b.NodeID)
		})
		f.Copies = copies
	}
	return f
}

// conflictRoutes registers the card 24 endpoints (see Routes):
//
//	GET  /api/v1/shares/{id}/conflicts             eridian.share_conflicts/v1
//	GET  /api/v1/shares/{id}/versions              eridian.share_versions/v1 (node_id, path)
//	GET  /api/v1/shares/{id}/actions               eridian.share_action_list/v1
//	POST /api/v1/shares/{id}/actions               eridian.share_action_request/v1 -> 201 eridian.share_action/v1
//	GET  /api/v1/shares/{id}/actions/{action}      eridian.share_action/v1
//	GET  /api/v1/shares/{id}/files                 eridian.share_files/v1 (path; PG3)
func (s *Service) conflictRoutes(mux *http.ServeMux, a *auth.Service) {
	read := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterRead, handler(f))
	}
	edit := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterEdit, handler(f))
	}
	mux.Handle("GET /api/v1/shares/{id}/conflicts", read(func(w http.ResponseWriter, r *http.Request) error {
		out, err := s.Conflicts(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("GET /api/v1/shares/{id}/versions", read(func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		if p := q.Get("path"); p != "" {
			if err := apiv1.ValidatePath(p); err != nil {
				return err.(*apiv1.Error).WithField("path")
			}
		}
		out, err := s.Versions(r.Context(), r.PathValue("id"), q.Get("node_id"), q.Get("path"))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("GET /api/v1/shares/{id}/actions", read(func(w http.ResponseWriter, r *http.Request) error {
		out, err := s.ListActions(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("GET /api/v1/shares/{id}/files", read(func(w http.ResponseWriter, r *http.Request) error {
		p := r.URL.Query().Get("path")
		if p != "" {
			if err := apiv1.ValidatePath(p); err != nil {
				return err.(*apiv1.Error).WithField("path")
			}
		}
		out, err := s.Files(r.Context(), r.PathValue("id"), p)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("POST /api/v1/shares/{id}/actions", edit(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.ShareActionRequest
		if err := readJSON(w, r, maxBody, apiv1.SchemaShareActionRequest, &req); err != nil {
			return err
		}
		p, _ := auth.PrincipalFrom(r.Context())
		rec, err := s.CreateAction(r.Context(), p.Actor(), r.PathValue("id"), req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusCreated, rec.Revision, rec)
		return nil
	}))
	mux.Handle("GET /api/v1/shares/{id}/actions/{action}", read(func(w http.ResponseWriter, r *http.Request) error {
		rec, err := s.GetAction(r.Context(), r.PathValue("id"), r.PathValue("action"))
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, rec.Revision, rec)
		return nil
	}))
}

package publish

import (
	"context"
	"net/http"
	"slices"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

// Drift (card 28): per node, the service revision the controller wants
// against the one the node acknowledged.

// ServiceDrift reports every node that should have, or still has, service
// id; reconcile re-sends the snapshots of drifted and pending connected
// nodes (they re-apply and acknowledge a fresh revision).
func (s *Service) ServiceDrift(ctx context.Context, id string, reconcile bool) (apiv1.ServiceDrift, error) {
	sv, err := s.GetService(ctx, id)
	if err != nil {
		return apiv1.ServiceDrift{}, err
	}
	out := apiv1.ServiceDrift{Schema: apiv1.SchemaServiceDrift, ServiceID: id, Revision: sv.Revision, Nodes: []apiv1.NodeDrift{}}
	if s.opts.Acks == nil {
		return out, nil
	}
	_, acks := s.opts.Acks.ServiceAcks(id)
	now := s.now()
	var resend []string
	for nid, a := range acks {
		if a.Desired == 0 && (!a.AppliedKnown || a.Applied == 0) {
			continue
		}
		d := apiv1.NodeDrift{NodeID: nid, DesiredRevision: a.Desired, AppliedRevision: a.Applied, Connectivity: a.Conn,
			Error: a.ApplyError, Since: a.Since}
		switch {
		case a.AppliedKnown && a.Applied == a.Desired:
			d.State = apiv1.DriftInSync
			out.InSync++
		case a.Conn != apiv1.ConnOnline:
			d.State = apiv1.DriftDisconnected
		case a.ApplyError != "":
			d.State = apiv1.DriftFailed
		case now.Sub(a.Since) < s.opts.DriftGrace:
			d.State = apiv1.DriftPending
			resend = append(resend, nid)
		default:
			d.State = apiv1.DriftDrifted
			resend = append(resend, nid)
		}
		if d.State != apiv1.DriftInSync {
			out.Drifted++
		}
		out.Nodes = append(out.Nodes, d)
	}
	slices.SortFunc(out.Nodes, func(a, b apiv1.NodeDrift) int {
		switch {
		case a.NodeID < b.NodeID:
			return -1
		case a.NodeID > b.NodeID:
			return 1
		}
		return 0
	})
	if reconcile && len(resend) > 0 {
		slices.Sort(resend)
		if out.Redelivered, err = s.opts.Acks.Redeliver(ctx, resend); err != nil {
			return out, err
		}
		s.driftMu.Lock()
		for _, id := range out.Redelivered {
			s.redelivered[id] = now
		}
		s.driftMu.Unlock()
	}
	return out, nil
}

// RolloutRoutes registers drafts, rollouts and drift on the controller's
// /api/ mux (session + CSRF; service.read / service.edit; customer-scoped
// like services: out of scope = not_found).
//
//	GET    /api/v1/drafts                          Page[eridian.service_draft/v1] (after, limit, service_id)
//	POST   /api/v1/drafts                          eridian.service_draft_request/v1 -> 201 eridian.service_draft/v1
//	GET    /api/v1/drafts/{id}                     eridian.service_draft/v1 + ETag
//	PUT    /api/v1/drafts/{id}                     If-Match + eridian.service_draft_request/v1
//	DELETE /api/v1/drafts/{id}                     If-Match -> 204
//	GET    /api/v1/drafts/{id}/preview             eridian.service_preview/v1
//	POST   /api/v1/drafts/{id}/rollout             If-Match (draft) + eridian.rollout_request/v1 -> 201 eridian.service_rollout/v1
//	POST   /api/v1/drafts/{id}/rollout/preview     eridian.rollout_request/v1 -> eridian.rollout_plan/v1 (dry run, nothing stored)
//	GET    /api/v1/services/{id}/rollout           eridian.service_rollout/v1 + ETag
//	POST   /api/v1/services/{id}/rollout/{action}  If-Match; advance | pause | resume | rollback
//	GET    /api/v1/services/{id}/drift             eridian.service_drift/v1
//	POST   /api/v1/services/{id}/drift/reconcile   eridian.service_drift/v1 (redelivered set)
//
// Draft writes report unknown request fields like service writes. A rollout
// or rollback that removes protection needs ?allow_unprotect=1.
func (s *Service) RolloutRoutes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	// serviceScope checks the caller may act on service id's owner (a
	// missing service passes: the handler reports it).
	serviceScope := func(r *http.Request, perm auth.Permission, id string, kind apiv1.ResourceKind, rid string) error {
		if auth.ScopeFrom(r.Context()).All() {
			return nil
		}
		sv, err := s.GetService(r.Context(), id)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		return a.CheckCustomer(r, perm, sv.CustomerID, kind, rid)
	}
	draftScope := func(r *http.Request, perm auth.Permission, d apiv1.ServiceDraft) error {
		if auth.ScopeFrom(r.Context()).All() {
			return nil
		}
		if err := a.CheckCustomer(r, perm, d.Spec.CustomerID, apiv1.ResourceServiceDraft, d.ID); err != nil {
			return err
		}
		return serviceScope(r, perm, d.ServiceID, apiv1.ResourceServiceDraft, d.ID)
	}
	draft := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request, d apiv1.ServiceDraft) error) http.Handler {
		return a.Require(perm, handler(func(w http.ResponseWriter, r *http.Request) error {
			d, err := s.GetDraft(r.Context(), r.PathValue("id"))
			if err != nil {
				return err
			}
			if err := draftScope(r, perm, d); err != nil {
				return err
			}
			return f(w, r, d)
		}))
	}
	owned := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, handler(func(w http.ResponseWriter, r *http.Request) error {
			id := r.PathValue("id")
			if !auth.ScopeFrom(r.Context()).All() {
				sv, err := s.GetService(r.Context(), id)
				if err != nil {
					return err
				}
				if err := a.CheckCustomer(r, perm, sv.CustomerID, apiv1.ResourceService, id); err != nil {
					return err
				}
			}
			return f(w, r)
		}))
	}
	assignable := func(r *http.Request, spec *apiv1.ServiceRequest) error {
		if spec == nil || auth.ScopeFrom(r.Context()).Has(spec.CustomerID) {
			return nil
		}
		return apiv1.NewError(apiv1.CodePermissionDenied, "your access is limited to selected customers; set customer_id to one of them").
			WithField("spec.customer_id")
	}

	mux.Handle("GET /api/v1/drafts", a.Require(auth.PermServiceRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		q := r.URL.Query()
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
			}
			limit = n
		}
		svc := q.Get("service_id")
		sc := auth.ScopeFrom(r.Context())
		owners := map[string]string{}
		items, err := s.ListDrafts(r.Context(), q.Get("after"), limit, func(d apiv1.ServiceDraft) bool {
			if svc != "" && d.ServiceID != svc {
				return false
			}
			if sc.All() {
				return true
			}
			if !sc.Has(d.Spec.CustomerID) {
				return false
			}
			o, ok := owners[d.ServiceID]
			if !ok {
				if sv, err := s.GetService(r.Context(), d.ServiceID); err == nil {
					o = sv.CustomerID
				} else {
					o = d.Spec.CustomerID
				}
				owners[d.ServiceID] = o
			}
			return sc.Has(o)
		})
		if err != nil {
			return err
		}
		p := apiv1.Page[apiv1.ServiceDraft]{Items: items}
		if p.Items == nil {
			p.Items = []apiv1.ServiceDraft{}
		}
		if n := len(items); n > 0 && n == pageLimit(limit) {
			p.NextCursor = items[n-1].ID
		}
		httpapi.WriteJSON(w, http.StatusOK, p)
		return nil
	})))
	mux.Handle("POST /api/v1/drafts", a.Require(auth.PermServiceEdit, handler(func(w http.ResponseWriter, r *http.Request) error {
		var req apiv1.ServiceDraftRequest
		var err error
		if req.UnknownFields, err = readRequest(w, r, apiv1.SchemaServiceDraftRequest, "spec.", &req); err != nil {
			return err
		}
		if err := assignable(r, req.Spec); err != nil {
			return err
		}
		// A draft of an existing service needs edit scope over its owner;
		// its default spec keeps that owner.
		if req.ServiceID != "" {
			if err := serviceScope(r, auth.PermServiceEdit, req.ServiceID, apiv1.ResourceService, req.ServiceID); err != nil {
				return err
			}
		}
		if err := s.scopedCredentials(a, r, req.Spec, req.ServiceID, nil); err != nil {
			return err
		}
		d, err := s.CreateDraft(r.Context(), actor(r), req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusCreated, d.Revision, d)
		return nil
	})))
	mux.Handle("GET /api/v1/drafts/{id}", draft(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request, d apiv1.ServiceDraft) error {
		writeDoc(w, http.StatusOK, d.Revision, d)
		return nil
	}))
	mux.Handle("PUT /api/v1/drafts/{id}", draft(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request, cur apiv1.ServiceDraft) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.ServiceDraftRequest
		if req.UnknownFields, err = readRequest(w, r, apiv1.SchemaServiceDraftRequest, "spec.", &req); err != nil {
			return err
		}
		if err := assignable(r, req.Spec); err != nil {
			return err
		}
		if err := s.scopedCredentials(a, r, req.Spec, cur.ServiceID, &cur.Spec); err != nil {
			return err
		}
		d, err := s.UpdateDraft(r.Context(), actor(r), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, d.Revision, d)
		return nil
	}))
	mux.Handle("DELETE /api/v1/drafts/{id}", draft(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request, _ apiv1.ServiceDraft) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		if err := s.DeleteDraft(r.Context(), actor(r), r.PathValue("id"), rev); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("GET /api/v1/drafts/{id}/preview", draft(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request, d apiv1.ServiceDraft) error {
		pv, err := s.PreviewDraft(r.Context(), d.ID)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, pv)
		return nil
	}))
	mux.Handle("POST /api/v1/drafts/{id}/rollout/preview", draft(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request, d apiv1.ServiceDraft) error {
		var req apiv1.RolloutRequest
		if err := readJSON(w, r, apiv1.SchemaRolloutRequest, &req); err != nil {
			return err
		}
		plan, err := s.PreviewRollout(r.Context(), d.ID, req)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, plan)
		return nil
	}))
	mux.Handle("POST /api/v1/drafts/{id}/rollout", draft(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request, d apiv1.ServiceDraft) error {
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		var req apiv1.RolloutRequest
		if err := readJSON(w, r, apiv1.SchemaRolloutRequest, &req); err != nil {
			return err
		}
		ro, err := s.StartRollout(r.Context(), actor(r), d.ID, rev, req, writeOpts(r)...)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusCreated, ro.Revision, ro)
		return nil
	}))
	mux.Handle("GET /api/v1/services/{id}/rollout", owned(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request) error {
		ro, err := s.GetRollout(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		writeDoc(w, http.StatusOK, ro.Revision, ro)
		return nil
	}))
	mux.Handle("POST /api/v1/services/{id}/rollout/{action}", owned(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request) error {
		action := RolloutAction(r.PathValue("action"))
		switch action {
		case ActionAdvance, ActionPause, ActionResume, ActionRollback:
		default:
			return apiv1.Errorf(apiv1.CodeNotFound, "no rollout action %q", action)
		}
		rev, err := ifMatch(r)
		if err != nil {
			return err
		}
		ro, err := s.ActOnRollout(r.Context(), actor(r), r.PathValue("id"), rev, action, writeOpts(r)...)
		if err != nil {
			return err
		}
		writeDoc(w, http.StatusOK, ro.Revision, ro)
		return nil
	}))
	mux.Handle("GET /api/v1/services/{id}/drift", owned(auth.PermServiceRead, func(w http.ResponseWriter, r *http.Request) error {
		d, err := s.ServiceDrift(r.Context(), r.PathValue("id"), false)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, d)
		return nil
	}))
	mux.Handle("POST /api/v1/services/{id}/drift/reconcile", owned(auth.PermServiceEdit, func(w http.ResponseWriter, r *http.Request) error {
		d, err := s.ServiceDrift(r.Context(), r.PathValue("id"), true)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, d)
		return nil
	}))
}

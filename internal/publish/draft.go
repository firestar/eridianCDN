package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Drafts, validation and target previews (card 28). A draft is stored as
// typed; PreviewDraft runs every activation check and lists them all;
// StartRollout refuses a draft with any error problem.

// specOf is sv as a request (the draft spec of an unchanged service).
func specOf(sv apiv1.Service) apiv1.ServiceRequest {
	return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: sv.Name, Description: sv.Description,
		Domains: slices.Clone(sv.Domains), PathPrefix: sv.PathPrefix, Listeners: slices.Clone(sv.Listeners), Origin: sv.Origin,
		Targets: sv.Targets, IndexDocument: sv.IndexDocument, PolicyTTLSeconds: sv.PolicyTTLSeconds, CustomerID: sv.CustomerID,
		Cache: sv.Cache, TLS: sv.TLS, Delivery: sv.Delivery.Clone(), EdgeFeatures: sv.EdgeFeatures}
}

func decodeDraft(res store.Resource) (apiv1.ServiceDraft, error) {
	var d apiv1.ServiceDraft
	if err := json.Unmarshal(res.Data, &d); err != nil {
		return d, apiv1.Wrap(apiv1.CodeInternal, err, "decode service draft")
	}
	d.Revision = res.Revision
	return d, nil
}

func loadDraft(r *store.ReadTx, id string) (apiv1.ServiceDraft, error) {
	res, err := r.Get(apiv1.ResourceServiceDraft, id)
	if err != nil {
		return apiv1.ServiceDraft{}, err
	}
	return decodeDraft(res)
}

// loadServiceOpt returns service id, or nil when it does not exist.
func loadServiceOpt(r *store.ReadTx, id string) (*apiv1.Service, error) {
	sv, err := loadService(r, id)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sv, nil
}

func draftEvent(d apiv1.ServiceDraft) json.RawMessage {
	return mustJSON(map[string]any{"service_id": d.ServiceID, "base_revision": d.BaseRevision, "name": d.Spec.Name,
		"customer_id": d.Spec.CustomerID})
}

// CreateDraft stores a new draft: of service req.ServiceID (spec defaults
// to its current spec) or of a new service (spec required).
func (s *Service) CreateDraft(ctx context.Context, actor apiv1.Actor, req apiv1.ServiceDraftRequest) (apiv1.ServiceDraft, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.ServiceDraft{}, err
	}
	now := s.now()
	d := apiv1.ServiceDraft{Schema: apiv1.SchemaServiceDraft, ID: apiv1.NewID(apiv1.PrefixDraft), CreatedBy: actor,
		CreatedAt: now, UpdatedAt: now, Revision: 1}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if req.ServiceID != "" {
			cur, err := loadServiceOpt(&tx.ReadTx, req.ServiceID)
			if err != nil {
				return err
			}
			if cur == nil {
				return apiv1.Errorf(apiv1.CodeNotFound, "service %s not found", req.ServiceID).WithField("service_id")
			}
			d.ServiceID, d.BaseRevision, d.Spec = cur.ID, cur.Revision, specOf(*cur)
		} else {
			if req.Spec == nil {
				return apiv1.NewError(apiv1.CodeInvalidArgument, "spec is required for a new service").WithField("spec")
			}
			d.ServiceID = apiv1.NewID(apiv1.PrefixService)
		}
		if req.Spec != nil {
			d.Spec = *req.Spec
		}
		d.UnknownFields = req.UnknownFields
		if err := d.Validate(); err != nil {
			return err
		}
		_, err := tx.Create(apiv1.ResourceServiceDraft, d.ID, mustJSON(d), store.Change{Actor: actor, Summary: "service draft created",
			EventData: draftEvent(d)})
		return err
	})
	return d, err
}

// GetDraft returns draft id.
func (s *Service) GetDraft(ctx context.Context, id string) (d apiv1.ServiceDraft, err error) {
	if err := validID(id, apiv1.PrefixDraft, "id"); err != nil {
		return d, err
	}
	st, err := s.store()
	if err != nil {
		return d, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		d, err = loadDraft(r, id)
		return err
	})
	return d, err
}

// ListDrafts pages drafts by ID; keep (nil: all) filters them.
func (s *Service) ListDrafts(ctx context.Context, after string, limit int, keep func(apiv1.ServiceDraft) bool) ([]apiv1.ServiceDraft, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	limit = pageLimit(limit)
	var out []apiv1.ServiceDraft
	err = st.View(ctx, func(r *store.ReadTx) error {
		for {
			page, err := r.List(apiv1.ResourceServiceDraft, after, 1000)
			if err != nil {
				return err
			}
			for _, res := range page {
				d, err := decodeDraft(res)
				if err != nil {
					return err
				}
				if keep == nil || keep(d) {
					if out = append(out, d); len(out) == limit {
						return nil
					}
				}
			}
			if len(page) < 1000 {
				return nil
			}
			after = page[len(page)-1].ID
		}
	})
	return out, err
}

// UpdateDraft replaces draft id's spec (when given) at revision expected;
// base_revision > 0 rebases it onto the service's current revision.
func (s *Service) UpdateDraft(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.ServiceDraftRequest) (apiv1.ServiceDraft, error) {
	if err := validID(id, apiv1.PrefixDraft, "id"); err != nil {
		return apiv1.ServiceDraft{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ServiceDraft{}, err
	}
	var d apiv1.ServiceDraft
	err = st.Update(ctx, func(tx *store.Tx) error {
		if d, err = loadDraft(&tx.ReadTx, id); err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceServiceDraft, id, expected, d.Revision); err != nil {
			return err
		}
		if req.ServiceID != "" && req.ServiceID != d.ServiceID {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "a draft's service cannot change").WithField("service_id")
		}
		if req.Spec != nil {
			d.Spec, d.UnknownFields = *req.Spec, req.UnknownFields
		}
		if req.BaseRevision > 0 {
			cur, err := loadServiceOpt(&tx.ReadTx, d.ServiceID)
			if err != nil {
				return err
			}
			if cur == nil || cur.Revision != req.BaseRevision {
				return apiv1.NewError(apiv1.CodeFailedPrecondition, "base_revision must be the service's current revision").WithField("base_revision")
			}
			d.BaseRevision = req.BaseRevision
		}
		d.UpdatedAt = s.now()
		if err := d.Validate(); err != nil {
			return err
		}
		rev, err := tx.Update(apiv1.ResourceServiceDraft, id, d.Revision, mustJSON(d), store.Change{Actor: actor,
			Summary: "service draft updated", EventData: draftEvent(d)})
		d.Revision = rev.Number
		return err
	})
	return d, err
}

// DeleteDraft discards draft id.
func (s *Service) DeleteDraft(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	if err := validID(id, apiv1.PrefixDraft, "id"); err != nil {
		return err
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		d, err := loadDraft(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		_, err = tx.Delete(apiv1.ResourceServiceDraft, id, expected, store.Change{Actor: actor, Summary: "service draft discarded",
			EventData: draftEvent(d)})
		return err
	})
}

// problem converts a check failure; non-API errors are returned as is.
func problem(err error, sev apiv1.ProblemSeverity) (apiv1.ValidationProblem, error) {
	e, ok := err.(*apiv1.Error)
	if !ok || e.Code == apiv1.CodeInternal || e.Code == apiv1.CodeUnavailable {
		return apiv1.ValidationProblem{}, err
	}
	return apiv1.ValidationProblem{Severity: sev, Code: e.Code, Field: e.Field, Message: e.Message, Details: e.Details}, nil
}

// draftPlan is everything StartRollout needs from a preview.
type draftPlan struct {
	preview     apiv1.ServicePreview
	cur         *apiv1.Service
	next        apiv1.Service
	nodes       []apiv1.NodeIdentity
	prevMembers map[string]apiv1.ShareMember
	nextMembers map[string]apiv1.ShareMember
}

// plan validates d and previews its placement inside r.
func (s *Service) plan(ctx context.Context, r *store.ReadTx, d apiv1.ServiceDraft) (draftPlan, error) {
	var p draftPlan
	pv := apiv1.ServicePreview{Schema: apiv1.SchemaServicePreview, DraftID: d.ID, ServiceID: d.ServiceID,
		BaseRevision: d.BaseRevision, Problems: []apiv1.ValidationProblem{}, Changes: []string{}, Targets: []apiv1.PreviewTarget{}}
	add := func(err error, sev apiv1.ProblemSeverity) error {
		if err == nil {
			return nil
		}
		pr, err := problem(err, sev)
		if err != nil {
			return err
		}
		pv.Problems = append(pv.Problems, pr)
		return nil
	}
	cur, err := loadServiceOpt(r, d.ServiceID)
	if err != nil {
		return p, err
	}
	rev := uint64(1)
	if cur != nil {
		pv.CurrentRevision, rev = cur.Revision, cur.Revision+1
	}
	switch {
	case d.BaseRevision > 0 && cur == nil:
		add(apiv1.Errorf(apiv1.CodeNotFound, "service %s no longer exists", d.ServiceID).WithField("service_id"), apiv1.SeverityError)
	case cur != nil && cur.Revision != d.BaseRevision:
		pv.Stale = true
		add(apiv1.Errorf(apiv1.CodeRevisionMismatch, "the service changed since this draft (base revision %d, current %d); rebase the draft",
			d.BaseRevision, cur.Revision).WithField("base_revision"), apiv1.SeverityError)
	}
	next := d.Spec.Service(d.ServiceID, rev)
	if cur != nil {
		if err := add(checkNoActiveRollout(r, cur.ID), apiv1.SeverityError); err != nil {
			return p, err
		}
		a, b := *cur, next
		a.Revision, b.Revision = 0, 0
		if bytes.Equal(mustJSON(a), mustJSON(b)) {
			add(apiv1.NewError(apiv1.CodeFailedPrecondition, "the draft makes no change"), apiv1.SeverityError)
		}
	}
	nodes, err := readNodes(r)
	if err != nil {
		return p, err
	}
	structural := next.Validate()
	if err := add(structural, apiv1.SeverityError); err != nil {
		return p, err
	}
	if structural == nil {
		for _, check := range []func(*store.ReadTx, *apiv1.Service) error{checkRefs, checkConflicts(ctx), s.checkOwner(ctx)} {
			if err := add(check(r, &next), apiv1.SeverityError); err != nil {
				return p, err
			}
		}
	}
	var prevMembers, nextMembers map[string]apiv1.ShareMember
	if cur != nil {
		if prevMembers, err = selectedMembers(r, *cur, nodes); err != nil {
			return p, err
		}
	}
	before, svcs, err := s.edgePolicy(r, nil)
	if err != nil {
		return p, err
	}
	after := before
	if structural == nil {
		if nextMembers, err = selectedMembers(r, next, nodes); err != nil {
			return p, err
		}
		if after, _, err = s.edgePolicy(r, &next); err != nil {
			return p, err
		}
		// Edge features (contract v47): unsupported servers, paths of other
		// services, protection taken away.
		probs, err := s.edgeProblems(ctx, r, before, after, svcs, cur, &next, nodes, nextMembers)
		if err != nil {
			return p, err
		}
		pv.Problems = append(pv.Problems, probs...)
		for _, check := range saveChecks {
			if err := add(check(r, &next), apiv1.SeverityError); err != nil {
				return p, err
			}
		}
		pv.Protection = protectionChange(cur, &next)
		if probs, err = checkRoutes(r, cur, next, nodes, prevMembers, nextMembers, before, after); err != nil {
			return p, err
		}
		pv.Problems = append(pv.Problems, probs...)
		// Cache sync (v42): edges without a peer listener do not take part.
		pv.Problems = append(pv.Problems, CacheSyncWarnings(next, nodes)...)
		// Site mode (contract v51): shared domains and what the site's
		// managed DNS would change (sitedomains.go).
		siteProbs, err := s.siteProblems(r, cur, next, nodes, after)
		if err != nil {
			return p, err
		}
		pv.Problems = append(pv.Problems, siteProbs...)
		// Cache to share (v43): edges that cannot write or read the share.
		shareProbs, err := cacheShareWarnings(r, next, nodes)
		if err != nil {
			return p, err
		}
		pv.Problems = append(pv.Problems, shareProbs...)
	}
	for _, f := range d.UnknownFields {
		pv.Problems = append(pv.Problems, apiv1.ValidationProblem{Severity: apiv1.SeverityWarning, Code: apiv1.CodeInvalidArgument, Field: f,
			Message: fmt.Sprintf("this controller does not know the field %q and ignores it", f), Details: map[string]string{"reason": "unknown_field"}})
	}
	pv.Valid = !slices.ContainsFunc(pv.Problems, func(pr apiv1.ValidationProblem) bool { return pr.Severity == apiv1.SeverityError })
	pv.Changes = specChanges(cur, d.Spec)
	if structural == nil {
		pv.Targets, pv.Summary = previewTargets(cur, next, nodes, prevMembers, nextMembers, s.opts.Folder, before, after)
	}
	return draftPlan{preview: pv, cur: cur, next: next, nodes: nodes, prevMembers: prevMembers, nextMembers: nextMembers}, nil
}

// specChanges lists the top-level request fields that differ from cur
// (every field set, for a new service).
func specChanges(cur *apiv1.Service, spec apiv1.ServiceRequest) []string {
	fields := func(v any) map[string]json.RawMessage {
		m := map[string]json.RawMessage{}
		_ = json.Unmarshal(mustJSON(v), &m)
		delete(m, "schema")
		return m
	}
	// Compare normalized forms: the request as the service would store it.
	id := apiv1.NewID(apiv1.PrefixService)
	if cur != nil {
		id = cur.ID
	}
	b := fields(specOf(spec.Service(id, 1)))
	a := map[string]json.RawMessage{}
	if cur != nil {
		a = fields(specOf(*cur))
	}
	out := []string{}
	for k, v := range b {
		if !bytes.Equal(a[k], v) {
			out = append(out, k)
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// previewTargets compares cur's and next's placement node by node.
func previewTargets(cur *apiv1.Service, next apiv1.Service, nodes []apiv1.NodeIdentity, prevMembers, nextMembers map[string]apiv1.ShareMember,
	folder FolderState, polBefore, polAfter *EdgePolicy) ([]apiv1.PreviewTarget, apiv1.PreviewSummary) {
	nodes = Live(nodes) // retired servers are not targets of a new revision
	before := map[string]apiv1.ServiceTarget{}
	if cur != nil {
		for _, t := range polBefore.Resolve(*cur, nodes, prevMembers, folder).Targets {
			before[t.NodeID] = t
		}
	}
	after := map[string]apiv1.ServiceTarget{}
	for _, t := range polAfter.Resolve(next, nodes, nextMembers, folder).Targets {
		after[t.NodeID] = t
	}
	same := false
	if cur != nil {
		a, b := polBefore.deliver(*cur), polAfter.deliver(next)
		a.Revision, b.Revision = 0, 0
		same = bytes.Equal(mustJSON(a), mustJSON(b))
	}
	var sum apiv1.PreviewSummary
	out := []apiv1.PreviewTarget{}
	for _, n := range nodes {
		b, hadB := before[n.ID]
		a, hadA := after[n.ID]
		if !hadB && !hadA {
			continue
		}
		t := apiv1.PreviewTarget{NodeID: n.ID, Name: n.Name, SiteID: n.SiteID, Before: b.State, After: a.State}
		switch {
		case b.Delivered && a.Delivered && same:
			t.Change = apiv1.ChangeUnchanged
			sum.Unchanged++
		case b.Delivered && a.Delivered:
			t.Change = apiv1.ChangeUpdate
			sum.Update++
		case a.Delivered:
			t.Change = apiv1.ChangeAdd
			sum.Add++
		case b.Delivered:
			t.Change = apiv1.ChangeRemove
			sum.Remove++
		default:
			t.Change = apiv1.ChangeNone
		}
		if a.State == apiv1.TargetServing {
			sum.ServingAfter++
		}
		out = append(out, t)
	}
	slices.SortFunc(out, func(x, y apiv1.PreviewTarget) int {
		switch {
		case x.NodeID < y.NodeID:
			return -1
		case x.NodeID > y.NodeID:
			return 1
		}
		return 0
	})
	return out, sum
}

// checkRoutes rejects changes that would break the zone routes of the
// service (card 13) before they are activated: lookups route only to share
// replicas, a hostname routes each path prefix once, and a route must keep
// an edge in its site or fallback site.
// before and after are the edge policies without and with the change.
func checkRoutes(r *store.ReadTx, cur *apiv1.Service, next apiv1.Service, nodes []apiv1.NodeIdentity, prevMembers, nextMembers map[string]apiv1.ShareMember, before, after *EdgePolicy) ([]apiv1.ValidationProblem, error) {
	var mine, others []apiv1.ZoneRoute
	if err := listAll(r, apiv1.ResourceZone, func(res store.Resource) (bool, error) {
		var z apiv1.ZoneRoute
		if err := json.Unmarshal(res.Data, &z); err != nil {
			return false, apiv1.Wrap(apiv1.CodeInternal, err, "decode zone route")
		}
		if z.ServiceID == next.ID {
			mine = append(mine, z)
		} else {
			others = append(others, z)
		}
		return true, nil
	}); err != nil || len(mine) == 0 {
		return nil, err
	}
	var out []apiv1.ValidationProblem
	bad := func(sev apiv1.ProblemSeverity, code apiv1.Code, field, zone, format string, a ...any) {
		out = append(out, apiv1.ValidationProblem{Severity: sev, Code: code, Field: field, Message: fmt.Sprintf(format, a...),
			Details: map[string]string{"zone_id": zone}})
	}
	prefixes := map[string]string{}
	edges := func(sv apiv1.Service, members map[string]apiv1.ShareMember, z apiv1.ZoneRoute, pol *EdgePolicy) int {
		c := 0
		for _, n := range nodes {
			if !z.InZone(n.SiteID) { // own and fallback site, or a global zone's sites (v44)
				continue
			}
			if _, m := members[n.ID]; Delivers(sv, n, m) && pol.Supports(&sv, n.ID) {
				c++
			}
		}
		return c
	}
	for _, z := range mine {
		// Zones route proxy services too (card PG4): only switching a
		// routed share service to a proxy origin is refused.
		if next.Origin.IsProxy() && (cur == nil || !cur.Origin.IsProxy()) {
			bad(apiv1.SeverityError, apiv1.CodeFailedPrecondition, "origin.kind", z.ID,
				"zone route %s (%s) routes only share replicas; delete it before switching to a proxy origin", z.ID, z.Hostname)
			continue
		}
		for _, o := range others {
			if o.Hostname != z.Hostname {
				continue
			}
			p, ok := prefixes[o.ServiceID]
			if !ok {
				osv, err := loadServiceOpt(r, o.ServiceID)
				if err != nil {
					return nil, err
				}
				if osv != nil {
					p = osv.PathPrefix
				}
				prefixes[o.ServiceID] = p
			}
			if p != "" && p == next.PathPrefix {
				bad(apiv1.SeverityError, apiv1.CodeAlreadyExists, "path_prefix", z.ID,
					"%s%s is already routed by zone route %s", z.Hostname, next.PathPrefix, o.ID)
			}
		}
		if edges(next, nextMembers, z, after) == 0 {
			sev := apiv1.SeverityWarning
			if cur != nil && !cur.Origin.IsProxy() && edges(*cur, prevMembers, z, before) > 0 {
				sev = apiv1.SeverityError
			}
			bad(sev, apiv1.CodeFailedPrecondition, "targets", z.ID,
				"zone route %s (%s) would have no edge in its site or fallback site", z.ID, z.Hostname)
		}
	}
	return out, nil
}

// PreviewDraft validates draft id and previews its placement.
func (s *Service) PreviewDraft(ctx context.Context, id string) (apiv1.ServicePreview, error) {
	if err := validID(id, apiv1.PrefixDraft, "id"); err != nil {
		return apiv1.ServicePreview{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ServicePreview{}, err
	}
	var pv apiv1.ServicePreview
	err = st.View(ctx, func(r *store.ReadTx) error {
		d, err := loadDraft(r, id)
		if err != nil {
			return err
		}
		p, err := s.plan(ctx, r, d)
		pv = p.preview
		return err
	})
	return pv, err
}

// rolloutNodes is the frozen node plan a rollout of p gets under the
// normalized strategy strat; StartRollout and PreviewRollout share it so
// the dry run is the plan.
func rolloutNodes(p draftPlan, strat apiv1.RolloutStrategy) ([]apiv1.RolloutNode, error) {
	nodes := planNodes(p.nodes, p.prevMembers, p.nextMembers, p.cur, p.next, strat)
	if len(nodes) > apiv1.MaxRolloutNodes {
		return nodes, apiv1.Errorf(apiv1.CodeFailedPrecondition, "a rollout covers at most %d nodes", apiv1.MaxRolloutNodes)
	}
	return nodes, nil
}

// PreviewRollout is a dry run of StartRollout for draft id with strategy
// req (card PG5): the stages each node would land in, computed by the same
// planner from the same snapshot. Nothing is written. An invalid strategy
// is an error; a draft StartRollout would refuse yields Valid false and
// the reason in Blocked, with the plan still filled.
func (s *Service) PreviewRollout(ctx context.Context, id string, req apiv1.RolloutRequest) (apiv1.RolloutPlan, error) {
	if err := validID(id, apiv1.PrefixDraft, "id"); err != nil {
		return apiv1.RolloutPlan{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.RolloutPlan{}, err
	}
	strat := req.Strategy
	strat.Normalize()
	if err := strat.Validate(); err != nil {
		return apiv1.RolloutPlan{}, err
	}
	var out apiv1.RolloutPlan
	err = st.View(ctx, func(r *store.ReadTx) error {
		d, err := loadDraft(r, id)
		if err != nil {
			return err
		}
		p, err := s.plan(ctx, r, d)
		if err != nil {
			return err
		}
		out = apiv1.RolloutPlan{Schema: apiv1.SchemaRolloutPlan, DraftID: d.ID, DraftRevision: d.Revision, ServiceID: d.ServiceID,
			ToRevision: p.next.Revision, Strategy: strat, Stages: make([]apiv1.RolloutPlanStage, len(strat.Stages)), Nodes: []apiv1.RolloutPlanNode{}}
		if p.cur != nil {
			out.FromRevision = p.cur.Revision
		}
		for _, pr := range p.preview.Problems {
			if pr.Severity == apiv1.SeverityError {
				out.Blocked = "draft is not valid: " + pr.Message
				break
			}
		}
		if c := p.preview.Protection; c != nil && len(c.Added) > 0 && len(strat.Stages) > 1 {
			out.Warnings = append(out.Warnings, "servers of later stages keep serving without the new protection until their stage is released; "+
				"the protection is complete only when the rollout is; release all servers at once to avoid that")
		}
		nodes, perr := rolloutNodes(p, strat)
		if perr != nil && out.Blocked == "" {
			out.Blocked = perr.Error()
		}
		out.Valid = out.Blocked == ""
		named := map[string]bool{}
		for _, stg := range strat.Stages {
			for _, nid := range stg.NodeIDs {
				named[nid] = true
			}
		}
		idx := nodeMap(p.nodes)
		for _, rn := range nodes {
			n := idx[rn.NodeID]
			out.Nodes = append(out.Nodes, apiv1.RolloutPlanNode{NodeID: rn.NodeID, Name: n.Name, SiteID: n.SiteID, Stage: rn.Stage, Named: named[rn.NodeID]})
			out.Stages[rn.Stage].Nodes++
		}
		cum := 0
		for i := range out.Stages {
			cum += out.Stages[i].Nodes
			out.Stages[i].Percent, out.Stages[i].Cumulative = strat.Stages[i].Percent, cum
		}
		return nil
	})
	return out, err
}

// StartRollout activates draft id (at revision expected) with strategy
// req: the service takes the draft's spec as a new revision and stage 1
// is released; nodes of later stages keep the previous spec. A draft with
// any error problem is refused with the first one; the draft is consumed.
// Without AllowUnprotect a draft that removes protection is refused.
func (s *Service) StartRollout(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.RolloutRequest, opts ...WriteOption) (apiv1.ServiceRollout, error) {
	if err := validID(id, apiv1.PrefixDraft, "id"); err != nil {
		return apiv1.ServiceRollout{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ServiceRollout{}, err
	}
	strat := req.Strategy
	strat.Normalize()
	if err := strat.Validate(); err != nil {
		return apiv1.ServiceRollout{}, err
	}
	var ro apiv1.ServiceRollout
	err = st.Update(ctx, func(tx *store.Tx) error {
		d, err := loadDraft(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceServiceDraft, id, expected, d.Revision); err != nil {
			return err
		}
		p, err := s.plan(ctx, &tx.ReadTx, d)
		if err != nil {
			return err
		}
		for _, pr := range p.preview.Problems {
			if pr.Severity == apiv1.SeverityError {
				code := pr.Code
				if code != apiv1.CodeAlreadyExists && code != apiv1.CodeInvalidArgument && code != apiv1.CodeRevisionMismatch {
					code = apiv1.CodeFailedPrecondition
				}
				e := apiv1.Errorf(code, "draft is not valid: %s", pr.Message).WithField(pr.Field)
				for k, v := range pr.Details {
					e = e.WithDetail(k, v)
				}
				return e.WithDetail("problems", fmt.Sprint(len(p.preview.Problems)))
			}
		}
		removed, err := s.checkUnprotect(ctx, &tx.ReadTx, p.cur, &p.next, opts)
		if err != nil {
			return err
		}
		if err := appendUnprotected(tx, actor, &p.next, removed, "rollout"); err != nil {
			return err
		}
		nodes, err := rolloutNodes(p, strat)
		if err != nil {
			return err
		}
		now := tx.Now()
		ro = apiv1.ServiceRollout{Schema: apiv1.SchemaServiceRollout, ID: apiv1.NewID(apiv1.PrefixRollout), ServiceID: d.ServiceID,
			DraftID: d.ID, ToRevision: p.next.Revision, Strategy: strat, State: apiv1.RolloutRunning, Nodes: nodes,
			CreatedBy: actor, CreatedAt: now, StageStartedAt: now}
		ch := store.Change{Actor: actor, Summary: fmt.Sprintf("service rollout %s started", ro.ID), EventData: changeEvent(p.cur, p.next)}
		if p.cur == nil {
			if _, err := tx.Create(apiv1.ResourceService, p.next.ID, mustJSON(p.next), ch); err != nil {
				return err
			}
		} else {
			prev := *p.cur
			ro.FromRevision, ro.Previous = prev.Revision, &prev
			if _, err := tx.Update(apiv1.ResourceService, prev.ID, prev.Revision, mustJSON(p.next), ch); err != nil {
				return err
			}
		}
		if err := ro.Validate(); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "build rollout")
		}
		rch := store.Change{Actor: actor, Summary: "rollout started", EventData: rolloutEvent(ro, map[string]any{"nodes": len(nodes)})}
		old, ok, err := loadRollout(&tx.ReadTx, d.ServiceID)
		if err != nil {
			return err
		}
		var rev apiv1.Revision
		if ok {
			rev, err = tx.Update(apiv1.ResourceServiceRollout, d.ServiceID, old.Revision, stored(ro), rch)
		} else {
			rev, err = tx.Create(apiv1.ResourceServiceRollout, d.ServiceID, stored(ro), rch)
		}
		if err != nil {
			return err
		}
		ro.Revision = rev.Number
		_, err = tx.Delete(apiv1.ResourceServiceDraft, d.ID, d.Revision, store.Change{Actor: actor, Summary: "service draft rolled out",
			EventData: draftEvent(d)})
		return err
	})
	if err != nil {
		return apiv1.ServiceRollout{}, err
	}
	s.changed()
	if out, err := s.GetRollout(ctx, ro.ServiceID); err == nil {
		return out, nil
	}
	return ro, nil
}

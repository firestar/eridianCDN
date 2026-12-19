package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

func decodeRule(res store.Resource) (apiv1.AutomationRule, error) {
	var r apiv1.AutomationRule
	if err := json.Unmarshal(res.Data, &r); err != nil {
		return r, apiv1.Wrap(apiv1.CodeInternal, err, "decode automation rule")
	}
	r.Schema, r.ID, r.Revision = apiv1.SchemaAutomationRule, res.ID, res.Revision
	return r, nil
}

// loadRules lists every rule, by ID. Unreadable rules are skipped (one bad
// record must not stop the evaluator).
func loadRules(r *store.ReadTx) ([]apiv1.AutomationRule, error) {
	var out []apiv1.AutomationRule
	err := listAll(r, apiv1.ResourceAutomationRule, func(res store.Resource) error {
		if rule, err := decodeRule(res); err == nil {
			out = append(out, rule)
		}
		return nil
	})
	return out, err
}

// Rules lists rules by ID.
func (s *Service) Rules(ctx context.Context) ([]apiv1.AutomationRule, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.AutomationRule
	err = st.View(ctx, func(r *store.ReadTx) error {
		out, err = loadRules(r)
		return err
	})
	if out == nil {
		out = []apiv1.AutomationRule{}
	}
	return out, err
}

// Rule returns one rule.
func (s *Service) Rule(ctx context.Context, id string) (apiv1.AutomationRule, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixAutomationRule); err != nil {
		return apiv1.AutomationRule{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.AutomationRule{}, err
	}
	var out apiv1.AutomationRule
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceAutomationRule, id)
		if err != nil {
			return err
		}
		out, err = decodeRule(res)
		return err
	})
	return out, err
}

// checkRefs refuses scopes naming sites, groups or nodes that do not
// exist, and names used by another rule.
func checkRefs(r *store.ReadTx, selfID string, spec apiv1.AutomationRuleSpec) error {
	for _, ref := range []struct {
		kind  apiv1.ResourceKind
		field string
		ids   []string
	}{{apiv1.ResourceSite, "scope.site_ids", spec.Scope.SiteIDs}, {apiv1.ResourceGroup, "scope.group_ids", spec.Scope.GroupIDs},
		{apiv1.ResourceNode, "scope.node_ids", spec.Scope.NodeIDs}} {
		for i, id := range ref.ids {
			if _, err := r.Get(ref.kind, id); err != nil {
				return apiv1.Wrap(apiv1.CodeFailedPrecondition, err, fmt.Sprintf("%s %s does not exist", ref.kind, id)).
					WithField(fmt.Sprintf("%s[%d]", ref.field, i))
			}
		}
	}
	rules, err := loadRules(r)
	if err != nil {
		return err
	}
	if selfID == "" && len(rules) >= maxRules {
		return apiv1.Errorf(apiv1.CodeResourceExhausted, "at most %d automation rules", maxRules)
	}
	for _, o := range rules {
		if o.ID != selfID && strings.EqualFold(o.Name, spec.Name) {
			return apiv1.Errorf(apiv1.CodeAlreadyExists, "a rule named %q exists", o.Name).WithField("name").WithDetail("rule_id", o.ID)
		}
	}
	return nil
}

func ruleSummary(spec apiv1.AutomationRuleSpec) string {
	return clip(fmt.Sprintf("%s: %s -> %s (%s)", spec.Name, spec.Condition, spec.Action, spec.Mode), 200)
}

// CreateRule stores a new rule.
func (s *Service) CreateRule(ctx context.Context, actor apiv1.Actor, req apiv1.AutomationRuleRequest) (apiv1.AutomationRule, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return apiv1.AutomationRule{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.AutomationRule{}, err
	}
	id := apiv1.NewID(apiv1.PrefixAutomationRule)
	err = st.Update(ctx, func(tx *store.Tx) error {
		if err := checkRefs(&tx.ReadTx, "", req.AutomationRuleSpec); err != nil {
			return err
		}
		now := tx.Now().UTC().Truncate(time.Second)
		rule := apiv1.AutomationRule{Schema: apiv1.SchemaAutomationRule, ID: id, Revision: 1, AutomationRuleSpec: req.AutomationRuleSpec,
			CreatedAt: now, UpdatedAt: now, UpdatedBy: actor.ID}
		_, err := tx.Create(apiv1.ResourceAutomationRule, id, mustJSON(rule), store.Change{Actor: actor, Summary: ruleSummary(rule.AutomationRuleSpec)})
		return err
	})
	if err != nil {
		return apiv1.AutomationRule{}, err
	}
	return s.Rule(ctx, id)
}

// UpdateRule replaces rule id at revision expected. A changed condition,
// scope or threshold restarts the rule's evaluation (open alerts resolve
// at the next sample once they no longer match).
func (s *Service) UpdateRule(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.AutomationRuleRequest) (apiv1.AutomationRule, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixAutomationRule); err != nil {
		return apiv1.AutomationRule{}, err.(*apiv1.Error).WithField("id")
	}
	req.Normalize()
	if err := req.Validate(); err != nil {
		return apiv1.AutomationRule{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.AutomationRule{}, err
	}
	var changedWatch bool
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceAutomationRule, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceAutomationRule, id, expected, res.Revision); err != nil {
			return err
		}
		cur, err := decodeRule(res)
		if err != nil {
			return err
		}
		if err := checkRefs(&tx.ReadTx, id, req.AutomationRuleSpec); err != nil {
			return err
		}
		changedWatch = watchChanged(cur.AutomationRuleSpec, req.AutomationRuleSpec)
		cur.AutomationRuleSpec = req.AutomationRuleSpec
		cur.UpdatedAt, cur.UpdatedBy, cur.Revision = tx.Now().UTC().Truncate(time.Second), actor.ID, res.Revision+1
		_, err = tx.Update(apiv1.ResourceAutomationRule, id, res.Revision, mustJSON(cur), store.Change{Actor: actor, Summary: ruleSummary(cur.AutomationRuleSpec)})
		return err
	})
	if err != nil {
		return apiv1.AutomationRule{}, err
	}
	if changedWatch {
		s.evalMu.Lock()
		s.mu.Lock()
		for _, t := range s.tracks[id] {
			t.n = 0
		}
		s.mu.Unlock()
		s.evalMu.Unlock()
	}
	return s.Rule(ctx, id)
}

func watchChanged(a, b apiv1.AutomationRuleSpec) bool {
	return a.Condition != b.Condition || a.ThresholdMs != b.ThresholdMs || a.ThresholdSeconds != b.ThresholdSeconds ||
		!slices.Equal(a.Scope.SiteIDs, b.Scope.SiteIDs) || !slices.Equal(a.Scope.GroupIDs, b.Scope.GroupIDs) ||
		!slices.Equal(a.Scope.NodeIDs, b.Scope.NodeIDs) || !slices.Equal(a.Scope.Links, b.Scope.Links)
}

// DeleteRule deletes rule id at revision expected and resolves its open
// alerts and pending approvals in the same transaction.
func (s *Service) DeleteRule(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	if err := apiv1.ValidateID(id, apiv1.PrefixAutomationRule); err != nil {
		return err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	err = st.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.Delete(apiv1.ResourceAutomationRule, id, expected, store.Change{Actor: actor, Summary: "automation rule deleted"}); err != nil {
			return err
		}
		if err := resolveRuleAlerts(tx, id, tx.Now(), "rule deleted"); err != nil {
			return err
		}
		return closeRuleApprovals(tx, id, tx.Now(), actor)
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.tracks, id)
	delete(s.ruleActs, id)
	s.mu.Unlock()
	return nil
}

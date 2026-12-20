package v1

import (
	"testing"
	"time"
)

func sampleRollout() *ServiceRollout {
	prev := sampleProxyService()
	prev.Revision = 2
	done := t0.Add(90 * time.Second)
	return &ServiceRollout{Schema: SchemaServiceRollout, ID: fixedID(PrefixRollout, 9), ServiceID: prev.ID,
		DraftID: fixedID(PrefixDraft, 7), FromRevision: 2, ToRevision: 3, Previous: prev,
		Strategy: RolloutStrategy{Stages: []RolloutStage{{Percent: 0, NodeIDs: []string{fixedID(PrefixNode, 1)}}, {Percent: 50}, {Percent: 100}},
			BakeSeconds: 60, StageTimeoutSeconds: 600, MaxFailedNodes: 1, Disconnected: DisconnectedSkip},
		State: RolloutRunning, Stage: 1, Message: "stage 2 of 3 released",
		Nodes: []RolloutNode{
			{NodeID: fixedID(PrefixNode, 1), Stage: 0, Status: NodeApplied, ExpectedRevision: 3, AppliedRevision: 3},
			{NodeID: fixedID(PrefixNode, 2), Stage: 1, Status: NodeDisconnected, ExpectedRevision: 3, AppliedRevision: 2},
			{NodeID: fixedID(PrefixNode, 3), Stage: 2, Status: NodePending, ExpectedRevision: 2, AppliedRevision: 2},
		},
		Progress:  RolloutProgress{Pending: 1, Applied: 1, Disconnected: 1},
		CreatedBy: Actor{Kind: ActorUser, ID: fixedID(PrefixUser, 1)}, CreatedAt: t0, StageStartedAt: t0.Add(time.Minute),
		StageCompleteAt: &done, Revision: 4}
}

func TestRolloutGolden(t *testing.T) {
	spec := ServiceRequest{Schema: SchemaServiceRequest, Name: "media", Domains: []string{"media.example.com"},
		Listeners: []ListenerKind{ListenerHTTP}, Origin: ServiceOrigin{ShareID: fixedID(PrefixShare, 4)},
		Targets: ServiceTargets{SiteIDs: []string{fixedID(PrefixSite, 2)}}}
	for _, c := range []struct {
		file, schema string
		doc          any
		fresh        func() any
	}{
		{"service_draft.json", SchemaServiceDraft, &ServiceDraft{Schema: SchemaServiceDraft, ID: fixedID(PrefixDraft, 7),
			ServiceID: fixedID(PrefixService, 8), BaseRevision: 2, Spec: spec, CreatedBy: Actor{Kind: ActorUser, ID: fixedID(PrefixUser, 1)},
			CreatedAt: t0, UpdatedAt: t0, Revision: 1}, func() any { return &ServiceDraft{} }},
		{"service_draft_request.json", SchemaServiceDraftRequest, &ServiceDraftRequest{Schema: SchemaServiceDraftRequest,
			ServiceID: fixedID(PrefixService, 8), Spec: &spec}, func() any { return &ServiceDraftRequest{} }},
		{"rollout_request.json", SchemaRolloutRequest, &RolloutRequest{Schema: SchemaRolloutRequest, Strategy: RolloutStrategy{
			Stages: []RolloutStage{{Percent: 10}, {Percent: 100}}, Manual: true, Disconnected: DisconnectedWait}},
			func() any { return &RolloutRequest{} }},
		{"service_rollout.json", SchemaServiceRollout, sampleRollout(), func() any { return &ServiceRollout{} }},
		{"service_preview.json", SchemaServicePreview, &ServicePreview{Schema: SchemaServicePreview, DraftID: fixedID(PrefixDraft, 7),
			ServiceID: fixedID(PrefixService, 8), BaseRevision: 2, CurrentRevision: 2,
			Problems: []ValidationProblem{{Severity: SeverityError, Code: CodeAlreadyExists, Field: "domains[0]",
				Message: "http://media.example.com/ is already bound by service svc_x", Details: map[string]string{"service_id": "svc_x"}}},
			Changes: []string{"domains"},
			Targets: []PreviewTarget{{NodeID: fixedID(PrefixNode, 1), Name: "sfo-edge-01", SiteID: fixedID(PrefixSite, 2),
				Before: TargetServing, After: TargetServing, Change: ChangeUpdate}},
			Summary: PreviewSummary{Update: 1, ServingAfter: 1}}, func() any { return &ServicePreview{} }},
		{"service_drift.json", SchemaServiceDrift, &ServiceDrift{Schema: SchemaServiceDrift, ServiceID: fixedID(PrefixService, 8), Revision: 3,
			Nodes: []NodeDrift{{NodeID: fixedID(PrefixNode, 1), State: DriftDrifted, DesiredRevision: 3, AppliedRevision: 2,
				Connectivity: ConnOnline, Since: t0}}, Drifted: 1, Redelivered: []string{fixedID(PrefixNode, 1)}},
			func() any { return &ServiceDrift{} }},
		{"rollout_plan.json", SchemaRolloutPlan, &RolloutPlan{Schema: SchemaRolloutPlan, DraftID: fixedID(PrefixDraft, 7), DraftRevision: 2,
			ServiceID: fixedID(PrefixService, 8), FromRevision: 2, ToRevision: 3,
			Strategy: RolloutStrategy{Stages: []RolloutStage{{Percent: 10, NodeIDs: []string{fixedID(PrefixNode, 2)}}, {Percent: 100}},
				BakeSeconds: 60, StageTimeoutSeconds: 900, MaxFailedNodes: 1, Disconnected: DisconnectedSkip},
			Valid:  true,
			Stages: []RolloutPlanStage{{Percent: 10, Nodes: 1, Cumulative: 1}, {Percent: 100, Nodes: 1, Cumulative: 2}},
			Nodes: []RolloutPlanNode{{NodeID: fixedID(PrefixNode, 2), Name: "lon-edge-01", SiteID: fixedID(PrefixSite, 3), Stage: 0, Named: true},
				{NodeID: fixedID(PrefixNode, 1), Name: "sfo-edge-01", SiteID: fixedID(PrefixSite, 2), Stage: 1}}},
			func() any { return &RolloutPlan{} }},
	} {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

func TestRolloutStrategyValidation(t *testing.T) {
	ok := []RolloutStrategy{
		{},
		{Stages: []RolloutStage{{Percent: 10}, {Percent: 100}}},
		{Stages: []RolloutStage{{NodeIDs: []string{fixedID(PrefixNode, 1)}}, {Percent: 100}}},
	}
	for i, s := range ok {
		s.Normalize()
		if err := s.Validate(); err != nil {
			t.Errorf("ok %d: %v", i, err)
		}
	}
	bad := map[string]struct {
		s     RolloutStrategy
		field string
	}{
		"not 100":        {RolloutStrategy{Stages: []RolloutStage{{Percent: 50}}}, "strategy.stages[0].percent"},
		"decreasing":     {RolloutStrategy{Stages: []RolloutStage{{Percent: 50}, {Percent: 20}, {Percent: 100}}}, "strategy.stages[1].percent"},
		"empty stage":    {RolloutStrategy{Stages: []RolloutStage{{}, {Percent: 100}}}, "strategy.stages[0]"},
		"dup node":       {RolloutStrategy{Stages: []RolloutStage{{NodeIDs: []string{fixedID(PrefixNode, 1)}}, {Percent: 100, NodeIDs: []string{fixedID(PrefixNode, 1)}}}}, "strategy.stages[1].node_ids"},
		"bad node":       {RolloutStrategy{Stages: []RolloutStage{{Percent: 100, NodeIDs: []string{"x"}}}}, "strategy.stages[0].node_ids[0]"},
		"timeout":        {RolloutStrategy{StageTimeoutSeconds: 5}, "strategy.stage_timeout_seconds"},
		"bake":           {RolloutStrategy{BakeSeconds: -1}, "strategy.bake_seconds"},
		"disconnected":   {RolloutStrategy{Disconnected: "ignore"}, "strategy.disconnected"},
		"too many stage": {RolloutStrategy{Stages: make([]RolloutStage, 11)}, "strategy.stages"},
	}
	for name, c := range bad {
		s := c.s
		s.Normalize()
		err := s.Validate()
		if e, ok := err.(*Error); !ok || e.Field != c.field {
			t.Errorf("%s: %v, want field %s", name, err, c.field)
		}
	}
	r := sampleRollout()
	r.Previous = nil
	if err := r.Validate(); err == nil {
		t.Error("from_revision without previous accepted")
	}
	r = sampleRollout()
	r.Stage = 3
	if err := r.Validate(); err == nil {
		t.Error("stage out of range accepted")
	}
	r = sampleRollout()
	if !r.Released(1) || r.Released(2) || r.Target() != 3 {
		t.Errorf("released/target: %v %v %d", r.Released(1), r.Released(2), r.Target())
	}
	r.State, r.RollbackRevision = RolloutRolledBack, 5
	if !r.Released(2) || r.Target() != 5 {
		t.Error("rolled back rollout must release every node to the rollback revision")
	}
}

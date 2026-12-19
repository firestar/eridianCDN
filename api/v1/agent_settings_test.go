package v1

import (
	"testing"
	"time"
)

func ip(v int) *int { return &v }

func sampleAgentSettings() *AgentSettings {
	at := t0.Add(time.Hour)
	return &AgentSettings{Schema: SchemaAgentSettings, Revision: 2, TransferCapMiB: ip(40), ScanIntervalMinutes: ip(30),
		DefaultsGroupID: fixedID(PrefixGroup, 1), UpdatedAt: &at, UpdatedBy: fixedID(PrefixUser, 1)}
}

func TestAgentSettingsGolden(t *testing.T) {
	checkGolden(t, "agent_settings.json", SchemaAgentSettings, sampleAgentSettings(), func() any { return &AgentSettings{} })
	grp := AgentSettings{Schema: SchemaAgentSettings, Revision: 1, TransferCapMiB: ip(100), ReportIntervalSeconds: ip(10), ScanIntervalMinutes: ip(60)}
	node := &NodeAgentSettings{Schema: SchemaNodeAgentSettings, NodeID: fixedID(PrefixNode, 1), Override: *sampleAgentSettings(),
		Groups:        []AgentGroupRef{{GroupID: fixedID(PrefixGroup, 1), Name: "core", Settings: &grp}, {GroupID: fixedID(PrefixGroup, 2), Name: "edge"}},
		DefaultsGroup: fixedID(PrefixGroup, 1), Effective: AgentEffective{TransferCapMiB: 40, ReportIntervalSeconds: 10, ScanIntervalMinutes: 30},
		Sources: AgentSources{AgentSourceNode, AgentSourceGroup, AgentSourceNode}, State: AgentApplied, HeartbeatLimit: 25}
	checkGolden(t, "node_agent_settings.json", SchemaNodeAgentSettings, node, func() any { return &NodeAgentSettings{} })
	g := &GroupAgentSettings{Schema: SchemaGroupAgentSettings, GroupID: fixedID(PrefixGroup, 1), Name: "core", Settings: grp,
		Members: 12, Inheriting: 10, Overrides: 1, HeartbeatLimit: 25}
	checkGolden(t, "group_agent_settings.json", SchemaGroupAgentSettings, g, func() any { return &GroupAgentSettings{} })
	l := &AgentSettingsList{Schema: SchemaAgentSettingsList, Groups: []AgentSettingsRecord{{ID: fixedID(PrefixGroup, 1), Settings: grp}},
		Nodes: []AgentSettingsRecord{{ID: fixedID(PrefixNode, 1), Settings: *sampleAgentSettings()}}, HeartbeatLimit: 25}
	checkGolden(t, "agent_settings_list.json", SchemaAgentSettingsList, l, func() any { return &AgentSettingsList{} })
	v := &AgentSettingsValidation{Schema: SchemaAgentSettingsValidation, Valid: true, Errors: []TransportProblem{},
		Warnings: []TransportProblem{{Field: "report_interval_seconds", Message: "above the controller heartbeat (25 s)"}},
		Changes:  []AgentChange{{Field: AgentFieldTransferCap, From: "100", To: "40"}}, BaseRevision: 1, Affected: 9}
	checkGolden(t, "agent_settings_validation.json", SchemaAgentSettingsValidation, v, func() any { return &AgentSettingsValidation{} })

	snap := sampleSnapshot()
	snap.Agent = &AgentEffective{TransferCapMiB: 40, ReportIntervalSeconds: 10}
	if err := snap.Validate(); err != nil {
		t.Fatal(err)
	}
	snap.Agent.ScanIntervalMinutes = 5000
	if err := snap.Validate(); CodeOf(err) != CodeInvalidArgument || err.(*Error).Field != "agent.scan_interval_minutes" {
		t.Fatalf("bad snapshot agent: %v", err)
	}
}

func TestAgentSettingsValidate(t *testing.T) {
	ok := sampleAgentSettings()
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*AgentSettings){
		"cap low":     func(s *AgentSettings) { s.TransferCapMiB = ip(0) },
		"cap high":    func(s *AgentSettings) { s.TransferCapMiB = ip(10001) },
		"report low":  func(s *AgentSettings) { s.ReportIntervalSeconds = ip(1) },
		"report high": func(s *AgentSettings) { s.ReportIntervalSeconds = ip(MaxControlWait + 1) },
		"scan":        func(s *AgentSettings) { s.ScanIntervalMinutes = ip(1441) },
		"group":       func(s *AgentSettings) { s.DefaultsGroupID = "site_x" },
		"schema":      func(s *AgentSettings) { s.Schema = "meridian.other/v1" },
	} {
		s := *sampleAgentSettings()
		mut(&s)
		if s.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if !(&AgentSettings{Schema: SchemaAgentSettings}).Empty() || ok.Empty() {
		t.Fatal("Empty")
	}
}

func TestResolveAgent(t *testing.T) {
	grp := &AgentSettings{TransferCapMiB: ip(100), ReportIntervalSeconds: ip(10)}
	node := &AgentSettings{TransferCapMiB: ip(40)}
	eff, src := ResolveAgent(node, grp)
	if eff != (AgentEffective{TransferCapMiB: 40, ReportIntervalSeconds: 10}) {
		t.Fatalf("eff = %+v", eff)
	}
	if src != (AgentSources{AgentSourceNode, AgentSourceGroup, AgentSourceDefault}) {
		t.Fatalf("src = %+v", src)
	}
	if eff, _ := ResolveAgent(nil, nil); !eff.IsZero() {
		t.Fatal("nothing set must resolve to zero")
	}
	if eff.TransferCapBytes() != 40<<20 {
		t.Fatal("bytes")
	}
	// Out-of-range stored values are skipped, not delivered.
	if eff, _ := ResolveAgent(&AgentSettings{ScanIntervalMinutes: ip(0)}, &AgentSettings{ScanIntervalMinutes: ip(5)}); eff.ScanIntervalMinutes != 5 {
		t.Fatalf("invalid override not skipped: %+v", eff)
	}
	if d := DiffAgent(AgentEffective{TransferCapMiB: 100}, eff); len(d) != 2 {
		t.Fatalf("diff = %+v", d)
	}
}

func TestDefaultsGroup(t *testing.T) {
	set := &AgentSettings{ScanIntervalMinutes: ip(5)}
	groups := []AgentGroupRef{
		{GroupID: "grp_b", Name: "zeta", Settings: set},
		{GroupID: "grp_a", Name: "alpha", Settings: set},
		{GroupID: "grp_c", Name: "aaa"}, // no settings: never chosen automatically
	}
	if g := DefaultsGroup(nil, groups); g != "grp_a" {
		t.Fatalf("auto = %q", g)
	}
	if g := DefaultsGroup(&AgentSettings{DefaultsGroupID: "grp_c"}, groups); g != "grp_c" {
		t.Fatalf("explicit = %q", g)
	}
	if g := DefaultsGroup(&AgentSettings{DefaultsGroupID: "grp_gone"}, groups); g != "grp_a" {
		t.Fatalf("not a member = %q", g)
	}
	if g := DefaultsGroup(nil, groups[2:]); g != "" {
		t.Fatalf("none = %q", g)
	}
}

package v1

import (
	"encoding/json"
	"testing"
	"time"
)

func sampleSettingsDocument() SettingsDocument {
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	return SettingsDocument{Schema: SchemaSettingsDocument, Scope: SettingsScopeCluster, Revision: 2,
		Values:    map[string]json.RawMessage{"origins.allow_networks": json.RawMessage(`["10.0.0.0/8"]`)},
		Note:      "allow the lab network",
		UpdatedAt: &at, UpdatedBy: fixedID(PrefixUser, 1)}
}

func TestSettingsGoldens(t *testing.T) {
	checkGolden(t, "settings_document.json", SchemaSettingsDocument, sampleSettingsDocument(), func() any { return &SettingsDocument{} })
	checkGolden(t, "settings_rollback.json", SchemaSettingsRollback,
		SettingsRollback{Schema: SchemaSettingsRollback, Revision: 1, Note: "undo"}, func() any { return &SettingsRollback{} })
	d := sampleSettingsDocument()
	view := Settings{Schema: SchemaSettings, Scope: SettingsScopeCluster, Current: d,
		Effective: []SettingValue{{Key: "origins.allow_networks", Value: d.Values["origins.allow_networks"], Source: SettingSourceCluster,
			FileValue: json.RawMessage(`["192.168.0.0/16"]`), FileShadowed: true}},
		History: []SettingsDocument{}, Imported: []string{"origins.allow_networks"}, Counts: SettingsCounts{Applied: 1},
		Nodes: []SettingsNode{{NodeID: fixedID(PrefixNode, 1), Conn: ConnOnline, State: TransportApplied, AppliedRevision: 2, AppliedKnown: true}}}
	checkGolden(t, "settings.json", SchemaSettings, view, func() any { return &Settings{} })
}

func TestSettingsValues(t *testing.T) {
	keys := ClusterSettingKeys()
	idx := KeyIndex(keys)
	k := idx["origins.allow_networks"]
	if c, err := k.CheckValue(json.RawMessage(`[" 10.1.2.3/8 ","10.0.0.0/8","fd00::/8"]`)); err != nil || string(c) != `["10.0.0.0/8","fd00::/8"]` {
		t.Fatalf("canonical %s %v", c, err)
	}
	for _, bad := range []string{`"10.0.0.0/8"`, `[1]`, `["10.0.0.0"]`, `null`, `{`} {
		if _, err := k.CheckValue(json.RawMessage(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	n := SettingKey{Key: "x.n", Type: SettingInt, Min: i64(1), Max: i64(5)}
	if _, err := n.CheckValue(json.RawMessage(`6`)); err == nil {
		t.Fatal("int above max accepted")
	}
	if _, err := n.CheckValue(json.RawMessage(`1.5`)); err == nil {
		t.Fatal("fraction accepted")
	}
	e := SettingKey{Key: "x.e", Type: SettingEnum, Options: []string{"a", "b"}}
	if _, err := e.CheckValue(json.RawMessage(`"c"`)); err == nil {
		t.Fatal("enum outside options accepted")
	}
	u := SettingKey{Key: "x.u", Type: SettingURL}
	if _, err := u.CheckValue(json.RawMessage(`"ftp://x"`)); err == nil {
		t.Fatal("ftp url accepted")
	}
	s := SettingKey{Key: "x.s", Type: SettingSecretRef}
	if _, err := s.CheckValue(json.RawMessage(`"hunter2"`)); err == nil {
		t.Fatal("plain secret accepted")
	}
	d := SettingsDocument{Schema: SchemaSettingsDocument, Scope: SettingsScopeCluster,
		Values: map[string]json.RawMessage{"agent.scan_interval_minutes": json.RawMessage(`5`), "nope": json.RawMessage(`1`)}}
	if errs, _ := d.Problems(keys); len(errs) != 2 {
		t.Fatalf("node-scope and unknown keys must be refused in the cluster document: %+v", errs)
	}
	ch := DiffSettings(map[string]json.RawMessage{"a": json.RawMessage(`1`)}, map[string]json.RawMessage{"b": json.RawMessage(`2`)})
	if len(ch) != 2 || SettingsSummary(ch) != "a 1→default, b default→2" {
		t.Fatalf("diff %+v %q", ch, SettingsSummary(ch))
	}
}

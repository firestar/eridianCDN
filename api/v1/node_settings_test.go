package v1

import (
	"encoding/json"
	"testing"
)

// TestResolveNodePrecedence (card ST3): server record → defaults group →
// cluster default record, per key, for typed knobs and Values alike.
func TestResolveNodePrecedence(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	cluster := &AgentSettings{ScanIntervalMinutes: ip(30), TransferCapMiB: ip(500), Values: map[string]json.RawMessage{
		NodeKeyLogLevel: raw(`"warn"`), NodeKeyCacheMax: raw(`1073741824`), NodeKeyLogFormat: raw(`"json"`)}}
	grp := &AgentSettings{TransferCapMiB: ip(100), Values: map[string]json.RawMessage{NodeKeyCacheMax: raw(`536870912`), NodeKeyLogLevel: raw(`"info"`)}}
	node := &AgentSettings{Values: map[string]json.RawMessage{NodeKeyLogLevel: raw(`"debug"`)}}
	groups := []AgentGroupRef{{GroupID: "grp_a", Name: "a", Settings: grp}}

	res := ResolveNode(node, groups, cluster)
	if res.Effective.TransferCapMiB != 100 || res.Sources.TransferCapMiB != AgentSourceGroup {
		t.Errorf("cap: %+v %+v", res.Effective, res.Sources)
	}
	if res.Effective.ScanIntervalMinutes != 30 || res.Sources.ScanIntervalMinutes != AgentSourceCluster {
		t.Errorf("scan: %+v %+v", res.Effective, res.Sources)
	}
	if res.Sources.ReportIntervalSeconds != AgentSourceDefault {
		t.Errorf("report source %s", res.Sources.ReportIntervalSeconds)
	}
	want := map[string][2]string{
		NodeKeyLogLevel:  {`"debug"`, string(AgentSourceNode)},
		NodeKeyCacheMax:  {`536870912`, string(AgentSourceGroup)},
		NodeKeyLogFormat: {`"json"`, string(AgentSourceCluster)},
	}
	if len(res.Values) != len(want) {
		t.Fatalf("values %v", res.Values)
	}
	for k, w := range want {
		if string(res.Values[k]) != w[0] || string(res.ValueSources[k]) != w[1] {
			t.Errorf("%s = %s from %s, want %s from %s", k, res.Values[k], res.ValueSources[k], w[0], w[1])
		}
	}
	// Nothing anywhere: no delivery, empty hash.
	if d := ResolveNode(nil, nil, nil).Delivery(); d != nil || d.Hash() != "" {
		t.Errorf("empty delivery %+v", d)
	}
	// Hash follows the values.
	if a, b := res.Delivery().Hash(), ResolveNode(nil, groups, cluster).Delivery().Hash(); a == "" || a == b {
		t.Errorf("hashes %q %q", a, b)
	}
}

func TestNodeValues(t *testing.T) {
	ok := map[string]string{
		NodeKeyAdvertise:       `"10.0.0.5:7443"`,
		NodeKeyConcurrency:     `8`,
		NodeKeyMinFree:         `0`,
		NodeKeyCapacity:        `1000`,
		NodeKeyCacheMax:        `16777216`,
		NodeKeyHTTPSPort:       `8443`,
		NodeKeyOriginNetworks:  `["10.0.0.0/8","10.0.0.0/8"]`,
		NodeKeyLogLevel:        `"error"`,
		NodeKeyLogFormat:       `"text"`,
		NodeKeyShutdownTimeout: `600`,
	}
	for k, v := range ok {
		if _, err := CheckNodeValue(k, json.RawMessage(v)); err != nil {
			t.Errorf("%s=%s: %v", k, v, err)
		}
	}
	if c, _ := CheckNodeValue(NodeKeyOriginNetworks, json.RawMessage(`["10.0.0.0/8","10.0.0.0/8"]`)); string(c) != `["10.0.0.0/8"]` {
		t.Errorf("canonical %s", c)
	}
	bad := map[string]string{
		NodeKeyAdvertise:         `"no-port"`,
		NodeKeyConcurrency:       `65`,
		NodeKeyCacheMax:          `1024`,
		NodeKeyHTTPSPort:         `70000`,
		NodeKeyLogLevel:          `"trace"`,
		NodeKeyLogFormat:         `"xml"`,
		NodeKeyShutdownTimeout:   `601`,
		NodeKeyTransferCap:       `5`, // typed knob: not a Values key
		"edge.unknown":           `1`,
		NodeKeyOriginNetworks:    `["nope"]`,
		NodeKeyMinFree:           `-1`,
		NodeKeyCapacity:          `0`,
		"origins.allow_networks": `[]`, // cluster key
		NodeKeyScanIntervalMins:  `5`,
		NodeKeyReportInterval:    `5`,
	}
	for k, v := range bad {
		if _, err := CheckNodeValue(k, json.RawMessage(v)); err == nil {
			t.Errorf("%s=%s accepted", k, v)
		}
	}
	s := &AgentSettings{Schema: SchemaAgentSettings, Values: map[string]json.RawMessage{NodeKeyLogLevel: json.RawMessage(`"trace"`)}}
	if s.Validate() == nil || s.Empty() {
		t.Error("record with a bad value validated or empty")
	}
	a := &AgentSettings{Values: map[string]json.RawMessage{NodeKeyLogLevel: json.RawMessage(`"info"`)}}
	b := &AgentSettings{Values: map[string]json.RawMessage{NodeKeyLogLevel: json.RawMessage(`"debug"`)}}
	if a.SameValues(b) || len(DiffAgentSettings(a, b)) != 1 {
		t.Error("value diff not seen")
	}
}

func TestNodeConfigReportAndOriginContract(t *testing.T) {
	rep := &NodeConfigReport{FileSettings: map[string]json.RawMessage{NodeKeyCacheMax: json.RawMessage(`1073741824`),
		NodeKeyScanIntervalMins: json.RawMessage(`5`)}, Roots: []LegacyRoot{{ShareID: fixedID(PrefixShare, 1), Path: "/srv/a"}},
		CertificateFiles: 1, OriginCredentialNames: []string{"media-ro"}}
	if err := rep.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*NodeConfigReport){
		"unknown key": func(r *NodeConfigReport) { r.FileSettings["nope"] = json.RawMessage(`1`) },
		"bad root":    func(r *NodeConfigReport) { r.Roots = []LegacyRoot{{ShareID: "x", Path: "/a"}} },
		"bad name":    func(r *NodeConfigReport) { r.OriginCredentialNames = []string{"Has Space"} },
	} {
		r := *rep
		r.FileSettings = map[string]json.RawMessage{}
		for k, v := range rep.FileSettings {
			r.FileSettings[k] = v
		}
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	id := fixedID(PrefixStoredCredential, 1)
	if !IsStoredCredentialRef(id) || IsStoredCredentialRef("media-ro") {
		t.Error("IsStoredCredentialRef")
	}
	if validateNodeOriginCredentials([]NodeOriginCredential{{ID: id, Name: "m", Revision: 1}, {ID: id, Name: "m", Revision: 1}}, nil) == nil {
		t.Error("duplicate reference accepted")
	}
	up := &OriginCredentialUpload{Schema: SchemaOriginCredentialUpload, Name: "media-ro", OriginKeys: OriginKeys{AccessKeyID: "AK"}}
	if up.Validate() == nil {
		t.Error("upload without secret accepted")
	}
	up.SecretAccessKey = "s"
	if err := up.Validate(); err != nil {
		t.Error(err)
	}
	// Catalog: every node key is in the cluster catalog with Scope node.
	idx := KeyIndex(ClusterSettingKeys())
	for _, k := range NodeSettingKeys() {
		if c, ok := idx[k.Key]; !ok || c.Scope != SettingsScopeNode || c.AppliesTo != SettingsAppliesNodes {
			t.Errorf("catalog %s: %+v", k.Key, c)
		}
	}
}

package v1

import (
	"encoding/json"
	"testing"
)

// TestRetiredKeysDroppedOnWrite (card PD6): a client holding a settings
// document from before the upgrade (1.0.2 stored cloud.callback_url and
// remote.callback_url) can still save it: the retired keys are dropped
// with a warning instead of refusing the whole document.
func TestRetiredKeysDroppedOnWrite(t *testing.T) {
	d := SettingsDocument{Schema: SchemaSettingsDocument, Scope: SettingsScopeCluster, Values: map[string]json.RawMessage{
		"cloud.callback_url":  json.RawMessage(`"https://ctl.example.com:7404"`),
		"remote.callback_url": json.RawMessage(`"https://ctl.example.com:7404"`),
	}}
	errs, warns := d.Problems(ClusterSettingKeys())
	if len(errs) != 0 {
		t.Fatalf("retired keys refused: %+v", errs)
	}
	if len(d.Values) != 0 || len(warns) != 2 || warns[0].Field != "values.cloud.callback_url" {
		t.Fatalf("values %v warnings %+v", d.Values, warns)
	}
	d.Values = map[string]json.RawMessage{"cloud.not_a_key": json.RawMessage(`1`)}
	if errs, _ := d.Problems(ClusterSettingKeys()); len(errs) != 1 {
		t.Fatalf("unknown key must still be refused: %+v", errs)
	}
}

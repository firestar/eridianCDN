package mcpguide_test

import (
	"encoding/json"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestHelpLiveClusterDocuments: settings.* and cloud_settings.* report the
// value and revision of their own document, not the transport settings'.
func TestHelpLiveClusterDocuments(t *testing.T) {
	cur := apiv1.DefaultTransportSettings()
	cur.Revision = 3
	ctl := &fakeController{routes: map[string]any{
		"/api/v1/transport": apiv1.Transport{Schema: apiv1.SchemaTransport, Current: cur},
		"/api/v1/settings/cluster": apiv1.Settings{Schema: apiv1.SchemaSettings, Current: apiv1.SettingsDocument{Revision: 7}, Effective: []apiv1.SettingValue{
			{Key: apiv1.SettingShareUploadMaxBytes, Value: json.RawMessage(`1048576`), Source: "cluster"},
			{Key: "smtp.host", Value: json.RawMessage(`""`), Source: "default"},
		}},
		"/api/v1/cloud-settings": apiv1.CloudSettings{Schema: apiv1.SchemaCloudSettings, Revision: 5, CatalogTTLSeconds: 900,
			PriceTTLSeconds: 3600, HighCostThresholdUSDMicros: 1_000_000_000},
	}}
	cs := connect(t, ctl, identity("cluster.read"))
	for _, c := range []struct {
		key, value, source string
		rev                uint64
	}{
		{"settings." + apiv1.SettingShareUploadMaxBytes, "1048576", "cluster", 7},
		{"settings.smtp.host", "", "default", 7},
		{"cloud_settings.catalog_ttl_seconds", "900", "cluster", 5},
		{"transport.concurrency", "", "cluster", 3},
	} {
		out := help(t, cs, map[string]any{"key": c.key})
		if c.key == "transport.concurrency" {
			c.value = out.Live.Value
		}
		if lv := out.Live; lv == nil || !lv.Available || lv.Value != c.value || lv.Source != c.source || lv.Revision != c.rev {
			t.Errorf("%s live: %+v", c.key, out.Live)
		} else if (lv.Nodes != nil) != (c.key == "transport.concurrency") {
			t.Errorf("%s node counts: %+v", c.key, lv.Nodes)
		}
	}
}

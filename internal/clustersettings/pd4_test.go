package clustersettings

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// TestRetiredRemoteCallbackURLIsDropped (card PD4): a document an earlier
// version stored with remote.callback_url still loads, the key is gone
// and the document can be saved again.
func TestRetiredRemoteCallbackURLIsDropped(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, t.TempDir())
	s := New(auth.Static(st), Options{})
	if _, err := s.Put(ctx, owner, 0, doc(map[string]string{"remote.concurrency": `3`})); err != nil {
		t.Fatal(err)
	}
	// Simulate the older version's document.
	if err := st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceSettings, apiv1.SettingsScopeCluster)
		if err != nil {
			return err
		}
		var d map[string]any
		_ = json.Unmarshal(res.Data, &d)
		d["current"].(map[string]any)["values"].(map[string]any)["remote.callback_url"] = "https://ctl.example.com:7404"
		b, _ := json.Marshal(d)
		_, err = tx.Update(apiv1.ResourceSettings, apiv1.SettingsScopeCluster, res.Revision, b, store.Change{Actor: owner, Summary: "old version"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := s.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := v.Current.Values["remote.callback_url"]; ok {
		t.Fatal("retired key still in the document")
	}
	next := doc(map[string]string{"remote.concurrency": `5`})
	if _, err := s.Put(ctx, owner, v.Current.Revision, next); err != nil {
		t.Fatalf("saving after the retired key: %v", err)
	}
	if _, ok := apiv1.KeyIndex(apiv1.ClusterSettingKeys())["remote.callback_url"]; ok {
		t.Fatal("remote.callback_url is still a setting")
	}
}

// TestConsoleOriginsSetting (card PD4): console.origins takes LAN http and
// https origins, nothing else; console.link_url is a URL.
func TestConsoleOriginsSetting(t *testing.T) {
	ctx := context.Background()
	s := New(auth.Static(openStore(t, t.TempDir())), Options{})
	val, err := s.Validate(ctx, doc(map[string]string{"console.origins": `["http://10.0.0.5:7400", "https://console.example.com"]`,
		"console.link_url": `"http://10.0.0.5:7400"`}))
	if err != nil || !val.Valid {
		t.Fatalf("valid origins refused: %+v %v", val, err)
	}
	val, _ = s.Validate(ctx, doc(map[string]string{"console.origins": `["ftp://x", "http://10.0.0.5:7400/path"]`}))
	if val.Valid || len(val.Errors) != 2 || !strings.HasPrefix(val.Errors[0].Field, "values.console.origins[") {
		t.Fatalf("bad origins accepted: %+v", val)
	}
	k := apiv1.KeyIndex(apiv1.ClusterSettingKeys())["console.origins"]
	if !k.Reauth || k.Format != apiv1.SettingFormatConsoleOrigin {
		t.Fatalf("console.origins must need the password: %+v", k)
	}
}

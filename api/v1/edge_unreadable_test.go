package v1

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// TestUnreadableSettingStaysWithItsService: a setting of a type this build
// does not expect makes the one service refusable, on the wire and after it
// was stored, and leaves the rest of the snapshot alone.
func TestUnreadableSettingStaysWithItsService(t *testing.T) {
	b, _ := json.Marshal(featureSnapshot())
	for what, c := range map[string][2]string{
		"protection":     {`"max_lifetime_seconds":604800`, `"max_lifetime_seconds":"a week"`},
		"whole object":   {`"access":{"deny_ips":["192.0.2.1"]}`, `"access":["192.0.2.1"]`},
		"other setting":  {`"compression":{"mode":"gzip"}`, `"compression":true`},
		"too large":      {`"rate_limit":{"requests":1`, `"rate_limit":{"requests":1e99`},
		"guarded prefix": {`"guarded_prefixes":["/private/","/internal/"]`, `"guarded_prefixes":"/private/"`},
	} {
		text := string(b)

		if strings.Count(text, c[0]) != 1 {
			t.Fatalf("%s: the fixture has no single %s", what, c[0])
		}
		var s ClusterSnapshot
		if err := Decode([]byte(strings.Replace(text, c[0], c[1], 1)), SchemaClusterSnapshot, &s); err != nil {
			t.Errorf("%s: the snapshot is refused: %v", what, err)
			continue
		}
		check := func(when string, s ClusterSnapshot) {
			marked := 0
			for _, sv := range s.Services {
				if slices.Contains(sv.Needs(), FeatureUnreadable) {
					marked++
				}
			}
			if len(s.Services) != 5 || marked != 1 {
				t.Errorf("%s, %s: %d services, %d marked", what, when, len(s.Services), marked)
			}
		}
		check("received", s)
		stored, _ := json.Marshal(s)
		var again ClusterSnapshot
		if err := Decode(stored, SchemaClusterSnapshot, &again); err != nil {
			t.Fatal(err)
		}
		check("stored", again)
	}
	// The negative cache is inside cache.
	sv := NodeService{Name: "n", Cache: &CachePolicy{MaxTTLSeconds: 7, Negative: &NegativeCache{NotFoundTTLSeconds: 1}}}
	one, _ := json.Marshal(sv)
	var got NodeService
	if err := json.Unmarshal([]byte(strings.Replace(string(one), `"negative":{"not_found_ttl_seconds":1}`, `"negative":1`, 1)), &got); err != nil ||
		!slices.Contains(got.Requires, FeatureUnreadable) || got.Cache == nil || got.Cache.MaxTTLSeconds != 7 {
		t.Errorf("negative cache: %v %+v", err, got)
	}
	// A broken base field is still an error.
	if err := json.Unmarshal([]byte(`{"domains":7,"compression":true}`), &got); err == nil {
		t.Error("wrong domains accepted")
	}
}

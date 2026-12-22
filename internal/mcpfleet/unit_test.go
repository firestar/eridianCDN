package mcpfleet

import (
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

func callAs(cred string) *mcpserver.Call {
	return &mcpserver.Call{Identity: &apiv1.CredentialIdentity{Credential: apiv1.APICredential{ID: cred}}}
}

func TestConfirmerBinding(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	c := newConfirmer(func() time.Time { return now })
	alice, bob := callAs("apic_a"), callAs("apic_b")
	req := map[string]any{"action": "hold", "nodes": []string{"node_1"}}
	tok, exp := c.issue(alice, "eridian_fleet_action", req, map[string]uint64{"node_1": 4}, "")
	if !strings.HasPrefix(tok, confirmPrefix) || !exp.Equal(now.Add(ConfirmTTL)) {
		t.Fatalf("token %q exp %v", tok, exp)
	}
	for name, try := range map[string]func() error{
		"other credential": func() error { _, err := c.redeem(bob, "eridian_fleet_action", tok, req); return err },
		"other tool":       func() error { _, err := c.redeem(alice, "eridian_share_pause", tok, req); return err },
		"other request": func() error {
			_, err := c.redeem(alice, "eridian_fleet_action", tok, map[string]any{"action": "drain", "nodes": []string{"node_1"}})
			return err
		},
		"unknown token": func() error { _, err := c.redeem(alice, "eridian_fleet_action", confirmPrefix+"00", req); return err },
	} {
		if err := try(); !mcpserver.IsCode(err, apiv1.CodeInvalidArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Mismatches did not consume it; the right redeem does, once.
	g, err := c.redeem(alice, "eridian_fleet_action", tok, req)
	if err != nil || g.revs["node_1"] != 4 {
		t.Fatalf("redeem: %+v %v", g, err)
	}
	if _, err := c.redeem(alice, "eridian_fleet_action", tok, req); !mcpserver.IsCode(err, apiv1.CodeInvalidArgument) {
		t.Fatalf("second redeem: %v", err)
	}
	// Expiry.
	tok, _ = c.issue(alice, "t", req, nil, "s")
	now = now.Add(ConfirmTTL)
	if _, err := c.redeem(alice, "t", tok, req); !mcpserver.IsCode(err, apiv1.CodeFailedPrecondition) {
		t.Fatalf("expired: %v", err)
	}
	// Bounded: old grants are dropped past maxGrants.
	for range maxGrants + 10 {
		c.issue(alice, "t", req, nil, "")
	}
	if len(c.grants) > maxGrants {
		t.Fatalf("%d grants kept", len(c.grants))
	}
}

func TestRedact(t *testing.T) {
	secret := apiv1.APICredentialTokenPrefix + strings.Repeat("x", 40)
	in := map[string]any{"node_id": "node_1", "Password": "p", "api_key": "k", "smtp_token": "t", "otp": "1",
		"footprint": "keep", "list": []any{map[string]any{"cookie": "c"}, "text " + secret}, "empty_secret": ""}
	out := redact(in).(map[string]any)
	for _, k := range []string{"Password", "api_key", "smtp_token", "otp"} {
		if out[k] != Redacted {
			t.Errorf("%s = %v", k, out[k])
		}
	}
	if out["footprint"] != "keep" || out["node_id"] != "node_1" || out["empty_secret"] != "" {
		t.Errorf("over-redacted: %v", out)
	}
	l := out["list"].([]any)
	if l[0].(map[string]any)["cookie"] != Redacted || l[1] != "text "+Redacted {
		t.Errorf("list = %v", l)
	}
	if redactRaw(nil) != nil || redactRaw([]byte("not json")) != Redacted {
		t.Error("redactRaw edge cases")
	}
}

func TestEditShareDisruption(t *testing.T) {
	sh := apiv1.Share{ID: "share_x", Policy: apiv1.DefaultSharePolicy()}
	u64 := func(v uint64) *uint64 { return &v }
	i := func(v int) *int { return &v }
	cases := []struct {
		name       string
		in         ShareUpdateInput
		changes    int
		disruptive bool
	}{
		{"no change", ShareUpdateInput{Retention: &RetentionEdit{Days: i(14)}}, 0, false},
		{"longer retention", ShareUpdateInput{Retention: &RetentionEdit{Days: i(30)}}, 1, false},
		{"limit added", ShareUpdateInput{Bandwidth: &BandwidthEdit{PerNode: u64(1 << 20)}}, 1, true},
		{"limit removed", ShareUpdateInput{Bandwidth: &BandwidthEdit{PerNode: u64(0)}}, 0, false},
		{"manual schedule", ShareUpdateInput{Schedule: &apiv1.ShareSchedule{Mode: apiv1.ScheduleManual}}, 1, true},
		{"remove missing exclusion", ShareUpdateInput{RemoveExclusions: []string{"a"}}, -1, false},
		{"full replication already", ShareUpdateInput{FullReplication: true}, 0, false},
		{"placement", ShareUpdateInput{Placement: &PlacementEdit{Copies: 2}}, 1, true},
	}
	for _, tc := range cases {
		_, _, ch, why, err := editShare(sh, tc.in)
		if tc.changes < 0 {
			if err == nil {
				t.Errorf("%s: want error", tc.name)
			}
			continue
		}
		if err != nil || len(ch) != tc.changes || (len(why) > 0) != tc.disruptive {
			t.Errorf("%s: changes %v why %v err %v", tc.name, ch, why, err)
		}
	}
}

// TestNodeTotals: every figure of a bucket reaches the totals.
func TestNodeTotals(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	ps := []apiv1.NodePoint{
		{Requests: 1, CacheBypass: 1, CacheSyncOut: 1, CacheSyncIn: 1, CacheSyncDropped: 1, PeerHits: 1, CacheShareWritten: 1, CacheShareHits: 1,
			CacheShareDropped: 1, CacheShareEvicted: 1, LatencyP95Ms: f(90), CPURatio: f(0.5), MemRatio: f(0.25)},
		{Missing: true},
		{Requests: 1, CacheBypass: 2, CacheSyncOut: 2, CacheSyncIn: 2, CacheSyncDropped: 2, PeerHits: 2, CacheShareWritten: 2, CacheShareHits: 2,
			CacheShareDropped: 2, CacheShareEvicted: 2, LatencyP95Ms: f(40), CPURatio: f(0.75)},
	}
	g := nodeTotals(ps)
	for i, v := range []uint64{g.CacheBypass, g.CacheSyncOut, g.CacheSyncIn, g.CacheSyncDropped, g.PeerHits, g.CacheShareWritten, g.CacheShareHits,
		g.CacheShareDropped, g.CacheShareEvicted} {
		if v != 3 {
			t.Errorf("figure %d = %d, want 3", i, v)
		}
	}
	if *g.WorstP95Ms != 90 || *g.LastCPU != 0.75 || *g.LastMem != 0.25 || g.MissingBuckets != 1 {
		t.Errorf("totals %+v", g)
	}
}

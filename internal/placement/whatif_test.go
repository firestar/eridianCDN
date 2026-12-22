package placement

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

var update = flag.Bool("update", false, "rewrite the console's engine fixture")

// engineFixture is the what-if the console's unit tests check their math
// against (web/src/shares/whatIfModel.test.ts), so console figures cannot
// drift from this engine.
const engineFixture = "../../web/src/shares/testdata/placement_whatif.engine.json"

// fixShare is a valid, fixed share ID.
const fixShare = "share_000000000000000000000000pg"

// whatIfMembers: NYC 4 receivers (one offline) and a send-only source, FRA
// 2 receivers, SIN 1 receiver. 7000003 logical bytes (not divisible by
// the member counts, so integer rounding is part of the contract).
func whatIfMembers() ([]StatusMember, map[string]string) {
	rep := func(b int64) *apiv1.ShareReport {
		return &apiv1.ShareReport{State: apiv1.MemberActive, Bytes: b, Files: 120, FreeBytes: 1 << 40}
	}
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	ms := []StatusMember{
		{Member: Member{NodeID: "node_nyc0", SiteID: "site_nyc", Role: apiv1.ShareSendOnly}, Name: "nyc-src", Report: rep(7000003), ReportedAt: at},
		{Member: Member{NodeID: "node_nyc1", SiteID: "site_nyc", Role: apiv1.ShareReceiveOnly}, Name: "nyc-1", Report: rep(3500001), ReportedAt: at},
		{Member: Member{NodeID: "node_nyc2", SiteID: "site_nyc", Role: apiv1.ShareReceiveOnly}, Name: "nyc-2", Report: rep(3500002), ReportedAt: at},
		{Member: Member{NodeID: "node_nyc3", SiteID: "site_nyc", Role: apiv1.ShareReadWrite}, Name: "nyc-3", Report: rep(3500000), ReportedAt: at},
		{Member: Member{NodeID: "node_nyc4", SiteID: "site_nyc", Role: apiv1.ShareReceiveOnly}, Name: "nyc-4", LostReason: apiv1.LostOffline},
		{Member: Member{NodeID: "node_fra1", SiteID: "site_fra", Role: apiv1.ShareReceiveOnly}, Name: "fra-1", Report: rep(7000003), ReportedAt: at},
		{Member: Member{NodeID: "node_fra2", SiteID: "site_fra", Role: apiv1.ShareReceiveOnly}, Name: "fra-2", Report: rep(7000003), ReportedAt: at},
		{Member: Member{NodeID: "node_sin1", SiteID: "site_sin", Role: apiv1.ShareReceiveOnly}, Name: "sin-1", Report: rep(7000003), ReportedAt: at},
	}
	return ms, map[string]string{"site_nyc": "NYC", "site_fra": "FRA", "site_sin": "SIN", "site_lon": "LON"}
}

func zoneOf(st apiv1.SharePlacementStatus, site string) apiv1.PlacementZone {
	for _, z := range st.Zones {
		if z.SiteID == site {
			return z
		}
	}
	return apiv1.PlacementZone{}
}

func TestWhatIf(t *testing.T) {
	ms, sites := whatIfMembers()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	pol := &apiv1.SharePlacement{Copies: 2}

	// No hypothetical servers: the plan is exactly the plan endpoint's.
	plain := WhatIf(fixShare, pol, ms, nil, nil, sites, now)
	if want := Status(fixShare, pol, ms, sites, now); !reflect.DeepEqual(plain.Plan, want) || plain.HypotheticalServers != 0 || len(plain.Scenarios) != 0 {
		t.Fatalf("plain what-if differs from Status:\n%+v\n%+v", plain.Plan, want)
	}
	if !zoneOf(plain.Plan, "site_sin").Insufficient {
		t.Fatal("SIN with one server should be short of 2 copies")
	}

	extra := []apiv1.PlacementExtraServers{{SiteID: "site_sin", Count: 2}, {SiteID: "site_lon", Count: 3}}
	w := WhatIf(fixShare, pol, ms, extra, []int{0, 1, 2, 3}, sites, now)
	if err := w.Validate(); err != nil {
		t.Fatal(err)
	}
	if w.HypotheticalServers != 5 || len(w.Scenarios) != 4 || len(w.Plan.Zones) != 4 {
		t.Fatalf("what-if %+v", w)
	}
	sin, lon := zoneOf(w.Plan, "site_sin"), zoneOf(w.Plan, "site_lon")
	if sin.Available != 3 || sin.EffectiveCopies != 2 || sin.Insufficient || lon.SiteName != "LON" || lon.Available != 3 || lon.EffectiveCopies != 2 {
		t.Fatalf("sin %+v lon %+v", sin, lon)
	}
	hyp := 0
	for _, z := range w.Plan.Zones {
		for _, n := range z.Nodes {
			if n.Hypothetical {
				hyp++
				if !n.Eligible || n.Lost || n.Role != apiv1.ShareReceiveOnly || n.ExpectedBytes != 7000003*2/3 {
					t.Fatalf("hypothetical %+v", n)
				}
			}
		}
	}
	if hyp != 5 {
		t.Fatalf("%d hypothetical nodes", hyp)
	}
	// Available receivers: 3 NYC (the fourth is offline) + 2 FRA + 1 SIN real, 5 hypothetical.
	if w.Plan.FullBytes != 7000003*11 || w.Plan.PlannedBytes != 7000003*8 {
		t.Fatalf("bytes full %d planned %d", w.Plan.FullBytes, w.Plan.PlannedBytes)
	}
	// Every scenario equals Status under that copy count.
	for _, sc := range w.Scenarios {
		p := *pol
		p.Copies = sc.Copies
		all := append(append([]StatusMember{}, ms...), hypotheticalMembers(extra)...)
		if want := Scenario(Status(fixShare, &p, all, sites, now)); !reflect.DeepEqual(sc, want) {
			t.Fatalf("scenario %d:\n%+v\n%+v", sc.Copies, sc, want)
		}
	}
	three := w.Scenarios[3]
	if three.InsufficientZones != 1 || three.Holders != 3+2+3+3 || three.PlannedBytes != 7000003*11 {
		t.Fatalf("3 copies %+v", three)
	}
	// Full replication without filters stores exactly the full figure:
	// the Full row and the headline agree.
	if full := w.Scenarios[0]; full.Mode != apiv1.PlacementFull || full.Holders != 3+2+3+3 || full.FullBytes != w.Plan.FullBytes ||
		full.PlannedBytes != full.FullBytes {
		t.Fatalf("full %+v", full)
	}

	// A group filter: hypothetical servers count only with the group.
	grp := &apiv1.SharePlacement{Copies: 1, GroupIDs: []string{"group_a"}}
	g := WhatIf(fixShare, grp, ms, []apiv1.PlacementExtraServers{{SiteID: "site_lon", Count: 2}, {SiteID: "site_sin", Count: 1, GroupIDs: []string{"group_a"}}}, nil, sites, now)
	if z := zoneOf(g.Plan, "site_lon"); z.Eligible != 0 || z.Members != 2 {
		t.Fatalf("lon without group %+v", z)
	}
	if z := zoneOf(g.Plan, "site_sin"); z.Eligible != 1 || z.EffectiveCopies != 1 {
		t.Fatalf("sin with group %+v", z)
	}

	// The console fixture.
	got, _ := json.MarshalIndent(w, "", "  ")
	got = append(got, '\n')
	if *update {
		if err := os.MkdirAll(filepath.Dir(engineFixture), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(engineFixture, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(engineFixture)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/placement -run TestWhatIf -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("engine output changed; rerun with -update and the web tests:\n%s", got)
	}
}

func hypotheticalMembers(extra []apiv1.PlacementExtraServers) []StatusMember {
	w := WhatIf("", nil, nil, extra, nil, nil, time.Time{})
	var out []StatusMember
	for _, z := range w.Plan.Zones {
		for _, n := range z.Nodes {
			out = append(out, StatusMember{Member: Member{NodeID: n.NodeID, SiteID: z.SiteID, Role: n.Role}, Name: n.Name, Hypothetical: true})
		}
	}
	return out
}

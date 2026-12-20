package v1

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func samplePlacementStatus() *SharePlacementStatus {
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	return &SharePlacementStatus{Schema: SchemaSharePlacement, ShareID: fixedID(PrefixShare, 4), Mode: PlacementHashed,
		Placement:    SharePlacement{Copies: 2, SiteIDs: []string{fixedID(PrefixSite, 2)}},
		LogicalBytes: 9000, LogicalFiles: 10, FullBytes: 27000, PlannedBytes: 18000, UnderReplicated: true,
		InsufficientZones: 0, OverCapacityNodes: 1, Pending: 4, Surplus: 1, GeneratedAt: at,
		Zones: []PlacementZone{{SiteID: fixedID(PrefixSite, 2), SiteName: "sfo", Members: 3, Eligible: 3, Available: 2, Lost: 1,
			Copies: 2, EffectiveCopies: 2, PlannedBytes: 18000, Nodes: []PlacementNode{
				{NodeID: fixedID(PrefixNode, 1), Name: "sfo-01", Role: ShareReadWrite, State: MemberActive, Eligible: true,
					ExpectedBytes: 9000, Files: 10, Bytes: 9000, FreeBytes: 1 << 30, Surplus: 1, ReportedAt: &at},
				{NodeID: fixedID(PrefixNode, 3), Name: "sfo-02", Role: ShareReceiveOnly, State: MemberActive, Eligible: true,
					ExpectedBytes: 9000, Bytes: 1000, FreeBytes: 100, Pending: 4, OverCapacity: true, ReportedAt: &at},
				{NodeID: fixedID(PrefixNode, 5), Name: "sfo-03", Role: ShareReceiveOnly, State: MemberPending, Eligible: true,
					Lost: true, LostReason: LostOffline},
			}}}}
}

func TestPlacementGolden(t *testing.T) {
	checkGolden(t, "share_placement.json", SchemaSharePlacement, samplePlacementStatus(), func() any { return &SharePlacementStatus{} })
}

func TestPlacementValidation(t *testing.T) {
	ok := []SharePlacement{{}, {Copies: 16}, {Copies: 1, SiteIDs: []string{fixedID(PrefixSite, 1)}, GroupIDs: []string{fixedID(PrefixGroup, 1)}}}
	for _, p := range ok {
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	bad := map[string]struct {
		p     SharePlacement
		field string
	}{
		"negative":   {SharePlacement{Copies: -1}, "copies"},
		"too many":   {SharePlacement{Copies: 17}, "copies"},
		"site id":    {SharePlacement{SiteIDs: []string{fixedID(PrefixGroup, 1)}}, "site_ids[0]"},
		"dup group":  {SharePlacement{GroupIDs: []string{fixedID(PrefixGroup, 1), fixedID(PrefixGroup, 1)}}, "group_ids[1]"},
		"many sites": {SharePlacement{SiteIDs: make([]string, MaxPlacementFilters+1)}, "site_ids"},
	}
	for name, c := range bad {
		err := c.p.Validate()
		if e, isErr := err.(*Error); !isErr || e.Code != CodeInvalidArgument || e.Field != c.field {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Inside a share policy the field path is prefixed; nil stays absent.
	pol := DefaultSharePolicy()
	pol.Placement = &SharePlacement{Copies: 99}
	if err := pol.Validate(); err == nil || err.(*Error).Field != "placement.copies" {
		t.Errorf("policy: %v", err)
	}
	b, _ := json.Marshal(DefaultSharePolicy())
	if strings.Contains(string(b), "placement") {
		t.Errorf("nil placement encoded: %s", b)
	}
	var nilP *SharePlacement
	if nilP.Hashed() || (&SharePlacement{}).Hashed() || !(&SharePlacement{Copies: 1}).Hashed() {
		t.Error("Hashed")
	}
	req := PlacementPlanRequest{Schema: SchemaPlacementPlanRequest, Placement: &SharePlacement{Copies: 20}}
	if err := req.Validate(); err == nil || err.(*Error).Field != "placement.copies" {
		t.Errorf("plan request: %v", err)
	}
	if r := (ShareReport{ShareID: fixedID(PrefixShare, 1), State: MemberActive, Pending: -1}); validateShareReports([]ShareReport{r}) == nil {
		t.Error("negative pending accepted")
	}
}

func sampleWhatIfRequest() *PlacementWhatIfRequest {
	return &PlacementWhatIfRequest{Schema: SchemaPlacementWhatIfRequest, Placement: &SharePlacement{Copies: 2, SiteIDs: []string{fixedID(PrefixSite, 2)}},
		ExtraServers:  []PlacementExtraServers{{SiteID: fixedID(PrefixSite, 2), Count: 3, GroupIDs: []string{fixedID(PrefixGroup, 1)}}},
		CompareCopies: []int{0, 1, 2, 3}}
}

func sampleWhatIf() *PlacementWhatIf {
	st := samplePlacementStatus()
	st.Zones[0].Nodes = append(st.Zones[0].Nodes, PlacementNode{NodeID: "hypothetical." + fixedID(PrefixSite, 2) + ".001", Name: "New server 1",
		Role: ShareReceiveOnly, State: MemberPending, Eligible: true, ExpectedBytes: 6000, Hypothetical: true})
	return &PlacementWhatIf{Schema: SchemaPlacementWhatIf, ShareID: st.ShareID, HypotheticalServers: 1, Plan: *st,
		Scenarios: []PlacementScenario{
			{Copies: 0, Mode: PlacementFull, FullBytes: 36000, PlannedBytes: 27000, Holders: 3,
				Zones: []PlacementScenarioZone{{SiteID: fixedID(PrefixSite, 2), Available: 3, EffectiveCopies: 3, PlannedBytes: 27000, ServerBytes: 9000}}},
			{Copies: 4, Mode: PlacementHashed, FullBytes: 36000, PlannedBytes: 27000, InsufficientZones: 1, Holders: 3,
				Zones: []PlacementScenarioZone{{SiteID: fixedID(PrefixSite, 2), Available: 3, EffectiveCopies: 3, Insufficient: true, PlannedBytes: 27000, ServerBytes: 9000}}},
		}}
}

func TestPlacementWhatIfGolden(t *testing.T) {
	checkGolden(t, "placement_whatif_request.json", SchemaPlacementWhatIfRequest, sampleWhatIfRequest(), func() any { return &PlacementWhatIfRequest{} })
	checkGolden(t, "placement_whatif.json", SchemaPlacementWhatIf, sampleWhatIf(), func() any { return &PlacementWhatIf{} })
}

func TestPlacementWhatIfValidation(t *testing.T) {
	if err := sampleWhatIfRequest().Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (&PlacementWhatIfRequest{Schema: SchemaPlacementWhatIfRequest}).Validate(); err != nil {
		t.Fatalf("empty: %v", err)
	}
	site := func(n byte) string { return fixedID(PrefixSite, n) }
	many := make([]PlacementExtraServers, MaxPlacementFilters+1)
	for i := range many {
		many[i] = PlacementExtraServers{SiteID: fixedID(PrefixSite, byte(i+1)), Count: 1}
	}
	bad := map[string]struct {
		r     PlacementWhatIfRequest
		field string
	}{
		"copies":       {PlacementWhatIfRequest{Placement: &SharePlacement{Copies: 17}}, "placement.copies"},
		"site id":      {PlacementWhatIfRequest{ExtraServers: []PlacementExtraServers{{SiteID: fixedID(PrefixGroup, 1), Count: 1}}}, "extra_servers[0].site_id"},
		"dup site":     {PlacementWhatIfRequest{ExtraServers: []PlacementExtraServers{{SiteID: site(1), Count: 1}, {SiteID: site(1), Count: 2}}}, "extra_servers[1].site_id"},
		"zero count":   {PlacementWhatIfRequest{ExtraServers: []PlacementExtraServers{{SiteID: site(1)}}}, "extra_servers[0].count"},
		"total":        {PlacementWhatIfRequest{ExtraServers: []PlacementExtraServers{{SiteID: site(1), Count: MaxWhatIfServers}, {SiteID: site(2), Count: 1}}}, "extra_servers[1].count"},
		"group":        {PlacementWhatIfRequest{ExtraServers: []PlacementExtraServers{{SiteID: site(1), Count: 1, GroupIDs: []string{site(1)}}}}, "extra_servers[0].group_ids[0]"},
		"many sites":   {PlacementWhatIfRequest{ExtraServers: many}, "extra_servers"},
		"compare":      {PlacementWhatIfRequest{CompareCopies: []int{1, 17}}, "compare_copies[1]"},
		"compare dup":  {PlacementWhatIfRequest{CompareCopies: []int{2, 2}}, "compare_copies[1]"},
		"compare many": {PlacementWhatIfRequest{CompareCopies: make([]int, MaxPlacementCopies+2)}, "compare_copies"},
	}
	for name, c := range bad {
		c.r.Schema = SchemaPlacementWhatIfRequest
		err := c.r.Validate()
		if e, isErr := err.(*Error); !isErr || e.Code != CodeInvalidArgument || e.Field != c.field {
			t.Errorf("%s: %v", name, err)
		}
	}
	w := sampleWhatIf()
	w.Plan.Mode = "odd"
	if err := w.Validate(); err == nil || err.(*Error).Field != "plan.mode" {
		t.Errorf("what-if plan: %v", err)
	}
}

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

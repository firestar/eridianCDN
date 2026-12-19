package v1

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLookupSiteLocation(t *testing.T) {
	for _, name := range []string{"SFO", "sfo-1", "SFO edge", " sfo"} {
		if loc, ok := LookupSiteLocation(name); !ok || loc.City != "San Francisco" {
			t.Fatalf("%q: %+v %v", name, loc, ok)
		}
	}
	for _, name := range []string{"SFOX", "Sf", "zzz", "Frankfurt"} {
		if _, ok := LookupSiteLocation(name); ok {
			t.Fatalf("%q resolved", name)
		}
	}
}

func TestSiteWithLocation(t *testing.T) {
	s := Site{Name: "fra-2"}.WithLocation()
	if s.LocationSource != "builtin" || s.City != "Frankfurt" || s.Latitude == nil || s.Longitude == nil {
		t.Fatalf("builtin: %+v", s)
	}
	lat, lon := 1.5, 2.5
	s = Site{Name: "fra-2", City: "Offenbach", Latitude: &lat, Longitude: &lon}.WithLocation()
	if s.LocationSource != "override" || s.City != "Offenbach" || *s.Latitude != 1.5 {
		t.Fatalf("override: %+v", s)
	}
	s = Site{Name: "lab"}.WithLocation()
	b, _ := json.Marshal(s)
	for _, k := range []string{"city", "latitude", "longitude", "location_source", "shares_affected"} {
		if strings.Contains(string(b), k) {
			t.Fatalf("unknown location leaked %s: %s", k, b)
		}
	}
}

func TestSiteRequestLocationValidation(t *testing.T) {
	lat, bad := 10.0, 200.0
	for _, r := range []SiteRequest{
		{Schema: SchemaSiteRequest, Name: "x", Latitude: &lat},                  // one coordinate
		{Schema: SchemaSiteRequest, Name: "x", Latitude: &lat, Longitude: &bad}, // out of range
	} {
		if err := r.Validate(); err == nil {
			t.Fatalf("accepted %+v", r)
		}
	}
	ok := SiteRequest{Schema: SchemaSiteRequest, Name: "x", City: "Paris", Latitude: &lat, Longitude: &lat}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigRetryRequestValidate(t *testing.T) {
	if err := (&ConfigRetryRequest{Schema: SchemaConfigRetryRequest}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (&ConfigRetryRequest{Schema: SchemaConfigRetryRequest, NodeIDs: []string{"nope"}}).Validate(); err == nil {
		t.Fatal("bad node id accepted")
	}
}

func TestTelemetryHostValidation(t *testing.T) {
	bad := 1.5
	if err := (&TelemetryReport{Host: &HostGauge{CPURatio: &bad}}).Validate(); err == nil {
		t.Fatal("cpu ratio 1.5 accepted")
	}
	if err := (&TelemetryReport{Edge: &EdgeCounters{LatencyBuckets: make([]uint64, len(LatencyBoundsMs)+2)}}).Validate(); err == nil {
		t.Fatal("oversized histogram accepted")
	}
	if Range15m.Duration() == 0 {
		t.Fatal("15m range unknown")
	}
}

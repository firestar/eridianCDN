package geoip

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"eridian/internal/geoip/mmdbtest"
)

var testCities = []mmdbtest.City{
	{Prefix: "203.0.113.0/24", Country: "DE", City: "Frankfurt am Main", Latitude: 50.1109, Longitude: 8.6821},
	{Prefix: "198.51.100.0/25", Country: "US", City: "San Francisco", Latitude: 37.7749, Longitude: -122.4194},
	{Prefix: "2001:db8:1::/48", Country: "JP", City: "Tokyo", Latitude: 35.6762, Longitude: 139.6503},
}

func TestReaderLookups(t *testing.T) {
	for _, rs := range []int{24, 28} {
		b, err := mmdbtest.Build(rs, 1_766_000_000, testCities...)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "db.mmdb")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		db, err := Open(path)
		if err != nil {
			t.Fatalf("record size %d: %v", rs, err)
		}
		m := db.Metadata()
		if m.RecordSize != uint16(rs) || m.IPVersion != 6 || m.DatabaseType != "DBIP-City-Lite" || m.BuildEpoch != 1_766_000_000 {
			t.Fatalf("metadata %+v", m)
		}
		for ip, want := range map[string]string{"203.0.113.77": "Frankfurt am Main", "198.51.100.1": "San Francisco",
			"::ffff:203.0.113.9": "Frankfurt am Main", "2001:db8:1:2::1": "Tokyo"} {
			loc, ok := db.Lookup(netip.MustParseAddr(ip))
			if !ok || loc.City != want || !loc.HasCoords {
				t.Errorf("rs %d %s: %+v %v", rs, ip, loc, ok)
			}
		}
		loc, _ := db.Lookup(netip.MustParseAddr("203.0.113.1"))
		if loc.Country != "DE" || loc.Latitude != 50.1109 || loc.Longitude != 8.6821 {
			t.Errorf("record: %+v", loc)
		}
		for _, ip := range []string{"198.51.100.200", "192.0.2.1", "2001:db8:2::1", "10.1.2.3"} {
			if loc, ok := db.Lookup(netip.MustParseAddr(ip)); ok {
				t.Errorf("rs %d %s found: %+v", rs, ip, loc)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReaderRejectsGarbage(t *testing.T) {
	for name, b := range map[string][]byte{"empty": {}, "text": []byte("hello world"),
		"marker only": []byte("\xAB\xCD\xEFMaxMind.com\xe0")} {
		if _, err := FromBytes(b); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// A truncated tree with a valid-looking metadata section is refused or
	// at least never panics on lookup.
	b, _ := mmdbtest.Build(24, 1, testCities...)
	if db, err := FromBytes(b[40:]); err == nil {
		db.Lookup(netip.MustParseAddr("203.0.113.1"))
	}
}

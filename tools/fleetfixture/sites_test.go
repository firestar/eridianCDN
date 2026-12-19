package main

import (
	"testing"

	apiv1 "eridian/api/v1"
)

// Every fixture site must land on the console's world map: its name has
// to resolve in the built-in site location table.
func TestFixtureSitesHaveLocations(t *testing.T) {
	for _, name := range siteNames {
		loc, ok := apiv1.LookupSiteLocation(name)
		if !ok || loc.City == "" {
			t.Errorf("fixture site %q has no built-in location", name)
		}
	}
}

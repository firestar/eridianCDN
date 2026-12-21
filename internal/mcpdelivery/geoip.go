package mcpdelivery

import (
	"context"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// GeoIPIn takes no arguments.
type GeoIPIn struct{}

// geoip registers the IP geolocation database tools of global zones
// (contract v44).
func (m *module) geoip(r *mcpserver.Registry) {
	g := mcpserver.GroupDelivery
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_geoip", Title: "IP geolocation database", Group: g,
		Permissions: []string{permClusterRead}, ReadOnly: true,
		Description: "Show the IP geolocation database global zones route by (DB-IP City Lite, " + apiv1.GeoIPAttribution + "): " +
			"state (ok, missing, stale, disabled, not_needed: no global zone), version, size, SHA-256, source URL, build, download and " +
			"last check times, the last error, age in days and the next check. Settings: geoip.enabled, geoip.url_template, " +
			"geoip.refresh_interval (eridian_settings_get)."},
		func(ctx context.Context, c *mcpserver.Call, _ GeoIPIn) (apiv1.GeoIPStatus, error) {
			var s apiv1.GeoIPStatus
			err := get(ctx, c, "/api/v1/geoip", nil, &s)
			return s, err
		})
	mcpserver.Register(r, mcpserver.ToolSpec{Name: "eridian_geoip_refresh", Title: "Refresh the IP geolocation database", Group: g,
		Permissions: []string{permClusterEdit}, Destructive: true,
		Description: "Ask the controller to download the IP geolocation database now (in the background; the last good copy stays in " +
			"use until the new one verifies). Refused while geoip.enabled is off or no global zone exists. Returns the status before " +
			"the download; poll eridian_geoip for the outcome."},
		func(ctx context.Context, c *mcpserver.Call, _ GeoIPIn) (apiv1.GeoIPStatus, error) {
			var s apiv1.GeoIPStatus
			err := post(ctx, c, "/api/v1/geoip/refresh", 0, apiv1.GeoIPRefresh{Schema: apiv1.SchemaGeoIPRefresh}, &s)
			return s, err
		})
}

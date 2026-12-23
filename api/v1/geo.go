package v1

import (
	"encoding/hex"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"time"
)

// Global zones and nearest-site routing (contract v44).
//
// A zone route has a scope: "site" (the default, card 13: one site, its
// lookups, one fallback site) or "global". A global zone has no single
// site: it serves every site with an eligible edge for the service
// (SiteIDs restricts the set), and its lookups may be in any site. A
// lookup answering a global zone locates the client by IP address in an
// IP geolocation database (DB-IP "IP to City Lite", MMDB), ranks the
// candidate sites by great-circle distance from the client to each site's
// latitude/longitude and redirects to an edge of the nearest site that
// has an eligible edge, using the route's strategy inside that site. A
// client without a known location (private address, not in the database,
// no database) is routed from the lookup's own site: that site first,
// then the others nearest to it.
//
// The controller downloads the database (cluster settings geoip.*) and
// keeps it as a content-addressed file; lookups of global zones get only
// its digest in their snapshot (ClusterSnapshot.geoip) and fetch the file
// from the controller's node listener (GET /node/v1/geoip/{sha256}).

// ZoneScope is the kind of a zone route.
type ZoneScope string

const (
	// ZoneScopeSite routes in one site with an optional fallback site
	// (card 13). An empty scope (records before v44) means site.
	ZoneScopeSite ZoneScope = "site"
	// ZoneScopeGlobal routes to the nearest site with an eligible edge.
	ZoneScopeGlobal ZoneScope = "global"
)

// Valid reports whether s is empty (site) or a known scope.
func (s ZoneScope) Valid() bool { return s == "" || s == ZoneScopeSite || s == ZoneScopeGlobal }

// MaxZoneSites bounds ZoneRoute.site_ids and NodeRoute.sites.
const MaxZoneSites = 256

// GeoIPAttribution must accompany any use of the DB-IP Lite database
// (CC BY 4.0): docs, console and the status endpoint carry it.
const GeoIPAttribution = "IP geolocation by DB-IP (https://db-ip.com), CC BY 4.0"

// GeoIP limits and defaults.
const (
	// MaxGeoIPBytes bounds the uncompressed database (DB-IP City Lite is
	// about 130 MB in 2026).
	MaxGeoIPBytes = 1 << 30
	// GeoIPStaleAfter is the age after which the database counts as
	// stale (alert geoip_stale).
	GeoIPStaleAfter = 60 * 24 * time.Hour
	// DefaultGeoIPURLTemplate is the DB-IP City Lite download; {year} and
	// {month} are replaced (UTC, zero-padded month).
	DefaultGeoIPURLTemplate = "https://download.db-ip.com/free/dbip-city-lite-{year}-{month}.mmdb.gz"
)

// GeoIPURL expands a URL template for t (UTC year and month).
func GeoIPURL(template string, t time.Time) string {
	t = t.UTC()
	r := strings.NewReplacer("{year}", fmt.Sprintf("%04d", t.Year()), "{month}", fmt.Sprintf("%02d", int(t.Month())))
	return r.Replace(template)
}

// RouteSite is a site a global route ranks (NodeRoute.sites): its name
// for the X-Eridian-Site header and its location (nil: unknown, ranked
// after every located site).
type RouteSite struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
}

// Located reports whether the site has coordinates.
func (s RouteSite) Located() bool { return s.Latitude != nil && s.Longitude != nil }

func validCoord(lat, lon float64) bool {
	return !math.IsNaN(lat) && !math.IsNaN(lon) && lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

// DistanceKM is the great-circle (haversine) distance between two points
// in kilometres.
func DistanceKM(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371.0088 // mean Earth radius
	rad := math.Pi / 180
	dLat, dLon := (lat2-lat1)*rad, (lon2-lon1)*rad
	a := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * r * math.Asin(math.Min(1, math.Sqrt(a)))
}

// GeoSource says where a client location came from.
type GeoSource string

const (
	GeoSourceIP      GeoSource = "ip"      // the geolocation database
	GeoSourceRequest GeoSource = "request" // a route test's client_location
)

// GeoLocation is a client location (RouteTrace.client_location).
type GeoLocation struct {
	Source GeoSource `json:"source"`
	// IP is the address located (source ip).
	IP        string  `json:"ip,omitempty"`
	Country   string  `json:"country,omitempty"` // ISO 3166-1 alpha-2
	City      string  `json:"city,omitempty"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// GeoReason explains how a lookup ordered a global zone's sites.
type GeoReason string

const (
	// GeoNearestClient: sites by distance from the client's location.
	GeoNearestClient GeoReason = "nearest_to_client"
	// GeoLookupSite: no client location (GeoTrace.detail says why): the
	// lookup's own site first, then the sites nearest to it.
	GeoLookupSite GeoReason = "lookup_site"
)

// RouteSiteDistance is one ranked site of a global zone decision.
type RouteSiteDistance struct {
	SiteID string `json:"site_id"`
	Name   string `json:"name,omitempty"`
	// DistanceKM from the client (or the lookup's site); -1: the site or
	// the origin has no location.
	DistanceKM float64 `json:"distance_km"`
	// Selected: the site whose edge the client is sent to.
	Selected bool `json:"selected,omitempty"`
}

// GeoTrace is a lookup's account of a global zone decision
// (RouteTrace.geo).
type GeoTrace struct {
	Reason GeoReason `json:"reason"`
	// Detail says why no client location was used (private address, not
	// in the database, no database).
	Detail string `json:"detail,omitempty"`
	// ClientLocation is the client's location when known.
	ClientLocation *GeoLocation `json:"client_location,omitempty"`
	// Sites are the candidate sites in the order tried.
	Sites []RouteSiteDistance `json:"sites"`
	// SelectedSiteID is the site of the selected edge ("" when none).
	SelectedSiteID string `json:"selected_site_id,omitempty"`
	// Database is the geolocation database version the lookup used.
	Database string `json:"database,omitempty"`
}

// SiteHeader names the site of the selected edge on a global zone's
// redirect.
const SiteHeader = "X-Eridian-Site"

// ClientLocation is a route test's stand-in client position (contract
// v44): the lookup ranks a global zone's sites from it instead of the
// request's address.
type ClientLocation struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

func (c *ClientLocation) validate() error {
	if c != nil && !validCoord(c.Latitude, c.Longitude) {
		return NewError(CodeInvalidArgument, "latitude must be -90..90 and longitude -180..180").WithField("client_location")
	}
	return nil
}

// validateClientIP checks a route test's client_ip.
func validateClientIP(s string) error {
	if s == "" {
		return nil
	}
	if _, err := netip.ParseAddr(s); err != nil {
		return NewError(CodeInvalidArgument, "client_ip must be an IPv4 or IPv6 address").WithField("client_ip")
	}
	return nil
}

// NodeGeoIP names the geolocation database a lookup of a global zone
// uses (ClusterSnapshot.geoip): the lookup fetches the file once from
// GET /node/v1/geoip/{sha256} on the controller's node listener and
// verifies its digest. Never the file itself: snapshots stay small.
type NodeGeoIP struct {
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Version string `json:"version,omitempty"` // e.g. "2026-12"
}

// Validate checks NodeGeoIP invariants.
func (g *NodeGeoIP) Validate() error {
	if !ValidSHA256Hex(g.SHA256) {
		return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField("geoip.sha256")
	}
	if g.Size <= 0 || g.Size > MaxGeoIPBytes {
		return Errorf(CodeInvalidArgument, "size must be 1..%d bytes", MaxGeoIPBytes).WithField("geoip.size")
	}
	if !validText(g.Version, 64) {
		return NewError(CodeInvalidArgument, "version too long or not printable").WithField("geoip.version")
	}
	return nil
}

// ValidSHA256Hex reports whether s is a lowercase hex SHA-256 digest.
func ValidSHA256Hex(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// GeoIP status (GET /api/v1/geoip, POST /api/v1/geoip/refresh).
const (
	SchemaGeoIPStatus  = "eridian.geoip_status/v1"
	SchemaGeoIPRefresh = "eridian.geoip_refresh/v1"
)

// ResourceGeoIP holds the controller's current database record
// (GeoIPRecord, ID GeoIPRecordID).
const (
	ResourceGeoIP ResourceKind = "geoip"
	GeoIPRecordID              = "current"
)

// GeoIPState summarizes the database's health.
type GeoIPState string

const (
	GeoIPOK        GeoIPState = "ok"
	GeoIPDisabled  GeoIPState = "disabled"   // geoip.enabled is off
	GeoIPNotNeeded GeoIPState = "not_needed" // no global zone or country rules: nothing downloaded
	GeoIPMissing   GeoIPState = "missing"    // needed, none downloaded yet
	GeoIPStale     GeoIPState = "stale"      // older than GeoIPStaleAfter
)

// GeoIPRecord is the stored state of the controller's database
// (resource geoip/current).
type GeoIPRecord struct {
	SHA256  string `json:"sha256,omitempty"`
	Size    int64  `json:"size,omitempty"`
	Version string `json:"version,omitempty"`
	// SourceURL is where the current file was downloaded from.
	SourceURL string `json:"source_url,omitempty"`
	// BuiltAt is the database's own build time (MMDB build_epoch).
	BuiltAt      *time.Time `json:"built_at,omitempty"`
	DownloadedAt *time.Time `json:"downloaded_at,omitempty"`
	// CheckedAt is the last refresh attempt; Error its failure ("": ok).
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// GeoIPStatus is GET /api/v1/geoip (eridian.geoip_status/v1).
type GeoIPStatus struct {
	Schema string     `json:"schema"`
	State  GeoIPState `json:"state"`
	// Enabled is geoip.enabled; Needed: some global zone, or service or
	// draft with country rules, exists.
	Enabled bool `json:"enabled"`
	Needed  bool `json:"needed"`
	GeoIPRecord
	// AgeDays is the database's age (build time, else download time).
	AgeDays int `json:"age_days,omitempty"`
	// NextCheck is when the controller refreshes next.
	NextCheck *time.Time `json:"next_check,omitempty"`
	// Attribution is GeoIPAttribution (show it wherever locations are).
	Attribution string `json:"attribution"`
}

// GeoIPRefresh asks for a refresh now (eridian.geoip_refresh/v1).
type GeoIPRefresh struct {
	Schema string `json:"schema"`
}

// Alert kinds raised for the geolocation database (ops inbox, contract
// v44): the alerts' condition; their source is AlertSourceGeoIP and their
// key the kind. Raised only while geoip.enabled is on and a global zone or country rule
// exists.
const (
	AlertGeoIPMissing = "geoip_missing" // no database downloaded
	AlertGeoIPStale   = "geoip_stale"   // older than GeoIPStaleAfter
)

// AlertSourceGeoIP is the Alert.Source of geolocation database alerts.
const AlertSourceGeoIP = "geoip"

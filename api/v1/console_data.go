package v1

import (
	"strings"
	"time"
)

// Console data (v25 redesign, docs/console-data-contract.md): live rates,
// latency incidents, bulk configuration retry and site locations. Every
// field is additive and optional; unknown data is omitted, never zero.

// Console data schema identifiers.
const (
	SchemaServiceRates       = "eridian.service_rates/v1"        // GET /api/v1/telemetry/services
	SchemaShareRates         = "eridian.share_rates/v1"          // GET /api/v1/telemetry/shares
	SchemaCDNEventPage       = "eridian.cdn_event_page/v1"       // GET /api/v1/telemetry/events
	SchemaConfigRetryRequest = "eridian.config_retry_request/v1" // POST /api/v1/config/retry-reachable
	SchemaConfigRetryResult  = "eridian.config_retry_result/v1"
)

// RateWindow is the span live rates (rps, egress_bps, transfer_bps) are
// averaged over: the last five complete minutes.
const RateWindow = 5 * time.Minute

// ServiceRate is one service's request rate and egress over WindowSeconds.
type ServiceRate struct {
	ServiceID     string  `json:"service_id"`
	RPS           float64 `json:"rps"`
	EgressBps     float64 `json:"egress_bps"` // response bytes per second
	WindowSeconds int     `json:"window_seconds"`
}

// ServiceRates lists services with reported usage in the window
// (eridian.service_rates/v1), in service ID order.
type ServiceRates struct {
	Schema        string        `json:"schema"`
	WindowSeconds int           `json:"window_seconds"`
	Items         []ServiceRate `json:"items"`
	// CacheSync are the edges' cache sync counters (v42) over the last
	// hour; omitted when no edge reported cache activity.
	CacheSync *CacheSyncSummary `json:"cache_sync,omitempty"`
}

// CacheSyncWindow is the span CacheSyncSummary sums over.
const CacheSyncWindow = time.Hour

// CacheSyncSummary lists, per edge, the cache sync counters summed over
// WindowSeconds, in node ID order. Edges count cache sync over all the
// services they serve (CacheCounters), not per service: a service's
// figures are the sum over its edges, exact when those edges sync no other
// service.
type CacheSyncSummary struct {
	WindowSeconds int             `json:"window_seconds"`
	Nodes         []CacheSyncNode `json:"nodes"`
}

// CacheSyncNode is one edge's cache sync activity: fills it announced to
// peers, entries it stored from peers, announcements and pulls it lost,
// and its cache hits (hits + stale + revalidated) with the part served
// from entries a peer filled.
type CacheSyncNode struct {
	NodeID           string `json:"node_id"`
	CacheSyncOut     uint64 `json:"cache_sync_out"`
	CacheSyncIn      uint64 `json:"cache_sync_in"`
	CacheSyncDropped uint64 `json:"cache_sync_dropped"`
	PeerHits         uint64 `json:"peer_hits"`
	CacheHits        uint64 `json:"cache_hits"`
	// Cache to share (v43; omitted while zero): fills written to a share,
	// hits served from share copies (part of cache_hits), writes lost and
	// files evicted over share.max_total_bytes.
	CacheShareWritten uint64 `json:"cache_share_written,omitempty"`
	CacheShareHits    uint64 `json:"cache_share_hits,omitempty"`
	CacheShareDropped uint64 `json:"cache_share_dropped,omitempty"`
	CacheShareEvicted uint64 `json:"cache_share_evicted,omitempty"`
}

// ServicePage is GET /api/v1/services: the page plus live rates of the
// listed services that reported usage, and the latest rollout of those
// that have one.
type ServicePage struct {
	Page[Service]
	Rates map[string]ServiceRate `json:"rates,omitempty"`
	// Rollouts maps a listed service's ID to the ID of its latest rollout.
	// Always an object: a listed service missing from it was never rolled
	// out, so GET /api/v1/services/{id}/rollout would answer 404 and a
	// client can skip the request. Controllers before this field send
	// none (unknown: ask per service).
	Rollouts map[string]string `json:"rollouts"`
}

// ShareRate is one share's receive rate over WindowSeconds.
type ShareRate struct {
	ShareID       string  `json:"share_id"`
	TransferBps   float64 `json:"transfer_bps"` // bytes received per second by members
	WindowSeconds int     `json:"window_seconds"`
}

// ShareRates lists shares whose members reported transfer counters
// (eridian.share_rates/v1), in share ID order.
type ShareRates struct {
	Schema        string      `json:"schema"`
	WindowSeconds int         `json:"window_seconds"`
	Items         []ShareRate `json:"items"`
}

// ShareStat is a share list row's live figures.
type ShareStat struct {
	TransferBps *float64 `json:"transfer_bps,omitempty"`
	Conflicts   int      `json:"conflicts"`
	// StalledMembers are active members with pending replication work and
	// no bytes received for the share for longer than RateWindow; nil when
	// unknown.
	StalledMembers *int `json:"stalled_members,omitempty"`
}

// SharePage is GET /api/v1/shares: the page, per-share stats of the listed
// shares, and fleet-wide open conflicts and stalled transfers over every
// share.
type SharePage struct {
	Page[Share]
	Stats               map[string]ShareStat `json:"stats,omitempty"`
	Conflicts           *int                 `json:"conflicts,omitempty"`
	SharesWithConflicts *int                 `json:"shares_with_conflicts,omitempty"`
	StalledTransfers    *int                 `json:"stalled_transfers,omitempty"`
}

// CDN event kinds and severities.
const (
	CDNLatencyOpen     = "latency.open"
	CDNLatencyEscalate = "latency.escalate"
	CDNLatencyRecover  = "latency.recover"

	CDNSeverityInfo     = "info"
	CDNSeverityWarning  = "warning"
	CDNSeverityCritical = "critical"
)

// CDNEvent is one latency incident transition of a site.
type CDNEvent struct {
	ID           string    `json:"id"`
	At           time.Time `json:"at"`
	SiteID       string    `json:"site_id"`
	Kind         string    `json:"kind"`
	Severity     string    `json:"severity"`
	LatencyMs    float64   `json:"latency_ms"`
	LatencyP95Ms *float64  `json:"latency_p95_ms,omitempty"`
	ThresholdMs  float64   `json:"threshold_ms"`
	Requests     uint64    `json:"requests"`
}

// CDNEventPage lists CDN events newest first (eridian.cdn_event_page/v1).
type CDNEventPage struct {
	Schema     string     `json:"schema"`
	Items      []CDNEvent `json:"items"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

// ConfigRetryRequest asks out-of-sync reachable nodes to fetch their
// configuration now (eridian.config_retry_request/v1). Empty NodeIDs:
// every node.
type ConfigRetryRequest struct {
	Schema  string   `json:"schema"`
	NodeIDs []string `json:"node_ids,omitempty"`
}

// MaxConfigRetryNodes bounds ConfigRetryRequest.NodeIDs.
const MaxConfigRetryNodes = 1000

// Validate checks ConfigRetryRequest invariants.
func (r *ConfigRetryRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaConfigRetryRequest); err != nil {
		return err
	}
	if len(r.NodeIDs) > MaxConfigRetryNodes {
		return Errorf(CodeInvalidArgument, "at most %d node_ids", MaxConfigRetryNodes).WithField("node_ids")
	}
	for _, id := range r.NodeIDs {
		if err := ValidateID(id, PrefixNode); err != nil {
			return err.(*Error).WithField("node_ids")
		}
	}
	return nil
}

// ConfigRetrySkip is a node a retry left alone and why: offline, stale,
// unknown (never connected) or in_sync.
type ConfigRetrySkip struct {
	NodeID string `json:"node_id"`
	Reason string `json:"reason"`
}

// ConfigRetryResult answers a ConfigRetryRequest
// (eridian.config_retry_result/v1).
type ConfigRetryResult struct {
	Schema   string            `json:"schema"`
	Revision uint64            `json:"revision"`
	Retried  []string          `json:"retried"`
	Skipped  []ConfigRetrySkip `json:"skipped"`
}

// EnrollmentDirection records how a node joined.
type EnrollmentDirection string

const (
	EnrollIncoming EnrollmentDirection = "incoming" // node enrolled with an invitation (server -> Eridian)
	EnrollOutgoing EnrollmentDirection = "outgoing" // controller enrolled it via a remote target (Eridian -> server)
	EnrollCloud    EnrollmentDirection = "cloud"    // provisioned by a cloud provision
)

// Valid reports whether d is a known direction.
func (d EnrollmentDirection) Valid() bool {
	return d == EnrollIncoming || d == EnrollOutgoing || d == EnrollCloud
}

// SiteLocation is a site's city and coordinates.
type SiteLocation struct {
	City      string
	Latitude  float64
	Longitude float64
}

// siteLocations are common IATA airport codes plus IATA metropolitan
// (city) codes such as LON, NYC, TYO and PAR. City codes use the city
// centre, airport codes the airport.
var siteLocations = map[string]SiteLocation{
	// Metropolitan area codes.
	"LON": {"London", 51.51, -0.13}, "NYC": {"New York", 40.71, -74.01}, "TYO": {"Tokyo", 35.68, 139.69},
	"PAR": {"Paris", 48.86, 2.35}, "SAO": {"São Paulo", -23.55, -46.63}, "RIO": {"Rio de Janeiro", -22.91, -43.17},
	"MIL": {"Milan", 45.46, 9.19}, "ROM": {"Rome", 41.90, 12.50}, "BER": {"Berlin", 52.52, 13.40},
	"MOW": {"Moscow", 55.76, 37.62}, "STO": {"Stockholm", 59.33, 18.07}, "CHI": {"Chicago", 41.88, -87.63},
	"WAS": {"Washington", 38.91, -77.04}, "YTO": {"Toronto", 43.65, -79.38}, "YMQ": {"Montreal", 45.50, -73.57},
	"BUE": {"Buenos Aires", -34.60, -58.38}, "SEL": {"Seoul", 37.57, 126.98}, "OSA": {"Osaka", 34.69, 135.50},
	"BJS": {"Beijing", 39.90, 116.41}, "SHA": {"Shanghai", 31.23, 121.47}, "JKT": {"Jakarta", -6.21, 106.85},
	"BUH": {"Bucharest", 44.43, 26.10}, "REK": {"Reykjavik", 64.15, -21.94}, "DTT": {"Detroit", 42.33, -83.05},
	// Airport codes.
	"HND": {"Tokyo", 35.55, 139.78}, "KIX": {"Osaka", 34.43, 135.24}, "MUC": {"Munich", 48.35, 11.79},
	"KUL": {"Kuala Lumpur", 2.75, 101.71}, "MNL": {"Manila", 14.51, 121.02}, "NBO": {"Nairobi", -1.32, 36.93},
	"CAI": {"Cairo", 30.12, 31.41}, "LAS": {"Las Vegas", 36.08, -115.15}, "SAN": {"San Diego", 32.73, -117.19},
	"MSP": {"Minneapolis", 44.88, -93.22}, "CPT": {"Cape Town", -33.97, 18.60}, "BLR": {"Bengaluru", 13.20, 77.71},
	"MAA": {"Chennai", 12.99, 80.17}, "ATH": {"Athens", 37.94, 23.94}, "YYC": {"Calgary", 51.13, -114.01},
	"LGW": {"London", 51.15, -0.18}, "ORY": {"Paris", 48.73, 2.36}, "GIG": {"Rio de Janeiro", -22.81, -43.25},
	"AMS": {"Amsterdam", 52.31, 4.76}, "ARN": {"Stockholm", 59.65, 17.92}, "ATL": {"Atlanta", 33.64, -84.43},
	"AKL": {"Auckland", -37.01, 174.79}, "BCN": {"Barcelona", 41.30, 2.08}, "BKK": {"Bangkok", 13.69, 100.75},
	"BOM": {"Mumbai", 19.09, 72.87}, "BOS": {"Boston", 42.36, -71.01}, "BRU": {"Brussels", 50.90, 4.48},
	"CDG": {"Paris", 49.01, 2.55}, "CPH": {"Copenhagen", 55.62, 12.65}, "DEN": {"Denver", 39.86, -104.67},
	"DFW": {"Dallas", 32.90, -97.04}, "DEL": {"Delhi", 28.56, 77.10}, "DUB": {"Dublin", 53.42, -6.27},
	"DXB": {"Dubai", 25.25, 55.36}, "EWR": {"Newark", 40.69, -74.17}, "FRA": {"Frankfurt", 50.03, 8.57},
	"GRU": {"São Paulo", -23.43, -46.47}, "HEL": {"Helsinki", 60.32, 24.96}, "HKG": {"Hong Kong", 22.31, 113.92},
	"IAD": {"Washington", 38.95, -77.46}, "ICN": {"Seoul", 37.46, 126.44}, "IST": {"Istanbul", 41.26, 28.74},
	"JFK": {"New York", 40.64, -73.78}, "JNB": {"Johannesburg", -26.14, 28.25}, "LAX": {"Los Angeles", 33.94, -118.41},
	"LHR": {"London", 51.47, -0.45}, "LIS": {"Lisbon", 38.77, -9.13}, "MAD": {"Madrid", 40.49, -3.57},
	"MEL": {"Melbourne", -37.67, 144.84}, "MEX": {"Mexico City", 19.44, -99.07}, "MIA": {"Miami", 25.79, -80.29},
	"MXP": {"Milan", 45.63, 8.72}, "NRT": {"Tokyo", 35.77, 140.39}, "ORD": {"Chicago", 41.97, -87.91},
	"OSL": {"Oslo", 60.19, 11.10}, "PDX": {"Portland", 45.59, -122.60}, "PHX": {"Phoenix", 33.44, -112.01},
	"PRG": {"Prague", 50.10, 14.26}, "SCL": {"Santiago", -33.39, -70.79}, "SEA": {"Seattle", 47.45, -122.31},
	"SFO": {"San Francisco", 37.62, -122.38}, "SIN": {"Singapore", 1.36, 103.99}, "SJC": {"San Jose", 37.36, -121.93},
	"SYD": {"Sydney", -33.95, 151.18}, "TLV": {"Tel Aviv", 32.01, 34.89}, "TPE": {"Taipei", 25.08, 121.23},
	"VIE": {"Vienna", 48.11, 16.57}, "WAW": {"Warsaw", 52.17, 20.97}, "YUL": {"Montreal", 45.47, -73.74},
	"YVR": {"Vancouver", 49.19, -123.18}, "YYZ": {"Toronto", 43.68, -79.63}, "ZRH": {"Zurich", 47.46, 8.55},
}

// LookupSiteLocation returns the built-in location of a site name that is,
// or starts with, a known three-letter code followed by a non-letter
// ("SFO", "sfo-1", "FRA edge"). ok is false otherwise.
func LookupSiteLocation(name string) (SiteLocation, bool) {
	n := strings.TrimSpace(name)
	if len(n) < 3 {
		return SiteLocation{}, false
	}
	if len(n) > 3 {
		if c := n[3]; (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return SiteLocation{}, false
		}
	}
	loc, ok := siteLocations[strings.ToUpper(n[:3])]
	return loc, ok
}

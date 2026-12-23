package routing

import (
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
)

// Global zones (contract v44): a lookup answering a global route ranks
// the route's sites by great-circle distance from the client, located by
// IP address in the geolocation database (GeoLocator), and tries them in
// that order with the usual eligibility rules (chooseFor). Without a
// client location the lookup's own site comes first, then the sites
// nearest to it.

// Report is the lookup object of heartbeats (contract v47).
func (l *Lookup) Report() *apiv1.LookupReport {
	return &apiv1.LookupReport{Features: []apiv1.EdgeFeature{apiv1.LookupEdgeDecides}}
}

// GeoLocator locates client addresses (geoip.Node on lookups).
type GeoLocator interface {
	// Locate returns addr's location; ok false with why (no database, not
	// in the database).
	Locate(addr netip.Addr) (loc apiv1.GeoLocation, ok bool, why string)
	// Version is the loaded database's version ("" when none).
	Version() string
}

// geoClaims are a route test's stand-in client (contract v44): an
// address to locate, or coordinates.
type geoClaims struct {
	IP  string   `json:"ip,omitempty"`
	Lat *float64 `json:"lat,omitempty"`
	Lon *float64 `json:"lon,omitempty"`
}

// clientAddr is the address a request's client is classified and located
// by: a traced request's stand-in IP, else the connection's address.
func (tr *traceRec) clientAddr(r *http.Request) string {
	if tr != nil && tr.geo != nil && tr.geo.IP != "" {
		return tr.geo.IP
	}
	return r.RemoteAddr
}

// siteOrder ranks the sites of global route rt for the request's client;
// self is the lookup's own site (nil: none). The trace says why.
func (l *Lookup) siteOrder(rt *lroute, self *apiv1.Site, r *http.Request, tr *traceRec) ([]string, *apiv1.GeoTrace) {
	g := &apiv1.GeoTrace{Sites: []apiv1.RouteSiteDistance{}}
	if l.Geo != nil {
		g.Database = l.Geo.Version()
	}
	var (
		loc  *apiv1.GeoLocation
		why  string
		addr = tr.clientAddr(r)
	)
	switch {
	case tr != nil && tr.geo != nil && tr.geo.Lat != nil && tr.geo.Lon != nil:
		loc = &apiv1.GeoLocation{Source: apiv1.GeoSourceRequest, Latitude: *tr.geo.Lat, Longitude: *tr.geo.Lon}
	default:
		host := addr
		if h, _, err := net.SplitHostPort(addr); err == nil {
			host = h
		}
		ip, err := netip.ParseAddr(host)
		switch {
		case err != nil:
			why = "the client address is not an IP address"
		case apiv1.InternalClient(host):
			why = "the client is on a private network"
		case l.Geo == nil:
			why = "this lookup has no IP geolocation database"
		default:
			got, ok, reason := l.Geo.Locate(ip.Unmap())
			if ok {
				loc = &got
			} else {
				why = reason
			}
		}
	}
	type ranked struct {
		site apiv1.RouteSite
		dist float64
	}
	sites := make([]ranked, 0, len(rt.r.Sites))
	var originLat, originLon float64
	hasOrigin := false
	if loc != nil {
		g.Reason, g.ClientLocation = apiv1.GeoNearestClient, loc
		originLat, originLon, hasOrigin = loc.Latitude, loc.Longitude, true
	} else {
		g.Reason, g.Detail = apiv1.GeoLookupSite, why
		if self != nil {
			if s := self.WithLocation(); s.Latitude != nil && s.Longitude != nil {
				originLat, originLon, hasOrigin = *s.Latitude, *s.Longitude, true
			}
		}
	}
	for _, s := range rt.r.Sites {
		d := -1.0
		if hasOrigin && s.Located() {
			d = apiv1.DistanceKM(originLat, originLon, *s.Latitude, *s.Longitude)
		}
		sites = append(sites, ranked{s, d})
	}
	selfID := ""
	if loc == nil && self != nil {
		selfID = self.ID
	}
	slices.SortStableFunc(sites, func(a, b ranked) int {
		// The lookup's own site first when the client is not located.
		if (a.site.ID == selfID) != (b.site.ID == selfID) {
			if a.site.ID == selfID {
				return -1
			}
			return 1
		}
		// Located sites by distance, unknown distances last.
		switch {
		case a.dist >= 0 && b.dist < 0:
			return -1
		case a.dist < 0 && b.dist >= 0:
			return 1
		case a.dist < b.dist:
			return -1
		case a.dist > b.dist:
			return 1
		}
		return strings.Compare(a.site.ID, b.site.ID)
	})
	order := make([]string, 0, len(sites))
	for _, s := range sites {
		order = append(order, s.site.ID)
		d := s.dist
		if d >= 0 {
			d = float64(int64(d*10+0.5)) / 10
		}
		g.Sites = append(g.Sites, apiv1.RouteSiteDistance{SiteID: s.site.ID, Name: s.site.Name, DistanceKM: d})
	}
	return order, g
}

// siteName is the name of site id in global route rt ("" when unknown).
func siteName(rt *lroute, id string) string {
	for _, s := range rt.r.Sites {
		if s.ID == id {
			return s.Name
		}
	}
	return ""
}

// noteGeo counts a global zone decision by selected site (untraced
// requests only).
func (l *Lookup) noteGeo(site string) {
	l.mu.Lock()
	if l.geoCount == nil {
		l.geoCount = map[string]uint64{}
	}
	l.geoCount[site]++
	l.mu.Unlock()
}

// GeoDecisions returns how many global zone requests were sent to each
// site since the lookup started (site ID -> count).
func (l *Lookup) GeoDecisions() map[string]uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]uint64, len(l.geoCount))
	for k, v := range l.geoCount {
		out[k] = v
	}
	return out
}

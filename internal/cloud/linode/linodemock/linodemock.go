// Package linodemock is an in-process stand-in for the parts of the
// Akamai Linode API v4 the Linode adapter calls: profile and grants
// (with the X-OAuth-Scopes header), regions with capabilities and plan
// availability, types with region prices, images, Linodes (create with
// metadata user data, root password and firewall rules checked as the API
// reference documents them, both interface generations), Cloud Firewalls
// with rules and devices, X-Filter and paging. It injects failures
// (status + reason, Retry-After), lost answers (the action is done, the
// answer is a 502), sold-out plans, an account limit, a restricted user,
// slow creates for concurrency tests, and firewalls the API "forgets" to
// attach. Nothing reaches Akamai.
//
// It is shared by the adapter's tests and the browser fixture
// (tools/cloudfixture -mock-apis, card B7). It must never be imported by
// the shipped binary and it must not import the adapter.
package linodemock

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FixtureToken is the token the mock accepts by default (64 hex digits,
// a fixture value, never a real token).
const FixtureToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// Documented API facts the mock enforces. The adapter's tests assert they
// match the adapter's own.
const (
	MaxUserData      = 65535 // metadata.user_data, base64 text
	MaxRules         = 25    // inbound + outbound rules per firewall
	MaxRuleAddresses = 255   // ipv4 + ipv6 per rule
	MaxPageSize      = 500
)

var (
	linodeLabelRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{1,62}[A-Za-z0-9]$`)
	firewallLabelRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._-]{2,31}$`)
	runsRe          = regexp.MustCompile(`--|__|\.\.`)
)

// ValidLinodeLabel follows the Linode label rules (3-64, alphanumeric
// ends, no --, __, ..).
func ValidLinodeLabel(s string) bool { return linodeLabelRe.MatchString(s) && !runsRe.MatchString(s) }

// ValidFirewallLabel follows the firewall label rules (3-32, starts with a
// letter, no --, __, ..).
func ValidFirewallLabel(s string) bool {
	return firewallLabelRe.MatchString(s) && !runsRe.MatchString(s)
}

// Region is a Linode region.
type Region struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Country      string   `json:"country"`
	Capabilities []string `json:"capabilities"`
	Status       string   `json:"status"`
	SiteType     string   `json:"site_type"`
}

// Price is a type price (USD).
type Price struct {
	Hourly  float64 `json:"hourly"`
	Monthly float64 `json:"monthly"`
}

// RegionPrice overrides Price in one region.
type RegionPrice struct {
	ID      string  `json:"id"`
	Hourly  float64 `json:"hourly"`
	Monthly float64 `json:"monthly"`
}

// Type is a Linode type (memory and disk MB, transfer GB).
type Type struct {
	ID                 string        `json:"id"`
	Label              string        `json:"label"`
	Class              string        `json:"class"`
	Price              Price         `json:"price"`
	RegionPrices       []RegionPrice `json:"region_prices"`
	Memory             int           `json:"memory"`
	Disk               int           `json:"disk"`
	Transfer           int           `json:"transfer"`
	VCPUs              int           `json:"vcpus"`
	GPUs               int           `json:"gpus"`
	AcceleratedDevices int           `json:"accelerated_devices"`
	Successor          *string       `json:"successor"`
}

// ImageRegion is one region of a private image.
type ImageRegion struct {
	Region string `json:"region"`
	Status string `json:"status"`
}

// Image is a public or private image.
type Image struct {
	ID           string        `json:"id"`
	Label        string        `json:"label"`
	Vendor       *string       `json:"vendor"`
	Status       string        `json:"status"`
	Deprecated   bool          `json:"deprecated"`
	IsPublic     bool          `json:"is_public"`
	IsShared     bool          `json:"is_shared"`
	Capabilities []string      `json:"capabilities"`
	Tags         []string      `json:"tags"`
	Regions      []ImageRegion `json:"regions"`
}

// Linode is a server.
type Linode struct {
	ID                  int      `json:"id"`
	Label               string   `json:"label"`
	Region              string   `json:"region"`
	Type                string   `json:"type"`
	Image               string   `json:"image"`
	Status              string   `json:"status"`
	IPv4                []string `json:"ipv4"`
	IPv6                string   `json:"ipv6"`
	Tags                []string `json:"tags"`
	InterfaceGeneration string   `json:"interface_generation"`
	HasUserData         bool     `json:"has_user_data"`
	// Not returned by the API.
	UserData   string `json:"-"` // decoded first-boot data
	RootPass   string `json:"-"`
	FirewallID int    `json:"-"` // firewall named in the create request
	Deleted    bool   `json:"-"`
	gets       int
}

// Addresses of a rule.
type Addresses struct {
	IPv4 []string `json:"ipv4,omitempty"`
	IPv6 []string `json:"ipv6,omitempty"`
}

// Rule is a firewall rule.
type Rule struct {
	Label       string    `json:"label"`
	Action      string    `json:"action"`
	Protocol    string    `json:"protocol"`
	Ports       string    `json:"ports,omitempty"`
	Addresses   Addresses `json:"addresses"`
	Description string    `json:"description,omitempty"`
}

// Rules are a firewall's rules.
type Rules struct {
	InboundPolicy  string `json:"inbound_policy"`
	OutboundPolicy string `json:"outbound_policy"`
	Inbound        []Rule `json:"inbound"`
	Outbound       []Rule `json:"outbound"`
}

// Firewall is a Cloud Firewall.
type Firewall struct {
	ID      int      `json:"id"`
	Label   string   `json:"label"`
	Status  string   `json:"status"`
	Tags    []string `json:"tags"`
	Rules   Rules    `json:"rules"`
	Devices []int    `json:"-"` // Linode IDs
	Deleted bool     `json:"-"`
}

// Fail is an injected failure.
type Fail struct {
	Status     int
	Reason     string
	RetryAfter string
}

// Server is the mock. Lock Mu to change fields while serving.
type Server struct {
	Mu sync.Mutex
	// Token is the accepted token; Scopes the X-OAuth-Scopes answer ("*"
	// = all); NoScopesHeader leaves the header out.
	Token          string
	Scopes         string
	NoScopesHeader bool
	Username       string
	// Restricted users need Grants (global: add_linodes, add_firewalls);
	// GrantsFail makes GET /profile/grants fail.
	Restricted bool
	Grants     map[string]bool
	GrantsFail bool

	Regions []Region
	Types   []Type
	Images  []Image
	// SoldOut["region/plan"] marks a plan unavailable.
	SoldOut map[string]bool
	// Generation is the account's interfaces_for_new_linodes:
	// "legacy_config_only" (default), "linode_only" or "both".
	Generation string
	// LinodeLimit refuses creates beyond that many Linodes (0: none).
	LinodeLimit int
	// UniqueLabels refuses a second Linode with the same label (the
	// behaviour is not documented; tests choose).
	UniqueLabels bool
	// ReservedIPs marks Linodes whose public IPv4 is a reserved IP.
	ReservedIPs map[int]bool
	// DropFirewall makes creates ignore the firewall (the attach check).
	DropFirewall bool

	Linodes   map[int]*Linode
	Firewalls map[int]*Firewall
	// Fail and Lose by action (see the handlers' action names).
	Fail map[string][]Fail
	Lose map[string]int
	// CreateDelay holds a create (lock released) before it is stored.
	CreateDelay time.Duration
	// RunningAfter is the number of reads before a new Linode runs
	// (default 1).
	RunningAfter int
	// OnCreate runs (lock released) for every stored Linode.
	OnCreate func(l Linode)
	// Tags is the account's tag registry (card B8, real Linode): a tag
	// given to a Linode or firewall is created and stays after the last
	// object carrying it is deleted, until DELETE /v4/tags/{label}.
	Tags map[string]bool

	calls  map[string]int
	nextID int
	nextFW int
}

func str(s string) *string { return &s }

// New returns a mock with fixture regions, types and images.
func New() *Server {
	all := []string{"Linodes", "Backups", "NodeBalancers", "Block Storage", "Cloud Firewall", "Vlans", "VPCs", "Metadata",
		"Premium Plans", "Placement Group", "Linode Interfaces"}
	return &Server{Token: FixtureToken, Scopes: "*", Username: "eridian-test", Generation: "legacy_config_only",
		Grants: map[string]bool{}, SoldOut: map[string]bool{}, ReservedIPs: map[int]bool{}, UniqueLabels: true,
		Linodes: map[int]*Linode{}, Firewalls: map[int]*Firewall{}, Fail: map[string][]Fail{}, Lose: map[string]int{}, Tags: map[string]bool{},
		calls: map[string]int{}, nextID: 1000, nextFW: 500, RunningAfter: 1,
		Regions: []Region{
			{ID: "us-east", Label: "Newark, NJ", Country: "us", Capabilities: append(all, "GPU Linodes"), Status: "ok", SiteType: "core"},
			{ID: "eu-central", Label: "Frankfurt, DE", Country: "de", Capabilities: all, Status: "ok", SiteType: "core"},
			{ID: "br-gru", Label: "Sao Paulo, BR", Country: "br", Capabilities: all, Status: "ok", SiteType: "core"},
			{ID: "us-mia", Label: "Miami, FL", Country: "us", Capabilities: []string{"Linodes", "Cloud Firewall"}, Status: "ok", SiteType: "core"},
			{ID: "us-den-edge-1", Label: "Denver 1, US", Country: "us", Capabilities: []string{"Linodes", "Cloud Firewall", "Metadata"}, Status: "ok", SiteType: "distributed"},
		},
		Types: []Type{
			{ID: "g6-nanode-1", Label: "Nanode 1GB", Class: "nanode", Price: Price{0.0075, 5}, RegionPrices: []RegionPrice{{"br-gru", 0.0105, 7}},
				Memory: 1024, Disk: 25600, Transfer: 1000, VCPUs: 1},
			{ID: "g6-standard-2", Label: "Linode 4GB", Class: "standard", Price: Price{0.036, 24}, RegionPrices: []RegionPrice{{"br-gru", 0.05, 33.6}},
				Memory: 4096, Disk: 81920, Transfer: 4000, VCPUs: 2},
			{ID: "g6-dedicated-2", Label: "Dedicated 4GB", Class: "dedicated", Price: Price{0.054, 36}, Memory: 4096, Disk: 81920, Transfer: 4000, VCPUs: 2},
			{ID: "g1-gpu-rtx6000-1", Label: "Dedicated 32GB + RTX6000 GPU x1", Class: "gpu", Price: Price{1.5, 1000}, Memory: 32768, Disk: 655360,
				Transfer: 16000, VCPUs: 8, GPUs: 1},
		},
		Images: []Image{
			{ID: "linode/ubuntu24.04", Label: "Ubuntu 24.04 LTS", Vendor: str("Ubuntu"), Status: "available", IsPublic: true, Capabilities: []string{"cloud-init"}},
			{ID: "linode/debian12", Label: "Debian 12", Vendor: str("Debian"), Status: "available", IsPublic: true, Capabilities: []string{"cloud-init"}},
			{ID: "linode/rocky9", Label: "Rocky Linux 9", Vendor: str("Rocky"), Status: "available", IsPublic: true, Capabilities: []string{"cloud-init"}},
			{ID: "linode/alpine3.21", Label: "Alpine 3.21", Vendor: str("Alpine"), Status: "available", IsPublic: true, Capabilities: []string{"cloud-init"}},
			{ID: "linode/slackware15.0", Label: "Slackware 15.0", Vendor: str("Slackware"), Status: "available", IsPublic: true},
			{ID: "private/7001", Label: "eridian-node-ubuntu", Status: "available", Capabilities: []string{"cloud-init"}, Tags: []string{"eridian-image"},
				Regions: []ImageRegion{{"us-east", "available"}}},
		},
	}
}

// Count returns how often action was called.
func (s *Server) Count(action string) int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.calls[action]
}

// LiveLinodes returns the Linodes not deleted, by ID.
func (s *Server) LiveLinodes() []Linode {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var out []Linode
	for _, l := range s.Linodes {
		if !l.Deleted {
			out = append(out, *l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// LiveFirewalls returns the firewalls not deleted, by ID.
func (s *Server) LiveFirewalls() []Firewall {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var out []Firewall
	for _, f := range s.Firewalls {
		if !f.Deleted {
			c := *f
			c.Devices = append([]int(nil), f.Devices...)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// FirewallOf returns the firewall protecting Linode id (nil: none).
func (s *Server) FirewallOf(id int) *Firewall {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.firewallOf(id)
}

func (s *Server) firewallOf(id int) *Firewall {
	for _, f := range s.Firewalls {
		if !f.Deleted && contains(f.Devices, id) {
			c := *f
			return &c
		}
	}
	return nil
}

func contains[T comparable](list []T, v T) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// apiError writes {"errors":[{"reason","field"}]}.
func apiError(w http.ResponseWriter, status int, field, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	e := map[string]string{"reason": reason}
	if field != "" {
		e["field"] = field
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{e}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// scopeAllows: "*" all, read_write implies read_only.
func scopeAllows(scopes, want string) bool {
	if want == "" {
		return true
	}
	have := strings.FieldsFunc(scopes, func(r rune) bool { return r == ' ' || r == ',' })
	area, level, _ := strings.Cut(want, ":")
	for _, h := range have {
		if h == "*" || h == want || (level == "read_only" && h == area+":read_write") {
			return true
		}
	}
	return false
}

// route is one endpoint.
type route struct {
	method, pattern string
	action, scope   string
	public          bool
	h               func(s *Server, w http.ResponseWriter, r *http.Request, args []string)
}

var routes = []route{
	{"GET", `/v4/profile`, "profile", "", false, (*Server).profile},
	{"GET", `/v4/profile/grants`, "grants", "", false, (*Server).grants},
	{"GET", `/v4/regions`, "regions", "", true, (*Server).regions},
	{"GET", `/v4/regions/([a-z0-9-]+)`, "region", "", true, (*Server).region},
	{"GET", `/v4/regions/([a-z0-9-]+)/availability`, "availability", "", true, (*Server).availability},
	{"GET", `/v4/linode/types`, "types", "", true, (*Server).types},
	{"GET", `/v4/images`, "images", "images:read_only", false, (*Server).images},
	{"GET", `/v4/images/((?:linode|private|shared)/[A-Za-z0-9._-]+)`, "image", "images:read_only", false, (*Server).image},
	{"GET", `/v4/linode/instances`, "instances.list", "linodes:read_only", false, (*Server).listLinodes},
	{"POST", `/v4/linode/instances`, "instances.create", "linodes:read_write", false, (*Server).createLinode},
	{"GET", `/v4/linode/instances/(\d+)`, "instances.get", "linodes:read_only", false, (*Server).getLinode},
	{"DELETE", `/v4/linode/instances/(\d+)`, "instances.delete", "linodes:read_write", false, (*Server).deleteLinode},
	{"GET", `/v4/linode/instances/(\d+)/ips`, "instances.ips", "linodes:read_only", false, (*Server).ips},
	{"GET", `/v4/linode/instances/(\d+)/firewalls`, "instances.firewalls", "linodes:read_only", false, (*Server).linodeFirewalls},
	{"GET", `/v4/networking/firewalls`, "firewalls.list", "firewall:read_only", false, (*Server).listFirewalls},
	{"POST", `/v4/networking/firewalls`, "firewalls.create", "firewall:read_write", false, (*Server).createFirewall},
	{"GET", `/v4/tags/([A-Za-z0-9=._:-]+)`, "tags.get", "", false, (*Server).getTag},
	{"DELETE", `/v4/tags/([A-Za-z0-9=._:-]+)`, "tags.delete", "", false, (*Server).deleteTag},
	{"GET", `/v4/networking/firewalls/(\d+)`, "firewalls.get", "firewall:read_only", false, (*Server).getFirewall},
	{"PUT", `/v4/networking/firewalls/(\d+)`, "firewalls.update", "firewall:read_write", false, (*Server).updateFirewall},
	{"DELETE", `/v4/networking/firewalls/(\d+)`, "firewalls.delete", "firewall:read_write", false, (*Server).deleteFirewall},
	{"PUT", `/v4/networking/firewalls/(\d+)/rules`, "firewalls.rules", "firewall:read_write", false, (*Server).putRules},
	{"GET", `/v4/networking/firewalls/(\d+)/devices`, "firewalls.devices", "firewall:read_only", false, (*Server).devices},
	{"POST", `/v4/networking/firewalls/(\d+)/devices`, "firewalls.attach", "firewall:read_write", false, (*Server).attach},
}

var compiled = func() []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(routes))
	for i, rt := range routes {
		out[i] = regexp.MustCompile("^" + rt.pattern + "$")
	}
	return out
}()

// lostWriter swallows the answer of an action whose answer is lost.
type lostWriter struct {
	h    http.Header
	code int
}

func (l *lostWriter) Header() http.Header         { return l.h }
func (l *lostWriter) Write(b []byte) (int, error) { return len(b), nil }
func (l *lostWriter) WriteHeader(code int)        { l.code = code }

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for i, re := range compiled {
		rt := routes[i]
		m := re.FindStringSubmatch(r.URL.Path)
		if m == nil || rt.method != r.Method {
			continue
		}
		s.Mu.Lock()
		s.calls[rt.action]++
		auth := r.Header.Get("Authorization")
		tokenOK := auth == "Bearer "+s.Token
		scopes, noHeader := s.Scopes, s.NoScopesHeader
		var fail *Fail
		if q := s.Fail[rt.action]; len(q) > 0 {
			f := q[0]
			s.Fail[rt.action] = q[1:]
			fail = &f
		}
		lose := s.Lose[rt.action] > 0
		if lose {
			s.Lose[rt.action]--
		}
		s.Mu.Unlock()
		if (!rt.public || auth != "") && !tokenOK {
			apiError(w, http.StatusUnauthorized, "", "Invalid Token")
			return
		}
		if tokenOK && !noHeader {
			w.Header().Set("X-OAuth-Scopes", scopes)
		}
		if rt.scope != "" {
			w.Header().Set("X-Accepted-OAuth-Scopes", rt.scope)
		}
		if !rt.public && !scopeAllows(scopes, rt.scope) {
			apiError(w, http.StatusUnauthorized, "", "Your OAuth token is not authorized to use this endpoint.")
			return
		}
		if fail != nil {
			if fail.RetryAfter != "" {
				w.Header().Set("Retry-After", fail.RetryAfter)
			}
			apiError(w, fail.Status, "", fail.Reason)
			return
		}
		if lose {
			rt.h(s, &lostWriter{h: http.Header{}}, r, m[1:])
			apiError(w, http.StatusBadGateway, "", "Bad Gateway")
			return
		}
		rt.h(s, w, r, m[1:])
		return
	}
	apiError(w, http.StatusNotFound, "", "Not found")
}

// paged writes one page of items.
func paged[T any](w http.ResponseWriter, r *http.Request, items []T) {
	pg, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if pg < 1 {
		pg = 1
	}
	if size < 25 || size > MaxPageSize {
		size = 100
	}
	pages := (len(items) + size - 1) / size
	if pages == 0 {
		pages = 1
	}
	lo := min((pg-1)*size, len(items))
	hi := min(lo+size, len(items))
	writeJSON(w, http.StatusOK, map[string]any{"data": items[lo:hi], "page": pg, "pages": pages, "results": len(items)})
}

// filter reads X-Filter {"label": v} / {"tags": v}.
func filter(r *http.Request) (key, val string) {
	var f map[string]any
	if json.Unmarshal([]byte(r.Header.Get("X-Filter")), &f) != nil {
		return "", ""
	}
	for _, k := range []string{"label", "tags"} {
		if v, ok := f[k].(string); ok {
			return k, v
		}
	}
	return "", ""
}

func decode(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (s *Server) profile(w http.ResponseWriter, r *http.Request, _ []string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"username": s.Username, "email": "ops@example.invalid", "restricted": s.Restricted})
}

func (s *Server) grants(w http.ResponseWriter, r *http.Request, _ []string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	switch {
	case s.GrantsFail:
		apiError(w, http.StatusInternalServerError, "", "grants unavailable")
	case !s.Restricted:
		w.WriteHeader(http.StatusNoContent)
	default:
		g := map[string]any{}
		for k, v := range s.Grants {
			g[k] = v
		}
		writeJSON(w, http.StatusOK, map[string]any{"global": g, "linode": []any{}, "firewall": []any{}})
	}
}

func (s *Server) regions(w http.ResponseWriter, r *http.Request, _ []string) {
	s.Mu.Lock()
	items := append([]Region(nil), s.Regions...)
	s.Mu.Unlock()
	paged(w, r, items)
}

func (s *Server) findRegion(id string) (Region, bool) {
	for _, rg := range s.Regions {
		if rg.ID == id {
			return rg, true
		}
	}
	return Region{}, false
}

func (s *Server) region(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	rg, ok := s.findRegion(a[0])
	s.Mu.Unlock()
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	writeJSON(w, http.StatusOK, rg)
}

func (s *Server) availability(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if _, ok := s.findRegion(a[0]); !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	out := []map[string]any{}
	for _, t := range s.Types {
		out = append(out, map[string]any{"region": a[0], "plan": t.ID, "available": !s.SoldOut[a[0]+"/"+t.ID]})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) types(w http.ResponseWriter, r *http.Request, _ []string) {
	s.Mu.Lock()
	items := append([]Type(nil), s.Types...)
	s.Mu.Unlock()
	paged(w, r, items)
}

func (s *Server) images(w http.ResponseWriter, r *http.Request, _ []string) {
	s.Mu.Lock()
	items := append([]Image(nil), s.Images...)
	s.Mu.Unlock()
	paged(w, r, items)
}

func (s *Server) findImage(id string) (Image, bool) {
	for _, im := range s.Images {
		if im.ID == id {
			return im, true
		}
	}
	return Image{}, false
}

func (s *Server) image(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	im, ok := s.findImage(a[0])
	s.Mu.Unlock()
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	writeJSON(w, http.StatusOK, im)
}

// view is l as a read returns it (status advances with reads).
func (s *Server) view(l *Linode) Linode {
	l.gets++
	if l.Status == "provisioning" && l.gets > s.RunningAfter {
		l.Status = "running"
	}
	c := *l
	c.Tags = append([]string(nil), l.Tags...)
	return c
}

func (s *Server) listLinodes(w http.ResponseWriter, r *http.Request, _ []string) {
	key, val := filter(r)
	s.Mu.Lock()
	var items []Linode
	ids := make([]int, 0, len(s.Linodes))
	for id := range s.Linodes {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		l := s.Linodes[id]
		if l.Deleted || (key == "label" && l.Label != val) || (key == "tags" && !contains(l.Tags, val)) {
			continue
		}
		items = append(items, s.view(l))
	}
	s.Mu.Unlock()
	if items == nil {
		items = []Linode{}
	}
	paged(w, r, items)
}

// CreateBody is what the mock reads of POST /linode/instances.
type CreateBody struct {
	Label          string   `json:"label"`
	Region         string   `json:"region"`
	Type           string   `json:"type"`
	Image          string   `json:"image"`
	RootPass       string   `json:"root_pass"`
	AuthorizedKeys []string `json:"authorized_keys"`
	Booted         *bool    `json:"booted"`
	Tags           []string `json:"tags"`
	Metadata       *struct {
		UserData string `json:"user_data"`
	} `json:"metadata"`
	InterfaceGeneration string `json:"interface_generation"`
	FirewallID          *int   `json:"firewall_id"`
	Interfaces          []struct {
		FirewallID *int           `json:"firewall_id"`
		Public     map[string]any `json:"public"`
	} `json:"interfaces"`
}

func (s *Server) createLinode(w http.ResponseWriter, r *http.Request, _ []string) {
	var b CreateBody
	if err := decode(r, &b); err != nil {
		apiError(w, http.StatusBadRequest, "", "Invalid JSON")
		return
	}
	s.Mu.Lock()
	delay := s.CreateDelay
	s.Mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	s.Mu.Lock()
	field, reason, fwID := s.checkCreate(&b)
	if reason != "" {
		s.Mu.Unlock()
		apiError(w, http.StatusBadRequest, field, reason)
		return
	}
	if s.Restricted && !s.Grants["add_linodes"] {
		s.Mu.Unlock()
		apiError(w, http.StatusForbidden, "", "Unauthorized")
		return
	}
	s.nextID++
	id := s.nextID
	gen := b.InterfaceGeneration
	if gen == "" {
		gen = "legacy_config"
		if s.Generation == "linode_only" {
			gen = "linode"
		}
	}
	l := &Linode{ID: id, Label: b.Label, Region: b.Region, Type: b.Type, Image: b.Image, Status: "provisioning",
		IPv4: []string{fmt.Sprintf("198.51.100.%d", id%250+1)}, IPv6: fmt.Sprintf("2001:db8::%x/128", id),
		Tags: append([]string(nil), b.Tags...), InterfaceGeneration: gen, RootPass: b.RootPass, FirewallID: fwID}
	if b.Metadata != nil && b.Metadata.UserData != "" {
		raw, _ := base64.StdEncoding.DecodeString(b.Metadata.UserData)
		l.UserData, l.HasUserData = string(raw), true
	}
	if l.Label == "" {
		l.Label = fmt.Sprintf("linode%d", id)
	}
	s.Linodes[id] = l
	s.noteTags(l.Tags)
	if fw := s.Firewalls[fwID]; fw != nil && !s.DropFirewall {
		fw.Devices = append(fw.Devices, id)
	}
	view := *l
	hook := s.OnCreate
	s.Mu.Unlock()
	if hook != nil {
		hook(view)
	}
	writeJSON(w, http.StatusOK, view)
}

// checkCreate applies the documented create rules (lock held).
func (s *Server) checkCreate(b *CreateBody) (field, reason string, fw int) {
	rg, ok := s.findRegion(b.Region)
	switch {
	case b.Label != "" && !ValidLinodeLabel(b.Label):
		return "label", "Label must begin and end with a letter or number, may only contain letters, numbers, dashes, underscores and periods, and cannot have two dashes, underscores or periods in a row", 0
	case !ok:
		return "region", "region is not valid", 0
	case b.Type == "":
		return "type", "type is required", 0
	}
	var t *Type
	for i := range s.Types {
		if s.Types[i].ID == b.Type {
			t = &s.Types[i]
		}
	}
	if t == nil {
		return "type", "A valid plan type by that ID was not found", 0
	}
	if s.SoldOut[b.Region+"/"+b.Type] {
		return "type", fmt.Sprintf("The %s plan is not available in %s at this time (sold out).", b.Type, b.Region), 0
	}
	im, ok := s.findImage(b.Image)
	if !ok {
		return "image", "image is not valid", 0
	}
	switch {
	case b.RootPass == "" && len(b.AuthorizedKeys) == 0:
		return "root_pass", "root_pass is required when deploying an image without authorized_keys", 0
	case b.RootPass != "" && (len(b.RootPass) < 11 || len(b.RootPass) > 128 || strings.ContainsAny(b.RootPass, `\"`)):
		return "root_pass", "Password does not meet strength requirement", 0
	}
	for _, tg := range b.Tags {
		if len(tg) < 3 || len(tg) > 50 {
			return "tags", "Length must be 3-50 characters", 0
		}
	}
	if b.Metadata != nil && b.Metadata.UserData != "" {
		if len(b.Metadata.UserData) > MaxUserData {
			return "metadata.user_data", "User data must be at most 65535 bytes when encoded", 0
		}
		if _, err := base64.StdEncoding.DecodeString(b.Metadata.UserData); err != nil {
			return "metadata.user_data", "User data must be base64 encoded", 0
		}
		if !contains(rg.Capabilities, "Metadata") {
			return "metadata.user_data", "This region does not support the Metadata service", 0
		}
		if !contains(im.Capabilities, "cloud-init") {
			return "metadata.user_data", "The image does not support cloud-init", 0
		}
	}
	if b.Label != "" && s.UniqueLabels {
		for _, l := range s.Linodes {
			if !l.Deleted && l.Label == b.Label {
				return "label", "Label must be unique among your Linodes", 0
			}
		}
	}
	if s.LinodeLimit > 0 {
		n := 0
		for _, l := range s.Linodes {
			if !l.Deleted {
				n++
			}
		}
		if n >= s.LinodeLimit {
			return "", "Account limit reached: no more Linodes can be created; contact support to raise the limit", 0
		}
	}
	gen := b.InterfaceGeneration
	switch {
	case gen == "linode" && s.Generation == "legacy_config_only":
		return "interface_generation", "Linode interfaces are not enabled for this account; use legacy_config", 0
	case gen == "legacy_config" && s.Generation == "linode_only":
		return "interface_generation", "This account only allows Linode interfaces (interface_generation linode)", 0
	}
	if gen == "" {
		gen = "legacy_config"
		if s.Generation == "linode_only" {
			gen = "linode"
		}
	}
	id := -1
	if gen == "linode" {
		if len(b.Interfaces) == 0 || b.Interfaces[0].Public == nil {
			return "interfaces", "At least one interface is required for Linode interfaces", 0
		}
		if b.FirewallID != nil {
			return "firewall_id", "firewall_id is for legacy configuration interfaces only; set it on the interface", 0
		}
		if b.Interfaces[0].FirewallID == nil {
			return "interfaces[0].firewall_id", "No default firewall is available; set firewall_id", 0
		}
		id = *b.Interfaces[0].FirewallID
	} else if b.FirewallID != nil {
		id = *b.FirewallID
	}
	if id != -1 {
		if fw := s.Firewalls[id]; fw == nil || fw.Deleted {
			return "firewall_id", "Firewall not found", 0
		}
	}
	return "", "", id
}

func (s *Server) linode(a []string) (*Linode, bool) {
	id, _ := strconv.Atoi(a[0])
	l, ok := s.Linodes[id]
	return l, ok && !l.Deleted
}

func (s *Server) getLinode(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	l, ok := s.linode(a)
	var v Linode
	if ok {
		v = s.view(l)
	}
	s.Mu.Unlock()
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) deleteLinode(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	l, ok := s.linode(a)
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	l.Deleted, l.Status = true, "deleted"
	for _, f := range s.Firewalls {
		out := f.Devices[:0]
		for _, d := range f.Devices {
			if d != l.ID {
				out = append(out, d)
			}
		}
		f.Devices = out
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) ips(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	l, ok := s.linode(a)
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	pub := []map[string]any{}
	for _, ip := range l.IPv4 {
		pub = append(pub, map[string]any{"address": ip, "type": "ipv4", "public": true, "reserved": s.ReservedIPs[l.ID], "linode_id": l.ID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ipv4": map[string]any{"public": pub, "private": []any{}},
		"ipv6": map[string]any{"slaac": map[string]any{"address": strings.TrimSuffix(l.IPv6, "/128")}}})
}

func (s *Server) linodeFirewalls(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	l, ok := s.linode(a)
	var items []Firewall
	if ok {
		for _, f := range s.Firewalls {
			if !f.Deleted && contains(f.Devices, l.ID) {
				items = append(items, *f)
			}
		}
	}
	s.Mu.Unlock()
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	if items == nil {
		items = []Firewall{}
	}
	paged(w, r, items)
}

func (s *Server) listFirewalls(w http.ResponseWriter, r *http.Request, _ []string) {
	key, val := filter(r)
	s.Mu.Lock()
	ids := make([]int, 0, len(s.Firewalls))
	for id := range s.Firewalls {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	items := []Firewall{}
	for _, id := range ids {
		f := s.Firewalls[id]
		if f.Deleted || (key == "label" && f.Label != val) || (key == "tags" && !contains(f.Tags, val)) {
			continue
		}
		items = append(items, *f)
	}
	s.Mu.Unlock()
	paged(w, r, items)
}

// checkRules applies the documented rule limits.
func checkRules(rs Rules) string {
	if rs.InboundPolicy != "ACCEPT" && rs.InboundPolicy != "DROP" || rs.OutboundPolicy != "ACCEPT" && rs.OutboundPolicy != "DROP" {
		return "inbound_policy and outbound_policy must be ACCEPT or DROP"
	}
	if len(rs.Inbound)+len(rs.Outbound) > MaxRules {
		return fmt.Sprintf("A firewall may have up to %d rules", MaxRules)
	}
	for _, r := range append(append([]Rule(nil), rs.Inbound...), rs.Outbound...) {
		switch {
		case r.Action != "ACCEPT" && r.Action != "DROP":
			return "action must be ACCEPT or DROP"
		case !contains([]string{"TCP", "UDP", "ICMP", "IPENCAP", "ALL"}, r.Protocol):
			return "protocol is not valid"
		case r.Addresses.IPv4 == nil && r.Addresses.IPv6 == nil:
			return "addresses must contain ipv4, ipv6, or both"
		case len(r.Addresses.IPv4)+len(r.Addresses.IPv6) > MaxRuleAddresses:
			return fmt.Sprintf("A rule can have up to %d addresses", MaxRuleAddresses)
		case r.Label != "" && (len(r.Label) < 3 || len(r.Label) > 32):
			return "rule label must be 3-32 characters"
		}
		if r.Addresses.IPv4 != nil && len(r.Addresses.IPv4) == 0 || r.Addresses.IPv6 != nil && len(r.Addresses.IPv6) == 0 {
			return "address lists must not be empty"
		}
		if r.Ports != "" {
			pieces := 0
			for _, p := range strings.Split(r.Ports, ",") {
				p = strings.TrimSpace(p)
				lo, hi, rng := strings.Cut(p, "-")
				a, err1 := strconv.Atoi(lo)
				if err1 != nil || a < 1 || a > 65535 || lo != strconv.Itoa(a) {
					return "ports are not valid"
				}
				pieces++
				if rng {
					b, err2 := strconv.Atoi(hi)
					if err2 != nil || b <= a || b > 65535 {
						return "ports are not valid"
					}
					pieces++
				}
			}
			if pieces > 15 {
				return "ports may contain up to 15 pieces"
			}
		}
	}
	return ""
}

func (s *Server) createFirewall(w http.ResponseWriter, r *http.Request, _ []string) {
	var b struct {
		Label string   `json:"label"`
		Rules Rules    `json:"rules"`
		Tags  []string `json:"tags"`
	}
	if err := decode(r, &b); err != nil {
		apiError(w, http.StatusBadRequest, "", "Invalid JSON")
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.Restricted && !s.Grants["add_firewalls"] {
		apiError(w, http.StatusForbidden, "", "Unauthorized")
		return
	}
	if !ValidFirewallLabel(b.Label) {
		apiError(w, http.StatusBadRequest, "label", "Label must be 3-32 characters, begin with a letter and not contain two dashes, underscores or periods in a row")
		return
	}
	for _, f := range s.Firewalls {
		if !f.Deleted && f.Label == b.Label {
			apiError(w, http.StatusBadRequest, "label", "Label must be unique")
			return
		}
	}
	if why := checkRules(b.Rules); why != "" {
		apiError(w, http.StatusBadRequest, "rules", why)
		return
	}
	s.nextFW++
	f := &Firewall{ID: s.nextFW, Label: b.Label, Status: "enabled", Tags: b.Tags, Rules: b.Rules}
	s.Firewalls[f.ID] = f
	s.noteTags(f.Tags)
	writeJSON(w, http.StatusOK, f)
}

func (s *Server) fw(a []string) (*Firewall, bool) {
	id, _ := strconv.Atoi(a[0])
	f, ok := s.Firewalls[id]
	return f, ok && !f.Deleted
}

func (s *Server) getFirewall(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	f, ok := s.fw(a)
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	writeJSON(w, http.StatusOK, f)
}

func (s *Server) updateFirewall(w http.ResponseWriter, r *http.Request, a []string) {
	var b struct {
		Status *string   `json:"status"`
		Tags   *[]string `json:"tags"`
	}
	if err := decode(r, &b); err != nil {
		apiError(w, http.StatusBadRequest, "", "Invalid JSON")
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	f, ok := s.fw(a)
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	if b.Status != nil {
		f.Status = *b.Status
	}
	if b.Tags != nil {
		f.Tags = *b.Tags
		s.noteTags(f.Tags)
	}
	writeJSON(w, http.StatusOK, f)
}

func (s *Server) deleteFirewall(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	f, ok := s.fw(a)
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	f.Deleted, f.Devices = true, nil
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *Server) putRules(w http.ResponseWriter, r *http.Request, a []string) {
	var rs Rules
	if err := decode(r, &rs); err != nil {
		apiError(w, http.StatusBadRequest, "", "Invalid JSON")
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	f, ok := s.fw(a)
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	if why := checkRules(rs); why != "" {
		apiError(w, http.StatusBadRequest, "rules", why)
		return
	}
	f.Rules = rs
	writeJSON(w, http.StatusOK, rs)
}

func (s *Server) devices(w http.ResponseWriter, r *http.Request, a []string) {
	s.Mu.Lock()
	f, ok := s.fw(a)
	items := []map[string]any{}
	if ok {
		for i, d := range f.Devices {
			items = append(items, map[string]any{"id": 9000 + i, "entity": map[string]any{"id": d, "type": "linode"}})
		}
	}
	s.Mu.Unlock()
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	paged(w, r, items)
}

func (s *Server) attach(w http.ResponseWriter, r *http.Request, a []string) {
	var b struct {
		Type string `json:"type"`
		ID   int    `json:"id"`
	}
	if err := decode(r, &b); err != nil || b.Type != "linode" {
		apiError(w, http.StatusBadRequest, "type", "type must be linode")
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	f, ok := s.fw(a)
	if !ok {
		apiError(w, http.StatusNotFound, "", "Not found")
		return
	}
	if l, ok := s.Linodes[b.ID]; !ok || l.Deleted {
		apiError(w, http.StatusBadRequest, "id", "Linode not found")
		return
	}
	if other := s.firewallOf(b.ID); other != nil && other.ID != f.ID {
		apiError(w, http.StatusBadRequest, "id", "A Linode can only have one enabled firewall")
		return
	}
	if !contains(f.Devices, b.ID) {
		f.Devices = append(f.Devices, b.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entity": map[string]any{"id": b.ID, "type": "linode"}})
}

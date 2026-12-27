// Package ovhmock is an in-process stand-in for the OVHcloud APIs the
// OVHcloud adapter calls (card B5): Keystone v3 (password login, service
// catalog, X-Subject-Token), Nova (servers, flavors, keypairs, console
// output), Neutron (extensions, networks, ports, security groups and
// rules), Glance (images) and the public order catalog of each API area.
// It keeps everything in memory, checks the token on every call, makes
// keypair names unique per user like Nova, lets Nova attach only the
// requested security groups (or "default" when none is given), builds
// servers asynchronously and injects failures, lost answers, quotas,
// sold-out flavors and rate limits. Nothing reaches OVHcloud.
//
// It is shared by the adapter's tests (internal/cloud/ovh) and the
// browser fixture (tools/cloudfixture -mock-apis, wired by card B7). It
// must never be imported by the shipped binary and does not import the
// adapter (CS8 rule).
//
// Layout on one listener (Server.URL must be set once served):
//
//	/identity/v3/auth/tokens                         Keystone
//	/compute/<region>/v2.1/...                       Nova
//	/network/<region>/v2.0/...                       Neutron
//	/image/<region>/v2/...                           Glance
//	/prices/<api host>/v1/order/catalog/public/cloud price catalog
package ovhmock

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// API facts the mock checks requests against. The adapter's tests assert
// they equal the adapter's own.
const (
	TokenKey      = "eridian-token"
	LockPrefix    = "eridian-lock-"
	ManagedMarker = "eridian-managed"
	UserDataLimit = 65535
	DefaultGroup  = "default"
	CatalogPath   = "/order/catalog/public/cloud"

	// Fixture credentials (never real ones).
	User      = "user-MockOvh01"
	Password  = "MockOvhPassword123"
	ProjectID = "0123456789abcdef0123456789abcdef"
	// NoSecurityUser has every role except Network Security Operator:
	// security group writes answer 403.
	NoSecurityUser = "user-MockOvhNoSec"
	// ReadOnlyUser may only read (Infrastructure Supervisor).
	ReadOnlyUser = "user-MockOvhRead"
)

// Area API hosts and the subsidiaries each accepts (OVH API schema).
var Areas = map[string][]string{
	"eu.api.ovh.com":      {"CZ", "DE", "ES", "EU", "FI", "FR", "GB", "IE", "IT", "LT", "MA", "NL", "PL", "PT", "SN", "TN"},
	"ca.api.ovh.com":      {"ASIA", "AU", "CA", "IN", "QC", "SG", "WE", "WS"},
	"api.us.ovhcloud.com": {"US"},
}

// Currencies of the subsidiaries the mock prices.
var Currencies = map[string]string{"FR": "EUR", "IE": "EUR", "DE": "EUR", "GB": "GBP", "CA": "CAD", "ASIA": "USD", "US": "USD"}

// Fail is a queued failure answer.
type Fail struct {
	Status     int
	Kind       string // OpenStack error kind ("badRequest", "forbidden" …)
	Message    string
	RetryAfter string
}

// Region is an OpenStack region of the project.
type Region struct {
	Name string
	// NoSecurityGroups: Neutron lacks the security-group extension.
	NoSecurityGroups bool
	// PortSecurityOff: Ext-Net has port_security_enabled false.
	PortSecurityOff bool
	// Endpoint, when set, replaces the region's endpoints (a foreign host).
	Endpoint string
	// GroupQuota and RuleQuota are the project's security_group and
	// security_group_rule quota here (nil: unlimited, reported as -1).
	// A real OVHcloud CA project had both at 0 in every region, with the
	// default group already using 1 group and 20 rules (card B11): creates
	// answer 409 "Quota exceeded for resources: ['security_group']."
	GroupQuota, RuleQuota *int
}

// Flavor is a Nova flavor.
type Flavor struct {
	ID, Name          string
	VCPUs, RAM, Disk  int
	Disabled, Private bool
}

// Image is a Glance image.
type Image struct {
	ID, Name, Visibility, OSType, Distro, Version, Arch string
	Tags                                                []string
}

// Rule is a security group rule.
type Rule struct {
	ID          string `json:"id"`
	GroupID     string `json:"security_group_id"`
	Direction   string `json:"direction"`
	Ethertype   string `json:"ethertype"`
	Protocol    string `json:"protocol,omitempty"`
	PortMin     *int   `json:"port_range_min,omitempty"`
	PortMax     *int   `json:"port_range_max,omitempty"`
	Prefix      string `json:"remote_ip_prefix,omitempty"`
	RemoteGroup string `json:"remote_group_id,omitempty"`
	Description string `json:"description,omitempty"`
}

// Group is a security group.
type Group struct {
	ID, Region, Name, Description, CreatedAt string
	Rules                                    []*Rule
}

// Port is a Neutron port.
type Port struct {
	ID, Region, NetworkID, DeviceID, DeviceOwner string
	Groups                                       []string
	PortSecurity                                 bool
	IPv4, IPv6                                   string
}

// Keypair is a Nova keypair.
type Keypair struct {
	Name, PublicKey, CreatedAt string
}

// Srv is a server.
type Srv struct {
	ID, Name, Region, Status, Flavor, Image string
	Metadata                                map[string]string
	UserData                                string // decoded
	PortID                                  string
	IPv4, IPv6                              string
	Console                                 string
	Fault                                   string
	// RequestedGroups as sent; UnfilteredBoot is set when the server went
	// ACTIVE with a port lacking a security group or carrying "default".
	RequestedGroups []string
	UnfilteredBoot  bool
	// HostFirewall (card B11): the server got the default group on
	// purpose (eridian-filter=host) with the nftables rules in its
	// first-boot data.
	HostFirewall bool
	Deleted      bool
	polls        int
	delPolls     int
}

// Call is one request as logged (no token, password or bodies).
type Call struct {
	Method, Path, Op string
	Status           int
}

// Server is the mock API. Exported fields may be changed under Mu.
type Server struct {
	Mu sync.Mutex
	// URL is the mock's own base URL (set after serving; used in the
	// service catalog).
	URL string

	Regions []Region
	Flavors []Flavor
	Images  []Image

	Servers  map[string]*Srv
	Ports    map[string]*Port
	Groups   map[string]*Group
	Keypairs map[string]*Keypair
	Tokens   map[string]string // token -> user
	Calls    []Call

	// Fail queues failures per operation ("servers.create", "auth" …);
	// Lose drops the answer of the next n requests of an operation after
	// doing them (the client sees a broken connection).
	Fail map[string][]Fail
	Lose map[string]int
	// BuildPolls: GETs of a server before BUILD turns ACTIVE.
	// DeletePolls: GETs before a deleted server is gone.
	BuildPolls  int
	DeletePolls int
	// ServerLimit is the instance quota (0: none).
	ServerLimit int
	// SoldOut flavors fail to schedule (ERROR, "No valid host was found").
	SoldOut map[string]bool
	// LeavePorts keeps a deleted server's port (tests the cleanup).
	LeavePorts bool
	// IgnoreGroups makes Nova attach "default" instead of the requested
	// groups (tests the adapter's port check).
	IgnoreGroups bool
	// ConsoleHidden: console output stays empty.
	ConsoleHidden bool
	// OnRun is called (without Mu) when a server turns ACTIVE; it returns
	// the console output (cloudtest.VMs.Boot).
	OnRun func(s Srv) string

	counts map[string]int
	nextIP int
}

// New returns a mock with the default fixture (Fixture).
func New() *Server {
	s := &Server{Servers: map[string]*Srv{}, Ports: map[string]*Port{}, Groups: map[string]*Group{}, Keypairs: map[string]*Keypair{},
		Tokens: map[string]string{}, Fail: map[string][]Fail{}, Lose: map[string]int{}, SoldOut: map[string]bool{}, counts: map[string]int{}}
	Fixture(s)
	return s
}

// Fixture fills in four regions (1-AZ GRA11, 3-AZ EU-WEST-PAR, a Local
// Zone, BHS5 without security groups), flavors (one Windows, one
// disabled, one private) and Linux plus Windows images, and each region's
// default security group (open to all inbound traffic, as on OVHcloud).
func Fixture(s *Server) {
	s.Regions = []Region{{Name: "GRA11"}, {Name: "EU-WEST-PAR"}, {Name: "EU-WEST-LZ-BRU-A"}, {Name: "BHS5", NoSecurityGroups: true},
		{Name: "SBG5", Endpoint: "https://compute.sbg5.example.com"}}
	s.Flavors = []Flavor{
		{ID: "f0000000-0000-4000-8000-000000000001", Name: "b3-8", VCPUs: 2, RAM: 8192, Disk: 50},
		{ID: "f0000000-0000-4000-8000-000000000002", Name: "b3-16", VCPUs: 4, RAM: 16384, Disk: 100},
		{ID: "f0000000-0000-4000-8000-000000000003", Name: "d2-2", VCPUs: 1, RAM: 2048, Disk: 25},
		{ID: "f0000000-0000-4000-8000-000000000004", Name: "c3-4", VCPUs: 2, RAM: 4096, Disk: 50},
		{ID: "f0000000-0000-4000-8000-000000000005", Name: "r3-16", VCPUs: 2, RAM: 16384, Disk: 50},
		{ID: "f0000000-0000-4000-8000-000000000006", Name: "win-b2-7", VCPUs: 2, RAM: 7168, Disk: 50},
		{ID: "f0000000-0000-4000-8000-000000000007", Name: "s1-2", VCPUs: 1, RAM: 2048, Disk: 10, Disabled: true},
		{ID: "f0000000-0000-4000-8000-000000000008", Name: "b3-32", VCPUs: 8, RAM: 32768, Disk: 200, Private: true},
		{ID: "f0000000-0000-4000-8000-000000000009", Name: "l4-90", VCPUs: 22, RAM: 92160, Disk: 400},
	}
	s.Images = []Image{
		{ID: "a0000000-0000-4000-8000-000000000001", Name: "Ubuntu 24.04", Visibility: "public", OSType: "linux", Distro: "ubuntu", Version: "24.04", Arch: "x86_64"},
		{ID: "a0000000-0000-4000-8000-000000000002", Name: "Debian 12", Visibility: "public", OSType: "linux", Arch: "x86_64"},
		{ID: "a0000000-0000-4000-8000-000000000003", Name: "Rocky Linux 9", Visibility: "public", OSType: "linux", Arch: "x86_64"},
		{ID: "a0000000-0000-4000-8000-000000000004", Name: "Windows Server 2022 Standard (Desktop)", Visibility: "public", OSType: "windows", Arch: "x86_64"},
		{ID: "a0000000-0000-4000-8000-000000000005", Name: "OPNsense 24", Visibility: "public", OSType: "linux", Arch: "x86_64"},
		{ID: "a0000000-0000-4000-8000-000000000006", Name: "eridian-node 1.4.0", Visibility: "private", OSType: "linux", Distro: "ubuntu", Version: "24.04", Arch: "x86_64",
			Tags: []string{"eridian-image"}},
	}
	for _, r := range s.Regions {
		s.newGroup(r.Name, DefaultGroup, "Default security group", true)
	}
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func intp(n int) *int { return &n }

func (s *Server) newGroup(region, name, desc string, openAll bool) *Group {
	g := &Group{ID: newID(), Region: region, Name: name, Description: desc, CreatedAt: time.Now().UTC().Format("2006-01-02T15:04:05Z")}
	for _, et := range []string{"IPv4", "IPv6"} {
		g.Rules = append(g.Rules, &Rule{ID: newID(), GroupID: g.ID, Direction: "egress", Ethertype: et})
		if openAll {
			g.Rules = append(g.Rules, &Rule{ID: newID(), GroupID: g.ID, Direction: "ingress", Ethertype: et})
		}
	}
	s.Groups[g.ID] = g
	return g
}

// Count returns how often op was called.
func (s *Server) Count(op string) int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.counts[op]
}

// Live returns the servers that exist (not deleted), oldest first.
func (s *Server) Live() []Srv {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var out []Srv
	for _, v := range s.Servers {
		if !v.Deleted {
			c := *v
			c.Metadata = cloneMap(v.Metadata)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name+out[i].ID < out[j].Name+out[j].ID })
	return out
}

// GroupNamed returns the groups called name in region.
func (s *Server) GroupNamed(region, name string) []Group {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var out []Group
	for _, g := range s.Groups {
		if g.Region == region && g.Name == name {
			c := *g
			out = append(out, c)
		}
	}
	return out
}

// ExpireTokens invalidates every issued token (the next call gets 401).
func (s *Server) ExpireTokens() {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Tokens = map[string]string{}
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// AuthURL is the mock's Keystone URL (adapter Options.AuthURL).
func AuthURL(base string) string { return strings.TrimSuffix(base, "/") + "/identity/v3" }

// PriceBaseURL maps an API host to the mock's price catalog root
// (adapter Options.PriceBaseURL).
func PriceBaseURL(base string) func(host string) string {
	return func(host string) string { return strings.TrimSuffix(base, "/") + "/prices/" + host + "/v1" }
}

// ---- errors and answers ----

type oserr struct {
	status int
	kind   string
	msg    string
}

func writeErr(w http.ResponseWriter, e oserr, retryAfter string) {
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	if e.kind == "" {
		e.kind = map[int]string{400: "badRequest", 401: "unauthorized", 403: "forbidden", 404: "itemNotFound", 409: "conflictingRequest", 413: "overLimit", 429: "overLimit"}[e.status]
		if e.kind == "" {
			e.kind = "computeFault"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]any{e.kind: map[string]any{"code": e.status, "message": e.msg}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// ---- routing ----

var (
	reCompute = regexp.MustCompile(`^/compute/([A-Z0-9-]+)/v2\.1(/.*)$`)
	reNetwork = regexp.MustCompile(`^/network/([A-Z0-9-]+)/v2\.0(/.*)$`)
	reImage   = regexp.MustCompile(`^/image/([A-Z0-9-]+)/v2(/.*)$`)
	rePrices  = regexp.MustCompile(`^/prices/([a-z0-9.]+)/v1` + regexp.QuoteMeta(CatalogPath) + `$`)
)

func op(method, path string) (svc, region, rest, o string) {
	switch {
	case path == "/identity/v3/auth/tokens":
		return "identity", "", "", "auth"
	case rePrices.MatchString(path):
		return "prices", rePrices.FindStringSubmatch(path)[1], "", "prices.get"
	case reCompute.MatchString(path):
		m := reCompute.FindStringSubmatch(path)
		svc, region, rest = "compute", m[1], m[2]
	case reNetwork.MatchString(path):
		m := reNetwork.FindStringSubmatch(path)
		svc, region, rest = "network", m[1], m[2]
	case reImage.MatchString(path):
		m := reImage.FindStringSubmatch(path)
		svc, region, rest = "image", m[1], m[2]
	default:
		return "", "", "", "unknown"
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	name := parts[0]
	switch {
	case svc == "compute" && name == "servers" && len(parts) == 1 && method == http.MethodPost:
		o = "servers.create"
	case svc == "compute" && name == "servers" && len(parts) == 2 && parts[1] == "detail":
		o = "servers.list"
	case svc == "compute" && name == "servers" && len(parts) == 1:
		o = "servers.list"
	case svc == "compute" && name == "servers" && len(parts) == 3 && parts[2] == "action":
		o = "servers.action"
	case svc == "compute" && name == "servers" && method == http.MethodDelete:
		o = "servers.delete"
	case svc == "compute" && name == "servers":
		o = "servers.get"
	case svc == "compute" && name == "os-keypairs" && method == http.MethodPost:
		o = "keypairs.create"
	case svc == "compute" && name == "os-keypairs" && method == http.MethodDelete:
		o = "keypairs.delete"
	case svc == "compute" && name == "os-keypairs" && len(parts) == 2:
		o = "keypairs.get"
	case svc == "network" && name == "security-groups" && method == http.MethodPost:
		o = "sg.create"
	case svc == "network" && name == "security-group-rules" && method == http.MethodPost:
		o = "sgr.create"
	case svc == "network" && method == http.MethodDelete:
		o = name + ".delete"
	case svc == "network" && method == http.MethodPut:
		o = name + ".update"
	default:
		o = name + "." + strings.ToLower(method)
	}
	return svc, region, rest, o
}

// ServeHTTP implements the APIs.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	svc, region, rest, o := op(r.Method, r.URL.Path)
	body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	s.Mu.Lock()
	s.counts[o]++
	call := Call{Method: r.Method, Path: r.URL.Path, Op: o}
	user := ""
	if svc != "identity" && svc != "prices" {
		var ok bool
		if user, ok = s.Tokens[r.Header.Get("X-Auth-Token")]; !ok {
			call.Status = 401
			s.Calls = append(s.Calls, call)
			s.Mu.Unlock()
			writeErr(w, oserr{401, "error", "The request you have made requires authentication."}, "")
			return
		}
	}
	if q := s.Fail[o]; len(q) > 0 {
		f := q[0]
		s.Fail[o] = q[1:]
		call.Status = f.Status
		s.Calls = append(s.Calls, call)
		s.Mu.Unlock()
		writeErr(w, oserr{f.Status, f.Kind, f.Message}, f.RetryAfter)
		return
	}
	if e := s.denied(user, svc, o, r.Method); e != nil {
		call.Status = e.status
		s.Calls = append(s.Calls, call)
		s.Mu.Unlock()
		writeErr(w, *e, "")
		return
	}
	var (
		status  int
		out     any
		e       *oserr
		headers map[string]string
		run     func()
	)
	switch svc {
	case "identity":
		status, out, headers, e = s.auth(body)
	case "prices":
		s.Mu.Unlock()
		s.prices(w, r, region)
		s.Mu.Lock()
		call.Status = 200
		s.Calls = append(s.Calls, call)
		s.Mu.Unlock()
		return
	case "compute":
		status, out, e, run = s.compute(r, region, rest, o, body)
	case "network":
		status, out, e = s.network(r, region, rest, o, body)
	case "image":
		status, out, e = s.image(r, region, rest)
	default:
		e = &oserr{404, "itemNotFound", "no such API"}
	}
	lose := s.Lose[o] > 0
	if lose {
		s.Lose[o]--
	}
	call.Status = status
	if e != nil {
		call.Status = e.status
	}
	s.Calls = append(s.Calls, call)
	s.Mu.Unlock()
	if run != nil {
		run()
	}
	if lose {
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				_ = c.Close()
				return
			}
		}
		writeErr(w, oserr{504, "", "lost"}, "")
		return
	}
	if e != nil {
		writeErr(w, *e, "")
		return
	}
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	writeJSON(w, status, out)
}

// denied applies the fixture users' roles.
func (s *Server) denied(user, svc, o, method string) *oserr {
	write := method != http.MethodGet
	switch {
	case user == ReadOnlyUser && write && svc != "identity":
		return &oserr{403, "forbidden", "Policy doesn't allow " + o + " to be performed."}
	case user == NoSecurityUser && (o == "sg.create" || o == "sgr.create" || o == "security-groups.delete" || o == "security-group-rules.delete"):
		return &oserr{403, "forbidden", "rule:create_security_group is disallowed by policy"}
	}
	return nil
}

// ---- Keystone ----

func (s *Server) auth(body []byte) (int, any, map[string]string, *oserr) {
	var req struct {
		Auth struct {
			Identity struct {
				Methods  []string `json:"methods"`
				Password struct {
					User struct {
						Name     string `json:"name"`
						Password string `json:"password"`
						Domain   struct {
							ID string `json:"id"`
						} `json:"domain"`
					} `json:"user"`
				} `json:"password"`
			} `json:"identity"`
			Scope struct {
				Project struct {
					ID string `json:"id"`
				} `json:"project"`
			} `json:"scope"`
		} `json:"auth"`
	}
	if json.Unmarshal(body, &req) != nil || !slices.Contains(req.Auth.Identity.Methods, "password") {
		return 0, nil, nil, &oserr{400, "error", "Expecting to find identity in auth."}
	}
	u := req.Auth.Identity.Password.User
	if (u.Name != User && u.Name != NoSecurityUser && u.Name != ReadOnlyUser) || u.Password != Password || u.Domain.ID != "default" ||
		req.Auth.Scope.Project.ID != ProjectID {
		return 0, nil, nil, &oserr{401, "error", "The request you have made requires authentication."}
	}
	tok := "gAAAAAmock" + newID()
	s.Tokens[tok] = u.Name
	roles := []map[string]string{{"name": "compute_operator"}, {"name": "network_operator"}, {"name": "network_security_operator"}, {"name": "image_operator"}}
	if u.Name == ReadOnlyUser {
		roles = []map[string]string{{"name": "infrastructure_supervisor"}}
	}
	base := strings.TrimSuffix(s.URL, "/")
	var catalog []map[string]any
	for _, svc := range []struct{ typ, path string }{{"compute", "/compute/%s/v2.1"}, {"network", "/network/%s"}, {"image", "/image/%s"},
		{"object-store", "/storage/%s"}} {
		var eps []map[string]string
		for _, r := range s.Regions {
			u := base + fmt.Sprintf(svc.path, r.Name)
			if r.Endpoint != "" {
				u = r.Endpoint
			}
			eps = append(eps, map[string]string{"url": u, "interface": "public", "region": r.Name, "region_id": r.Name, "id": newID()},
				map[string]string{"url": "http://10.0.0.1/internal", "interface": "internal", "region": r.Name, "region_id": r.Name, "id": newID()})
		}
		catalog = append(catalog, map[string]any{"type": svc.typ, "name": svc.typ, "endpoints": eps})
	}
	out := map[string]any{"token": map[string]any{"methods": []string{"password"}, "roles": roles,
		"project":    map[string]any{"id": ProjectID, "name": "eridian-mock", "domain": map[string]string{"id": "default"}},
		"user":       map[string]any{"name": u.Name, "id": "u" + ProjectID},
		"expires_at": time.Now().Add(24 * time.Hour).UTC().Format("2006-01-02T15:04:05.000000Z"), "catalog": catalog}}
	return 201, out, map[string]string{"X-Subject-Token": tok}, nil
}

func (s *Server) region(name string) (Region, bool) {
	for _, r := range s.Regions {
		if r.Name == name {
			return r, true
		}
	}
	return Region{}, false
}

// ---- Nova ----

var keypairNameRe = regexp.MustCompile(`^[A-Za-z0-9 _.-]{1,255}$`)

func (s *Server) flavorByRef(ref string) (Flavor, bool) {
	for _, f := range s.Flavors {
		if f.ID == ref || f.Name == ref {
			return f, true
		}
	}
	return Flavor{}, false
}

func (s *Server) serverJSON(v *Srv) map[string]any {
	addrs := map[string]any{}
	if v.IPv4 != "" {
		addrs["Ext-Net"] = []map[string]any{{"addr": v.IPv4, "version": 4, "OS-EXT-IPS:type": "fixed"}, {"addr": v.IPv6, "version": 6, "OS-EXT-IPS:type": "fixed"}}
	}
	var task any
	if v.Status == "BUILD" {
		task = "scheduling"
		if v.polls > 0 {
			task = "spawning"
		}
	}
	out := map[string]any{"id": v.ID, "name": v.Name, "status": v.Status, "metadata": v.Metadata, "addresses": addrs, "OS-EXT-STS:task_state": task,
		"flavor": map[string]string{"id": v.Flavor}, "image": map[string]string{"id": v.Image}}
	if v.Fault != "" {
		out["fault"] = map[string]any{"code": 500, "message": v.Fault}
	}
	return out
}

// advance moves a server along on a read: BUILD -> ACTIVE (or ERROR for
// sold-out flavors), deleted -> gone.
func (s *Server) advance(v *Srv) func() {
	switch {
	case v.Deleted:
		v.delPolls++
	case v.Status == "BUILD":
		if s.SoldOut[v.Flavor] {
			v.Status, v.Fault = "ERROR", "No valid host was found. There are not enough hosts available."
			return nil
		}
		v.polls++
		if v.polls > s.BuildPolls {
			s.nextIP++
			v.IPv4 = fmt.Sprintf("51.75.%d.%d", 10+s.nextIP/200, 10+s.nextIP%200)
			v.IPv6 = fmt.Sprintf("2001:41d0:304:%x::%x", 0x100+s.nextIP, s.nextIP)
			pt := &Port{ID: newID(), Region: v.Region, NetworkID: "ext-net-" + v.Region, DeviceID: v.ID, DeviceOwner: "compute:nova",
				Groups: v.RequestedGroups, PortSecurity: true, IPv4: v.IPv4, IPv6: v.IPv6}
			if s.IgnoreGroups || len(pt.Groups) == 0 {
				pt.Groups = []string{s.defaultGroup(v.Region)}
			}
			s.Ports[pt.ID] = pt
			v.PortID = pt.ID
			v.Status = "ACTIVE"
			for _, g := range pt.Groups {
				if g == s.defaultGroup(v.Region) {
					// Card B11: on purpose with the default group and the
					// server's own firewall in its first-boot data.
					if v.Metadata["eridian-filter"] == "host" && strings.Contains(v.UserData, "table inet eridian {") &&
						strings.Contains(v.UserData, "policy drop;") {
						v.HostFirewall = true
					} else {
						v.UnfilteredBoot = true
					}
				}
			}
			if s.OnRun != nil {
				snap := *v
				return func() {
					console := s.OnRun(snap)
					s.Mu.Lock()
					v.Console = console
					s.Mu.Unlock()
				}
			}
		}
	}
	return nil
}

func (s *Server) defaultGroup(region string) string {
	for _, g := range s.Groups {
		if g.Region == region && g.Name == DefaultGroup {
			return g.ID
		}
	}
	return ""
}

func (s *Server) groupRef(region, ref string) (string, bool) {
	if g, ok := s.Groups[ref]; ok && g.Region == region {
		return g.ID, true
	}
	var found []string
	for _, g := range s.Groups {
		if g.Region == region && g.Name == ref {
			found = append(found, g.ID)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return "", false
}

func (s *Server) live(region string) int {
	n := 0
	for _, v := range s.Servers {
		if !v.Deleted && v.Region == region {
			n++
		}
	}
	return n
}

func (s *Server) compute(r *http.Request, region, rest, o string, body []byte) (int, any, *oserr, func()) {
	if _, ok := s.region(region); !ok {
		return 0, nil, &oserr{404, "itemNotFound", "no such region"}, nil
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	switch o {
	case "flavors.get":
		var list []map[string]any
		for _, f := range s.Flavors {
			list = append(list, map[string]any{"id": f.ID, "name": f.Name, "vcpus": f.VCPUs, "ram": f.RAM, "disk": f.Disk,
				"OS-FLV-DISABLED:disabled": f.Disabled, "os-flavor-access:is_public": !f.Private, "OS-FLV-EXT-DATA:ephemeral": 0})
		}
		if r.URL.Query().Get("limit") == "1" && len(list) > 1 {
			list = list[:1]
		}
		return 200, map[string]any{"flavors": list}, nil, nil
	case "servers.list":
		var list []map[string]any
		var runs []func()
		nameRe := (*regexp.Regexp)(nil)
		if n := r.URL.Query().Get("name"); n != "" {
			var err error
			if nameRe, err = regexp.Compile(n); err != nil {
				return 0, nil, &oserr{400, "badRequest", "bad name filter"}, nil
			}
		}
		ids := make([]string, 0, len(s.Servers))
		for id := range s.Servers {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			v := s.Servers[id]
			if v.Region != region || (v.Deleted && v.delPolls > s.DeletePolls) {
				continue
			}
			if nameRe != nil && !nameRe.MatchString(v.Name) {
				continue
			}
			if run := s.advance(v); run != nil {
				runs = append(runs, run)
			}
			j := s.serverJSON(v)
			if v.Deleted {
				j["status"] = "DELETED"
			}
			list = append(list, j)
		}
		return 200, map[string]any{"servers": list}, nil, chain(runs)
	case "servers.get":
		v, ok := s.Servers[parts[1]]
		if !ok || v.Region != region || (v.Deleted && v.delPolls >= s.DeletePolls) {
			if ok && v.Deleted {
				v.delPolls++
			}
			return 0, nil, &oserr{404, "itemNotFound", "Instance " + parts[1] + " could not be found."}, nil
		}
		run := s.advance(v)
		j := s.serverJSON(v)
		if v.Deleted {
			j["status"] = "DELETED"
		}
		return 200, map[string]any{"server": j}, nil, run
	case "servers.create":
		var req struct {
			Server struct {
				Name      string              `json:"name"`
				ImageRef  string              `json:"imageRef"`
				FlavorRef string              `json:"flavorRef"`
				Networks  []map[string]string `json:"networks"`
				Groups    []map[string]string `json:"security_groups"`
				UserData  string              `json:"user_data"`
				Metadata  map[string]string   `json:"metadata"`
				KeyName   string              `json:"key_name"`
			} `json:"server"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return 0, nil, &oserr{400, "badRequest", "Invalid input for field/attribute server."}, nil
		}
		q := req.Server
		f, ok := s.flavorByRef(q.FlavorRef)
		if !ok {
			return 0, nil, &oserr{400, "badRequest", "Flavor " + q.FlavorRef + " could not be found."}, nil
		}
		if len(q.UserData) > UserDataLimit {
			return 0, nil, &oserr{400, "badRequest", "User data too large."}, nil
		}
		ud, err := base64.StdEncoding.DecodeString(q.UserData)
		if err != nil {
			return 0, nil, &oserr{400, "badRequest", "User data needs to be valid base 64."}, nil
		}
		for k, v := range q.Metadata {
			if len(k) > 255 || len(v) > 255 {
				return 0, nil, &oserr{400, "badRequest", "Metadata property key or value greater than 255 characters"}, nil
			}
		}
		if len(q.Networks) != 1 || q.Networks[0]["uuid"] != "ext-net-"+region {
			return 0, nil, &oserr{400, "badRequest", "Network could not be found."}, nil
		}
		var groups []string
		for _, g := range q.Groups {
			id, ok := s.groupRef(region, g["name"])
			if !ok {
				return 0, nil, &oserr{400, "badRequest", "Security group " + g["name"] + " not found for project " + ProjectID + "."}, nil
			}
			groups = append(groups, id)
		}
		if s.ServerLimit > 0 && s.live(region) >= s.ServerLimit {
			return 0, nil, &oserr{403, "forbidden", fmt.Sprintf("Quota exceeded for instances: Requested 1, but already used %d of %d instances", s.ServerLimit, s.ServerLimit)}, nil
		}
		v := &Srv{ID: newID(), Name: q.Name, Region: region, Status: "BUILD", Flavor: f.ID, Image: q.ImageRef, Metadata: cloneMap(q.Metadata),
			UserData: string(ud), RequestedGroups: groups}
		s.Servers[v.ID] = v
		return 202, map[string]any{"server": map[string]any{"id": v.ID, "adminPass": "MockAdminPass" + v.ID[:4], "security_groups": q.Groups}}, nil, nil
	case "servers.delete":
		v, ok := s.Servers[parts[1]]
		if !ok || v.Region != region || v.Deleted {
			return 0, nil, &oserr{404, "itemNotFound", "Instance could not be found."}, nil
		}
		v.Deleted = true
		if !s.LeavePorts {
			delete(s.Ports, v.PortID)
		} else if pt := s.Ports[v.PortID]; pt != nil {
			pt.DeviceOwner = "compute:nova" // left behind, still pointing at the server
		}
		return 204, nil, nil, nil
	case "servers.action":
		v, ok := s.Servers[parts[1]]
		if !ok || v.Region != region || v.Deleted {
			return 0, nil, &oserr{404, "itemNotFound", "Instance could not be found."}, nil
		}
		var act map[string]json.RawMessage
		_ = json.Unmarshal(body, &act)
		switch {
		case act["os-getConsoleOutput"] != nil:
			out := v.Console
			if s.ConsoleHidden {
				out = ""
			}
			return 200, map[string]any{"output": out}, nil, nil
		case act["os-stop"] != nil:
			v.Status = "SHUTOFF"
			return 202, nil, nil, nil
		}
		return 0, nil, &oserr{400, "badRequest", "unsupported action"}, nil
	case "keypairs.create":
		var req struct {
			Keypair struct {
				Name      string `json:"name"`
				PublicKey string `json:"public_key"`
			} `json:"keypair"`
		}
		if json.Unmarshal(body, &req) != nil || !keypairNameRe.MatchString(req.Keypair.Name) {
			return 0, nil, &oserr{400, "badRequest", "Keypair data is invalid: Keypair name contains unsafe characters"}, nil
		}
		if !strings.HasPrefix(req.Keypair.PublicKey, "ssh-ed25519 ") {
			return 0, nil, &oserr{400, "badRequest", "Keypair data is invalid: failed to generate fingerprint"}, nil
		}
		if _, dup := s.Keypairs[req.Keypair.Name]; dup {
			return 0, nil, &oserr{409, "conflictingRequest", "Key pair '" + req.Keypair.Name + "' already exists."}, nil
		}
		k := &Keypair{Name: req.Keypair.Name, PublicKey: req.Keypair.PublicKey, CreatedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000000")}
		s.Keypairs[k.Name] = k
		return 200, map[string]any{"keypair": map[string]any{"name": k.Name, "public_key": k.PublicKey}}, nil, nil
	case "keypairs.get":
		k, ok := s.Keypairs[parts[1]]
		if !ok {
			return 0, nil, &oserr{404, "itemNotFound", "Keypair " + parts[1] + " not found."}, nil
		}
		return 200, map[string]any{"keypair": map[string]any{"name": k.Name, "public_key": k.PublicKey, "created_at": k.CreatedAt}}, nil, nil
	case "keypairs.delete":
		if _, ok := s.Keypairs[parts[1]]; !ok {
			return 0, nil, &oserr{404, "itemNotFound", "Keypair " + parts[1] + " not found."}, nil
		}
		delete(s.Keypairs, parts[1])
		return 202, nil, nil, nil
	case "os-keypairs.get":
		var list []map[string]any
		for _, k := range s.Keypairs {
			list = append(list, map[string]any{"keypair": map[string]string{"name": k.Name}})
		}
		return 200, map[string]any{"keypairs": list}, nil, nil
	}
	return 0, nil, &oserr{404, "itemNotFound", "unknown compute call " + o}, nil
}

func chain(runs []func()) func() {
	if len(runs) == 0 {
		return nil
	}
	return func() {
		for _, r := range runs {
			r()
		}
	}
}

// ---- Neutron ----

func (s *Server) groupJSON(g *Group) map[string]any {
	rules := make([]*Rule, len(g.Rules))
	copy(rules, g.Rules)
	return map[string]any{"id": g.ID, "name": g.Name, "description": g.Description, "created_at": g.CreatedAt, "security_group_rules": rules}
}

// groupUse counts the region's security groups and their rules (the
// quota's "used"; Neutron counts the default group and its rules too).
func (s *Server) groupUse(region string) (groups, rules int) {
	for _, g := range s.Groups {
		if g.Region == region {
			groups++
			rules += len(g.Rules)
		}
	}
	return groups, rules
}

func (s *Server) network(r *http.Request, region, rest, o string, body []byte) (int, any, *oserr) {
	reg, ok := s.region(region)
	if !ok {
		return 0, nil, &oserr{404, "NotFound", "no such region"}
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	q := r.URL.Query()
	switch o {
	case "extensions.get":
		ext := []map[string]string{{"alias": "port-security"}, {"alias": "standard-attr-tag"}, {"alias": "security-groups-remote-address-group"}}
		if !reg.NoSecurityGroups {
			ext = append(ext, map[string]string{"alias": "security-group"})
		}
		return 200, map[string]any{"extensions": ext}, nil
	case "networks.get":
		n := map[string]any{"id": "ext-net-" + region, "name": "Ext-Net", "router:external": true, "status": "ACTIVE", "port_security_enabled": !reg.PortSecurityOff}
		other := map[string]any{"id": "private-" + region, "name": "my-vrack", "router:external": false}
		list := []map[string]any{n, other}
		if q.Get("router:external") == "true" {
			list = list[:1]
		}
		return 200, map[string]any{"networks": list}, nil
	case "security-groups.get":
		if len(parts) == 2 {
			g, ok := s.Groups[parts[1]]
			if !ok || g.Region != region {
				return 0, nil, &oserr{404, "SecurityGroupNotFound", "Security group could not be found."}
			}
			return 200, map[string]any{"security_group": s.groupJSON(g)}, nil
		}
		var list []map[string]any
		ids := make([]string, 0, len(s.Groups))
		for id := range s.Groups {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			g := s.Groups[id]
			if g.Region != region || (q.Get("name") != "" && g.Name != q.Get("name")) {
				continue
			}
			list = append(list, s.groupJSON(g))
		}
		return 200, map[string]any{"security_groups": list}, nil
	case "quotas.get":
		if len(parts) != 3 || parts[1] != ProjectID || parts[2] != "details.json" {
			return 0, nil, &oserr{404, "NotFound", "no such quota"}
		}
		groups, rules := s.groupUse(region)
		use := func(limit *int, used int) map[string]int {
			l := -1
			if limit != nil {
				l = *limit
			}
			return map[string]int{"limit": l, "used": used, "reserved": 0}
		}
		ports := 0
		for _, pt := range s.Ports {
			if pt.Region == region {
				ports++
			}
		}
		return 200, map[string]any{"quota": map[string]any{"security_group": use(reg.GroupQuota, groups),
			"security_group_rule": use(reg.RuleQuota, rules), "port": use(nil, ports)}}, nil
	case "sg.create":
		var req struct {
			SG struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"security_group"`
		}
		if json.Unmarshal(body, &req) != nil || req.SG.Name == "" {
			return 0, nil, &oserr{400, "BadRequest", "Invalid input"}
		}
		if groups, _ := s.groupUse(region); reg.GroupQuota != nil && groups >= *reg.GroupQuota {
			return 0, nil, &oserr{409, "OverQuota", "Quota exceeded for resources: ['security_group']."}
		}
		g := s.newGroup(region, req.SG.Name, req.SG.Description, false)
		return 201, map[string]any{"security_group": s.groupJSON(g)}, nil
	case "security-groups.delete":
		g, ok := s.Groups[parts[1]]
		if !ok || g.Region != region {
			return 0, nil, &oserr{404, "SecurityGroupNotFound", "Security group could not be found."}
		}
		for _, pt := range s.Ports {
			if slices.Contains(pt.Groups, g.ID) {
				return 0, nil, &oserr{409, "SecurityGroupInUse", "Security Group " + g.ID + " in use."}
			}
		}
		delete(s.Groups, g.ID)
		return 204, nil, nil
	case "sgr.create":
		var req struct {
			Rule Rule `json:"security_group_rule"`
		}
		if json.Unmarshal(body, &req) != nil {
			return 0, nil, &oserr{400, "BadRequest", "Invalid input"}
		}
		g, ok := s.Groups[req.Rule.GroupID]
		if !ok || g.Region != region {
			return 0, nil, &oserr{404, "SecurityGroupNotFound", "Security group could not be found."}
		}
		if req.Rule.Direction != "ingress" && req.Rule.Direction != "egress" || (req.Rule.Ethertype != "IPv4" && req.Rule.Ethertype != "IPv6") {
			return 0, nil, &oserr{400, "BadRequest", "Invalid rule"}
		}
		if req.Rule.Prefix != "" && strings.Contains(req.Rule.Prefix, ":") != (req.Rule.Ethertype == "IPv6") {
			return 0, nil, &oserr{400, "BadRequest", "Conflicting value ethertype " + req.Rule.Ethertype + " for CIDR " + req.Rule.Prefix}
		}
		nr := req.Rule
		if nr.Prefix == "0.0.0.0/0" || nr.Prefix == "::/0" {
			nr.Prefix = "" // as Neutron stores "any"
		}
		for _, x := range g.Rules {
			if x.Direction == nr.Direction && x.Ethertype == nr.Ethertype && x.Protocol == nr.Protocol && eqp(x.PortMin, nr.PortMin) &&
				eqp(x.PortMax, nr.PortMax) && x.Prefix == nr.Prefix {
				return 0, nil, &oserr{409, "SecurityGroupRuleExists", "Security group rule already exists. Rule id is " + x.ID + "."}
			}
		}
		if _, rules := s.groupUse(region); reg.RuleQuota != nil && rules >= *reg.RuleQuota {
			return 0, nil, &oserr{409, "OverQuota", "Quota exceeded for resources: ['security_group_rule']."}
		}
		nr.ID = newID()
		g.Rules = append(g.Rules, &nr)
		return 201, map[string]any{"security_group_rule": nr}, nil
	case "security-group-rules.delete":
		for _, g := range s.Groups {
			for i, x := range g.Rules {
				if x.ID == parts[1] {
					g.Rules = append(g.Rules[:i], g.Rules[i+1:]...)
					return 204, nil, nil
				}
			}
		}
		return 0, nil, &oserr{404, "SecurityGroupRuleNotFound", "Security group rule could not be found."}
	case "ports.get":
		var list []map[string]any
		for _, pt := range s.Ports {
			if pt.Region != region || (q.Get("device_id") != "" && pt.DeviceID != q.Get("device_id")) {
				continue
			}
			list = append(list, map[string]any{"id": pt.ID, "network_id": pt.NetworkID, "device_id": pt.DeviceID, "device_owner": pt.DeviceOwner,
				"security_groups": pt.Groups, "port_security_enabled": pt.PortSecurity})
		}
		return 200, map[string]any{"ports": list}, nil
	case "ports.update":
		pt, ok := s.Ports[parts[1]]
		if !ok || pt.Region != region {
			return 0, nil, &oserr{404, "PortNotFound", "Port could not be found."}
		}
		var req struct {
			Port struct {
				Groups []string `json:"security_groups"`
			} `json:"port"`
		}
		if json.Unmarshal(body, &req) != nil {
			return 0, nil, &oserr{400, "BadRequest", "Invalid input"}
		}
		for _, g := range req.Port.Groups {
			if _, ok := s.Groups[g]; !ok {
				return 0, nil, &oserr{404, "SecurityGroupNotFound", "Security group " + g + " does not exist"}
			}
		}
		pt.Groups = req.Port.Groups
		return 200, map[string]any{"port": map[string]any{"id": pt.ID, "security_groups": pt.Groups}}, nil
	case "ports.delete":
		if _, ok := s.Ports[parts[1]]; !ok {
			return 0, nil, &oserr{404, "PortNotFound", "Port could not be found."}
		}
		delete(s.Ports, parts[1])
		return 204, nil, nil
	}
	return 0, nil, &oserr{404, "NotFound", "unknown network call " + o}
}

func eqp(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ---- Glance ----

func (s *Server) imageJSON(im Image) map[string]any {
	owner := "ovh-public-0000000000000000000000"
	if im.Visibility == "private" {
		owner = ProjectID
	}
	out := map[string]any{"id": im.ID, "name": im.Name, "status": "active", "visibility": im.Visibility, "owner": owner,
		"os_type": im.OSType, "architecture": im.Arch, "tags": im.Tags, "min_disk": 0, "min_ram": 0}
	if out["tags"] == nil {
		out["tags"] = []string{}
	}
	if im.Distro != "" {
		out["os_distro"], out["os_version"] = im.Distro, im.Version
	}
	return out
}

func (s *Server) image(r *http.Request, region, rest string) (int, any, *oserr) {
	if _, ok := s.region(region); !ok {
		return 0, nil, &oserr{404, "itemNotFound", "no such region"}
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if parts[0] != "images" || r.Method != http.MethodGet {
		return 0, nil, &oserr{404, "itemNotFound", "unknown image call"}
	}
	if len(parts) == 2 {
		for _, im := range s.Images {
			if im.ID == parts[1] {
				return 200, s.imageJSON(im), nil
			}
		}
		return 0, nil, &oserr{404, "itemNotFound", "No image found with ID " + parts[1]}
	}
	// Two pages of 4 to exercise the next link.
	start := 0
	if m := r.URL.Query().Get("marker"); m != "" {
		for i, im := range s.Images {
			if im.ID == m {
				start = i + 1
			}
		}
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 4 {
		limit = 4
	}
	end := min(start+limit, len(s.Images))
	var list []map[string]any
	for _, im := range s.Images[start:end] {
		list = append(list, s.imageJSON(im))
	}
	out := map[string]any{"images": list, "first": "/v2/images"}
	if end < len(s.Images) {
		out["next"] = "/v2/images?marker=" + s.Images[end-1].ID + "&limit=" + strconv.Itoa(limit)
	}
	return 200, out, nil
}

// ---- price catalog ----

// Hourly prices of the mock catalog (1e-8 currency units per hour).
var HourlyPrices = map[string]int64{
	"b3-8.consumption": 5120000, "b3-8.consumption.3AZ": 5600000, "b3-8.consumption.LZ.EU": 5120000,
	"b3-16.consumption": 10240000, "b3-16.consumption.3AZ": 11200000,
	"d2-2.consumption":  990000,  // US form: intervalUnit none + PT1H
	"r3-16.consumption": 4500000, // only monthly in the 3-AZ form below
	"l4-90.consumption": 75000000,
}

func (s *Server) prices(w http.ResponseWriter, r *http.Request, host string) {
	sub := r.URL.Query().Get("ovhSubsidiary")
	if !slices.Contains(Areas[host], sub) {
		writeJSON(w, 400, map[string]any{"class": "Client::BadRequest", "message": "invalid ovhSubsidiary"})
		return
	}
	cur := Currencies[sub]
	if cur == "" {
		cur = "EUR"
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	io.WriteString(w, `{"catalogId":1,"locale":`)
	_ = enc.Encode(map[string]any{"currencyCode": cur, "subsidiary": sub, "taxRate": 20})
	io.WriteString(w, `,"planFamilies":[{"name":"project"}],"plans":[`)
	_ = enc.Encode(map[string]any{"planCode": "project.2018", "product": "publiccloud-project", "addonFamilies": []map[string]any{
		{"name": "instance", "addons": []string{"b3-8.consumption", "b3-8.monthly.postpaid"}}}, "configurations": []map[string]any{{"name": "infrastructure", "values": []string{"production"}}}})
	io.WriteString(w, `],"addons":[`)
	hour := func(price int64) []map[string]any {
		return []map[string]any{{"capacities": []string{"consumption"}, "commitment": 0, "interval": 1, "intervalUnit": "hour", "price": price,
			"mode": "default", "phase": 0, "type": "consumption", "description": "hourly prices"}}
	}
	blob := func(name, os string, gpu map[string]any) map[string]any {
		tech := map[string]any{"name": name, "os": map[string]string{"family": os}, "cpu": map[string]any{"cores": 2}}
		if gpu != nil {
			tech["gpu"] = gpu
		}
		return map[string]any{"commercial": map[string]any{"name": name, "price": map[string]any{"interval": "PT1H", "precision": 4, "unit": "h"}}, "technical": tech}
	}
	first := true
	add := func(v any) {
		if !first {
			io.WriteString(w, ",")
		}
		first = false
		_ = enc.Encode(v)
	}
	codes := make([]string, 0, len(HourlyPrices))
	for c := range HourlyPrices {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	for _, code := range codes {
		name, _, _ := strings.Cut(code, ".")
		a := map[string]any{"planCode": code, "invoiceName": name, "product": "publiccloud-instance", "pricingType": "consumption",
			"pricings": hour(HourlyPrices[code]), "blobs": blob(name, "linux", nil), "configurations": []any{}}
		if name == "l4-90" {
			a["blobs"] = blob(name, "linux", map[string]any{"model": "L4", "number": 1})
		}
		if code == "d2-2.consumption" {
			p := hour(HourlyPrices[code])
			p[0]["interval"], p[0]["intervalUnit"] = 0, "none"
			a["pricings"] = p
		}
		add(a)
	}
	// Ambiguous (two hourly prices), Windows, monthly commitments and
	// unrelated products.
	add(map[string]any{"planCode": "c3-4.consumption", "product": "publiccloud-instance", "pricings": append(hour(2000000), hour(2500000)...), "blobs": blob("c3-4", "linux", nil)})
	add(map[string]any{"planCode": "win-b2-7.consumption", "product": "publiccloud-instance", "pricings": hour(9000000), "blobs": blob("win-b2-7", "windows", nil)})
	add(map[string]any{"planCode": "b3-8.monthly.postpaid", "product": "publiccloud-instance", "blobs": blob("b3-8", "linux", nil),
		"pricings": []map[string]any{{"capacities": []string{"renew"}, "commitment": 0, "interval": 1, "intervalUnit": "month", "price": 2700000000, "type": "rental"}}})
	add(map[string]any{"planCode": "r3-16.consumption.3AZ", "product": "publiccloud-instance", "blobs": blob("r3-16", "linux", nil),
		"pricings": []map[string]any{{"capacities": []string{"consumption"}, "commitment": 0, "interval": 1, "intervalUnit": "month", "price": 3300000000, "type": "consumption"}}})
	for i := 0; i < 3000; i++ { // bulk the catalog up like the real one
		add(map[string]any{"planCode": fmt.Sprintf("databases.mock-%d.hour.consumption", i), "product": "publiccloud-databases",
			"pricings": hour(int64(1000 + i)), "blobs": map[string]any{"commercial": map[string]any{"name": "db", "brick": strings.Repeat("x", 200)}}})
	}
	io.WriteString(w, `],"products":[`)
	_ = enc.Encode(map[string]any{"name": "publiccloud-instance", "description": "Public Cloud Instance", "blobs": nil})
	io.WriteString(w, `]}`)
}

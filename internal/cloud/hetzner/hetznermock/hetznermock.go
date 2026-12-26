// Package hetznermock is an in-process stand-in for the Hetzner Cloud API
// the Hetzner adapter calls (card B1): it requires the bearer token, keeps
// servers, firewalls, primary IPs, SSH keys and actions in memory,
// enforces unique names per project (servers, firewalls, SSH keys) like
// the real API, applies firewalls asynchronously (pending, then applied),
// and injects rate limits, lost responses, limit and sold-out errors and
// read-only tokens. Nothing reaches Hetzner.
//
// It is shared by the adapter's tests (internal/cloud/hetzner) and the
// browser fixture (tools/cloudfixture -mock-apis, wired by card B7). It
// must never be imported by the shipped binary and does not import the
// adapter (CS8 rule).
package hetznermock

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// API facts the mock checks requests against. The adapter's tests assert
// they equal the adapter's own.
const (
	TokenLabel     = "eridian-token"
	HeldLabel      = "eridian-held"
	ManagedLabel   = "eridian-managed"
	NoLoginKeyName = "eridian-no-root-login"
	UserDataLimit  = 32 << 10
	// Token is the fixture token the mock accepts (64 letters/digits,
	// never a real one).
	Token = "MockHetznerToken0000000000000000000000000000000000000000000000AB"
	// ReadOnlyToken is accepted for reads only (403 forbidden on writes).
	ReadOnlyToken = "MockHetznerReadOnly0000000000000000000000000000000000000000000CD"
)

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidServerName reports whether n is a valid server name (RFC 1123
// label, the form the mock accepts).
func ValidServerName(n string) bool { return nameRe.MatchString(n) }

// Fail is a queued failure answer.
type Fail struct {
	Status     int
	Code       string
	Message    string
	RetryAfter string
}

// Rule is a firewall rule.
type Rule struct {
	Description string   `json:"description,omitempty"`
	Direction   string   `json:"direction"`
	Protocol    string   `json:"protocol"`
	Port        string   `json:"port,omitempty"`
	SourceIPs   []string `json:"source_ips"`
}

// Firewall is a project firewall.
type Firewall struct {
	ID     int64
	Name   string
	Labels map[string]string
	Rules  []Rule
}

// FirewallState is one firewall on a server.
type FirewallState struct {
	ID     int64
	Status string // pending, applied
	polls  int
}

// PrimaryIP is a primary IP.
type PrimaryIP struct {
	ID         int64
	Type       string // ipv4, ipv6
	IP         string
	AutoDelete bool
	Assignee   int64 // server ID, 0 = unassigned
	Location   string
}

// Srv is a server.
type Srv struct {
	ID         int64
	Name       string
	Status     string // initializing, off, starting, running, deleting
	Location   string
	Type       string
	Image      string
	Labels     map[string]string
	UserData   string
	SSHKeys    []int64
	IPv4, IPv6 int64 // primary IP IDs
	Firewalls  []*FirewallState
	// StartAfterCreate as requested; UnfilteredStart is set when the
	// server was powered on while a firewall was still pending (the
	// adapter must never let that happen).
	StartAfterCreate bool
	UnfilteredStart  bool
	Deleted          bool
	createAction     int64
}

// Action is an asynchronous task.
type Action struct {
	ID       int64
	Command  string
	Status   string
	polls    int
	failCode string
	onDone   func()
}

// Call is one request as logged (no token, no bodies).
type Call struct {
	Method, Path, Op string
	Status           int
}

// ServerType is a catalog entry.
type ServerType struct {
	Name, CPUType, Arch, Storage string
	Cores                        int
	MemoryGB, DiskGB             float64
	// Prices per location: monthly net and gross (decimal strings) and
	// included traffic (bytes).
	Prices map[string][3]string
	// Unavailable lists locations where the type is sold out
	// (locations[].available false); Deprecated maps a location to its
	// unavailable_after date.
	Unavailable map[string]bool
	Deprecated  map[string]string
}

// Image is a catalog image.
type Image struct {
	ID                  int64
	Type, Name, Flavor  string
	Version, Arch, Desc string
	Labels              map[string]string
}

// Server is the mock API. Exported fields may be changed under Mu.
type Server struct {
	Mu sync.Mutex

	// Currency of the project owner's account (GET /pricing).
	Currency  string
	Locations []string
	Types     []ServerType
	Images    []Image
	// PrimaryIPPrices per location: monthly net of ipv4 and ipv6.
	PrimaryIPPrices map[string][2]string

	Servers map[int64]*Srv
	FWs     map[int64]*Firewall
	IPs     map[int64]*PrimaryIP
	Keys    map[int64]map[string]any
	Actions map[int64]*Action
	Calls   []Call
	NextID  int64
	nextIP  int

	// Fail queues failures per operation ("servers.create",
	// "servers.get", "firewalls.create", ...). Lose drops the response of
	// the next n requests of an operation after doing them (the client
	// sees a broken connection).
	Fail map[string][]Fail
	Lose map[string]int
	// ActionPolls: polls before an action succeeds (0: done at once).
	// FirewallPolls: server GETs before an applied-at-create firewall
	// turns from pending to applied.
	ActionPolls   int
	FirewallPolls int
	// ActionFail makes the next action of a command fail with a code
	// (for example "create_server": "resource_unavailable").
	ActionFail map[string]string
	// KeepIPsOnDelete leaves auto-delete primary IPs behind (to test
	// the adapter's cleanup of leftovers).
	KeepIPsOnDelete bool
	// ServerLimit is the project's server limit (0: none); a create
	// beyond it fails with 403 resource_limit_exceeded.
	ServerLimit int
	// OnRun is called (without Mu) when a server is powered on.
	OnRun  func(s Srv, ipv4 string)
	counts map[string]int
}

// New returns a mock with the default catalog (Catalog).
func New() *Server {
	s := &Server{Servers: map[int64]*Srv{}, FWs: map[int64]*Firewall{}, IPs: map[int64]*PrimaryIP{}, Keys: map[int64]map[string]any{},
		Actions: map[int64]*Action{}, Fail: map[string][]Fail{}, Lose: map[string]int{}, ActionFail: map[string]string{},
		counts: map[string]int{}, NextID: 1000}
	Catalog(s)
	return s
}

// Catalog fills in the default catalog: six locations, EUR prices that
// differ by location, an arm type, a type sold out in nbg1, a type
// deprecated past its date, and Linux system images for both
// architectures.
func Catalog(s *Server) {
	s.Currency = "EUR"
	s.Locations = []string{"fsn1", "nbg1", "hel1", "ash", "hil", "sin"}
	eu := func(net, gross string) [3]string { return [3]string{net, gross, "21990232555520"} } // 20 TiB
	us := func(net, gross string) [3]string { return [3]string{net, gross, "1099511627776"} }  // 1 TiB
	s.Types = []ServerType{
		{Name: "cx23", CPUType: "shared", Arch: "x86", Storage: "local", Cores: 2, MemoryGB: 4, DiskGB: 40,
			Prices: map[string][3]string{"fsn1": eu("3.4900000000", "4.1531000000"), "nbg1": eu("3.4900000000", "4.1531000000"),
				"hel1": eu("3.4900000000", "4.1531000000")}},
		{Name: "cpx22", CPUType: "shared", Arch: "x86", Storage: "local", Cores: 2, MemoryGB: 4, DiskGB: 80,
			Prices: map[string][3]string{"fsn1": eu("6.4900000000", "7.7231000000"), "nbg1": eu("6.4900000000", "7.7231000000"),
				"ash": us("7.9900000000", "7.9900000000"), "hil": us("7.9900000000", "7.9900000000"), "sin": us("9.4900000000", "9.4900000000")},
			Unavailable: map[string]bool{"nbg1": true}},
		{Name: "cax11", CPUType: "shared", Arch: "arm", Storage: "local", Cores: 2, MemoryGB: 4, DiskGB: 40,
			Prices: map[string][3]string{"fsn1": eu("3.7900000000", "4.5101000000"), "nbg1": eu("3.7900000000", "4.5101000000"),
				"hel1": eu("3.7900000000", "4.5101000000")}},
		{Name: "ccx13", CPUType: "dedicated", Arch: "x86", Storage: "local", Cores: 2, MemoryGB: 8, DiskGB: 80,
			Prices: map[string][3]string{"fsn1": eu("12.4900000000", "14.8631000000"), "ash": us("14.4900000000", "14.4900000000")}},
		{Name: "cx11", CPUType: "shared", Arch: "x86", Storage: "local", Cores: 1, MemoryGB: 2, DiskGB: 20,
			Prices:     map[string][3]string{"fsn1": eu("3.2900000000", "3.9151000000")},
			Deprecated: map[string]string{"fsn1": "2024-09-01T00:00:00Z"}},
	}
	s.Images = []Image{
		{ID: 161547269, Type: "system", Name: "ubuntu-24.04", Flavor: "ubuntu", Version: "24.04", Arch: "x86", Desc: "Ubuntu 24.04"},
		{ID: 161547270, Type: "system", Name: "ubuntu-24.04", Flavor: "ubuntu", Version: "24.04", Arch: "arm", Desc: "Ubuntu 24.04"},
		{ID: 114690387, Type: "system", Name: "debian-12", Flavor: "debian", Version: "12", Arch: "x86", Desc: "Debian 12"},
		{ID: 114690389, Type: "system", Name: "debian-12", Flavor: "debian", Version: "12", Arch: "arm", Desc: "Debian 12"},
		{ID: 120000001, Type: "system", Name: "rocky-9", Flavor: "rocky", Version: "9", Arch: "x86", Desc: "Rocky Linux 9"},
		{ID: 120000002, Type: "system", Name: "fedora-42", Flavor: "fedora", Version: "42", Arch: "x86", Desc: "Fedora 42"},
		{ID: 130000001, Type: "snapshot", Flavor: "ubuntu", Version: "24.04", Arch: "x86", Desc: "eridian-node 1.4.0",
			Labels: map[string]string{"eridian-image": "1.4.0"}},
	}
	s.PrimaryIPPrices = map[string][2]string{}
	for _, l := range s.Locations {
		s.PrimaryIPPrices[l] = [2]string{"0.5000000000", "0.0000000000"}
	}
}

// Count returns how often op was called.
func (s *Server) Count(op string) int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.counts[op]
}

// Live returns the servers that exist (not deleted).
func (s *Server) Live() []Srv {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var out []Srv
	for _, v := range s.Servers {
		if !v.Deleted {
			out = append(out, *v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// IPv4Of returns the IPv4 address of a server ("" when none).
func (s *Server) IPv4Of(id int64) string {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if v, ok := s.Servers[id]; ok {
		if ip, ok := s.IPs[v.IPv4]; ok {
			return ip.IP
		}
	}
	return ""
}

func (s *Server) id() int64 { s.NextID++; return s.NextID }

type herr struct {
	status int
	code   string
	msg    string
}

func writeErr(w http.ResponseWriter, e herr, retryAfter string) {
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": e.code, "message": e.msg}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

var (
	reServer   = regexp.MustCompile(`^/v1/servers/([0-9]+)$`)
	reSrvAct   = regexp.MustCompile(`^/v1/servers/([0-9]+)/actions/([a-z_]+)$`)
	reAction   = regexp.MustCompile(`^/v1/actions/([0-9]+)$`)
	reFirewall = regexp.MustCompile(`^/v1/firewalls/([0-9]+)$`)
	reFwAct    = regexp.MustCompile(`^/v1/firewalls/([0-9]+)/actions/([a-z_]+)$`)
	reKey      = regexp.MustCompile(`^/v1/ssh_keys/([0-9]+)$`)
	reIP       = regexp.MustCompile(`^/v1/primary_ips/([0-9]+)$`)
	reImage    = regexp.MustCompile(`^/v1/images/([0-9]+)$`)
)

// op names the operation of a request (for Fail/Lose/Count).
func op(method, path string) string {
	switch {
	case reSrvAct.MatchString(path):
		return "servers." + reSrvAct.FindStringSubmatch(path)[2]
	case reServer.MatchString(path):
		return map[string]string{"GET": "servers.get", "PUT": "servers.update", "DELETE": "servers.delete"}[method]
	case path == "/v1/servers":
		return map[string]string{"GET": "servers.list", "POST": "servers.create"}[method]
	case reAction.MatchString(path):
		return "actions.get"
	case reFwAct.MatchString(path):
		return "firewalls." + reFwAct.FindStringSubmatch(path)[2]
	case path == "/v1/firewalls":
		return map[string]string{"GET": "firewalls.list", "POST": "firewalls.create"}[method]
	case reFirewall.MatchString(path):
		return "firewalls.get"
	case path == "/v1/ssh_keys":
		return map[string]string{"GET": "ssh_keys.list", "POST": "ssh_keys.create"}[method]
	case reKey.MatchString(path):
		return map[string]string{"GET": "ssh_keys.get", "PUT": "ssh_keys.update", "DELETE": "ssh_keys.delete"}[method]
	case reIP.MatchString(path):
		return map[string]string{"GET": "primary_ips.get", "DELETE": "primary_ips.delete"}[method]
	case path == "/v1/primary_ips":
		return "primary_ips.list"
	case reImage.MatchString(path):
		return "images.get"
	}
	return strings.TrimPrefix(path, "/v1/") + "." + strings.ToLower(method)
}

// ServeHTTP implements the API under /v1.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o := op(r.Method, r.URL.Path)
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	s.Mu.Lock()
	s.counts[o]++
	call := Call{Method: r.Method, Path: r.URL.Path, Op: o}
	if tok != Token && tok != ReadOnlyToken {
		s.Calls = append(s.Calls, Call{Method: call.Method, Path: call.Path, Op: o, Status: 401})
		s.Mu.Unlock()
		writeErr(w, herr{401, "unauthorized", "unable to authenticate"}, "")
		return
	}
	if q := s.Fail[o]; len(q) > 0 {
		f := q[0]
		s.Fail[o] = q[1:]
		call.Status = f.Status
		s.Calls = append(s.Calls, call)
		s.Mu.Unlock()
		writeErr(w, herr{f.Status, f.Code, f.Message}, f.RetryAfter)
		return
	}
	if tok == ReadOnlyToken && r.Method != http.MethodGet {
		call.Status = 403
		s.Calls = append(s.Calls, call)
		s.Mu.Unlock()
		writeErr(w, herr{403, "forbidden", "insufficient permissions for this request: token is read-only"}, "")
		return
	}
	status, out, e := s.handle(r, o, body)
	lose := s.Lose[o] > 0
	if lose {
		s.Lose[o]--
	}
	call.Status = status
	if e != nil {
		call.Status = e.status
	}
	s.Calls = append(s.Calls, call)
	var run func()
	if hook, ok := out.(runHook); ok {
		run, out = hook.run, hook.out
	}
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
		writeErr(w, herr{504, "timeout", "lost"}, "")
		return
	}
	if e != nil {
		writeErr(w, *e, "")
		return
	}
	writeJSON(w, status, out)
}

// runHook carries OnRun out of the lock.
type runHook struct {
	out any
	run func()
}

func page(r *http.Request, n int) (lo, hi int, meta map[string]any) {
	p, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pp, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if p < 1 {
		p = 1
	}
	if pp < 1 || pp > 50 {
		pp = 25
	}
	lo, hi = min((p-1)*pp, n), min(p*pp, n)
	var next any
	if hi < n {
		next = p + 1
	}
	return lo, hi, map[string]any{"pagination": map[string]any{"page": p, "per_page": pp, "next_page": next, "total_entries": n}}
}

func (s *Server) handle(r *http.Request, o string, body []byte) (int, any, *herr) {
	q := r.URL.Query()
	path := r.URL.Path
	switch {
	case o == "pricing.get":
		return 200, s.pricing(), nil
	case o == "locations.get":
		var list []any
		for i, l := range s.Locations {
			zone := "eu-central"
			switch l {
			case "ash":
				zone = "us-east"
			case "hil":
				zone = "us-west"
			case "sin":
				zone = "ap-southeast"
			}
			list = append(list, map[string]any{"id": i + 1, "name": l, "description": l + " DC", "city": strings.ToUpper(l), "country": "DE", "network_zone": zone})
		}
		lo, hi, meta := page(r, len(list))
		return 200, map[string]any{"locations": list[lo:hi], "meta": meta}, nil
	case o == "server_types.get":
		var list []any
		for i, t := range s.Types {
			list = append(list, s.serverType(i, t))
		}
		lo, hi, meta := page(r, len(list))
		return 200, map[string]any{"server_types": list[lo:hi], "meta": meta}, nil
	case o == "images.get" && path == "/v1/images":
		var list []any
		for _, im := range s.Images {
			if (q.Get("type") != "" && q.Get("type") != im.Type) || (q.Get("name") != "" && q.Get("name") != im.Name) ||
				(q.Get("architecture") != "" && q.Get("architecture") != im.Arch) {
				continue
			}
			list = append(list, renderImage(im))
		}
		lo, hi, meta := page(r, len(list))
		return 200, map[string]any{"images": list[lo:hi], "meta": meta}, nil
	case o == "images.get":
		id, _ := strconv.ParseInt(reImage.FindStringSubmatch(path)[1], 10, 64)
		for _, im := range s.Images {
			if im.ID == id {
				return 200, map[string]any{"image": renderImage(im)}, nil
			}
		}
		return 0, nil, &herr{404, "not_found", "image not found"}
	case o == "servers.list":
		var list []any
		ids := s.sortedServers()
		for _, id := range ids {
			v := s.Servers[id]
			if q.Get("name") != "" && v.Name != q.Get("name") {
				continue
			}
			if sel := q.Get("label_selector"); sel != "" && !matchSelector(sel, v.Labels) {
				continue
			}
			list = append(list, s.renderServer(v))
		}
		lo, hi, meta := page(r, len(list))
		return 200, map[string]any{"servers": list[lo:hi], "meta": meta}, nil
	case o == "servers.create":
		return s.createServer(body)
	case o == "servers.get" || o == "servers.update" || o == "servers.delete":
		id, _ := strconv.ParseInt(reServer.FindStringSubmatch(path)[1], 10, 64)
		v, ok := s.Servers[id]
		if !ok || v.Deleted {
			return 0, nil, &herr{404, "not_found", "server not found"}
		}
		switch o {
		case "servers.get":
			s.tickFirewalls(v)
			return 200, map[string]any{"server": s.renderServer(v)}, nil
		case "servers.update":
			var in struct {
				Labels map[string]string `json:"labels"`
			}
			if json.Unmarshal(body, &in) != nil {
				return 0, nil, &herr{400, "json_error", "invalid JSON"}
			}
			if in.Labels != nil {
				v.Labels = in.Labels
			}
			return 200, map[string]any{"server": s.renderServer(v)}, nil
		}
		v.Status = "deleting"
		a := s.action("delete_server", func() {
			v.Deleted = true
			for _, ipID := range []int64{v.IPv4, v.IPv6} {
				if ip, ok := s.IPs[ipID]; ok {
					ip.Assignee = 0
					if ip.AutoDelete && !s.KeepIPsOnDelete {
						delete(s.IPs, ipID)
					}
				}
			}
		})
		return 200, map[string]any{"action": s.renderAction(a)}, nil
	case strings.HasPrefix(o, "servers.") && reSrvAct.MatchString(path):
		m := reSrvAct.FindStringSubmatch(path)
		id, _ := strconv.ParseInt(m[1], 10, 64)
		v, ok := s.Servers[id]
		if !ok || v.Deleted {
			return 0, nil, &herr{404, "not_found", "server not found"}
		}
		if m[2] != "poweron" {
			return 0, nil, &herr{422, "unsupported_error", "the mock supports poweron only"}
		}
		if v.Status == "running" {
			a := s.action("start_server", nil)
			return 201, map[string]any{"action": s.renderAction(a)}, nil
		}
		return 201, s.powerOn(v), nil
	case o == "actions.get":
		id, _ := strconv.ParseInt(reAction.FindStringSubmatch(path)[1], 10, 64)
		a, ok := s.Actions[id]
		if !ok {
			return 0, nil, &herr{404, "not_found", "action not found"}
		}
		s.tick(a)
		return 200, map[string]any{"action": s.renderAction(a)}, nil
	case o == "firewalls.list":
		var list []any
		for _, id := range sortedKeys(s.FWs) {
			f := s.FWs[id]
			if q.Get("name") != "" && f.Name != q.Get("name") {
				continue
			}
			list = append(list, s.renderFirewall(f))
		}
		lo, hi, meta := page(r, len(list))
		return 200, map[string]any{"firewalls": list[lo:hi], "meta": meta}, nil
	case o == "firewalls.create":
		var in struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
			Rules  []Rule            `json:"rules"`
		}
		if json.Unmarshal(body, &in) != nil || in.Name == "" {
			return 0, nil, &herr{422, "invalid_input", "invalid input in field 'name'"}
		}
		for _, f := range s.FWs {
			if f.Name == in.Name {
				return 0, nil, &herr{409, "uniqueness_error", "firewall with the same name already exists"}
			}
		}
		if e := checkRules(in.Rules); e != nil {
			return 0, nil, e
		}
		f := &Firewall{ID: s.id(), Name: in.Name, Labels: in.Labels, Rules: in.Rules}
		s.FWs[f.ID] = f
		return 201, map[string]any{"firewall": s.renderFirewall(f), "actions": []any{}}, nil
	case strings.HasPrefix(o, "firewalls.") && reFwAct.MatchString(path):
		m := reFwAct.FindStringSubmatch(path)
		id, _ := strconv.ParseInt(m[1], 10, 64)
		f, ok := s.FWs[id]
		if !ok {
			return 0, nil, &herr{404, "not_found", "firewall not found"}
		}
		return s.firewallAction(f, m[2], body)
	case o == "ssh_keys.list":
		var list []any
		for _, id := range sortedKeys(s.Keys) {
			k := s.Keys[id]
			if q.Get("name") != "" && k["name"] != q.Get("name") {
				continue
			}
			list = append(list, k)
		}
		lo, hi, meta := page(r, len(list))
		return 200, map[string]any{"ssh_keys": list[lo:hi], "meta": meta}, nil
	case o == "ssh_keys.create":
		var in struct {
			Name      string            `json:"name"`
			PublicKey string            `json:"public_key"`
			Labels    map[string]string `json:"labels"`
		}
		if json.Unmarshal(body, &in) != nil || in.Name == "" || !strings.HasPrefix(in.PublicKey, "ssh-") {
			return 0, nil, &herr{422, "invalid_input", "invalid input in field 'public_key'"}
		}
		for _, k := range s.Keys {
			if k["name"] == in.Name || k["public_key"] == in.PublicKey {
				return 0, nil, &herr{409, "uniqueness_error", "SSH key with the same name or fingerprint already exists"}
			}
		}
		id := s.id()
		k := map[string]any{"id": id, "name": in.Name, "public_key": in.PublicKey, "labels": in.Labels}
		s.Keys[id] = k
		return 201, map[string]any{"ssh_key": k}, nil
	case o == "ssh_keys.update" || o == "ssh_keys.get":
		id, _ := strconv.ParseInt(reKey.FindStringSubmatch(path)[1], 10, 64)
		k, ok := s.Keys[id]
		if !ok {
			return 0, nil, &herr{404, "not_found", "ssh key not found"}
		}
		if o == "ssh_keys.update" {
			var in struct {
				Labels map[string]string `json:"labels"`
			}
			_ = json.Unmarshal(body, &in)
			if in.Labels != nil {
				k["labels"] = in.Labels
			}
		}
		return 200, map[string]any{"ssh_key": k}, nil
	case o == "primary_ips.get" || o == "primary_ips.delete":
		id, _ := strconv.ParseInt(reIP.FindStringSubmatch(path)[1], 10, 64)
		ip, ok := s.IPs[id]
		if !ok {
			return 0, nil, &herr{404, "not_found", "primary ip not found"}
		}
		if o == "primary_ips.delete" {
			if ip.Assignee != 0 {
				return 0, nil, &herr{422, "service_error", "primary ip is assigned"}
			}
			delete(s.IPs, id)
			return 204, nil, nil
		}
		return 200, map[string]any{"primary_ip": renderIP(ip)}, nil
	case o == "primary_ips.list":
		var list []any
		for _, id := range sortedKeys(s.IPs) {
			list = append(list, renderIP(s.IPs[id]))
		}
		lo, hi, meta := page(r, len(list))
		return 200, map[string]any{"primary_ips": list[lo:hi], "meta": meta}, nil
	}
	return 0, nil, &herr{404, "not_found", "the mock does not implement " + r.Method + " " + path}
}

func (s *Server) pricing() any {
	var v4, v6 []any
	for _, l := range s.Locations {
		pp := s.PrimaryIPPrices[l]
		v4 = append(v4, map[string]any{"location": l, "price_monthly": map[string]string{"net": pp[0], "gross": pp[0]}, "price_hourly": map[string]string{"net": "0", "gross": "0"}})
		v6 = append(v6, map[string]any{"location": l, "price_monthly": map[string]string{"net": pp[1], "gross": pp[1]}, "price_hourly": map[string]string{"net": "0", "gross": "0"}})
	}
	return map[string]any{"pricing": map[string]any{"currency": s.Currency, "vat_rate": "19.00",
		"primary_ips": []any{map[string]any{"type": "ipv4", "prices": v4}, map[string]any{"type": "ipv6", "prices": v6}}}}
}

func (s *Server) serverType(i int, t ServerType) any {
	var prices, locs []any
	for _, l := range s.Locations {
		pr, ok := t.Prices[l]
		if !ok {
			continue
		}
		traffic, _ := strconv.ParseInt(pr[2], 10, 64)
		prices = append(prices, map[string]any{"location": l, "price_monthly": map[string]string{"net": pr[0], "gross": pr[1]},
			"price_hourly": map[string]string{"net": "0.0100", "gross": "0.0119"}, "included_traffic": traffic,
			"price_per_tb_traffic": map[string]string{"net": "1.0000", "gross": "1.1900"}})
		var dep any
		if d := t.Deprecated[l]; d != "" {
			dep = map[string]string{"announced": "2024-06-01T00:00:00Z", "unavailable_after": d}
		}
		locs = append(locs, map[string]any{"id": len(locs) + 1, "name": l, "deprecation": dep, "recommended": false, "available": !t.Unavailable[l]})
	}
	return map[string]any{"id": i + 1, "name": t.Name, "description": strings.ToUpper(t.Name), "cores": t.Cores, "memory": t.MemoryGB,
		"disk": t.DiskGB, "storage_type": t.Storage, "cpu_type": t.CPUType, "architecture": t.Arch, "prices": prices, "locations": locs}
}

func renderImage(im Image) any {
	var name any
	if im.Name != "" {
		name = im.Name
	}
	return map[string]any{"id": im.ID, "type": im.Type, "status": "available", "name": name, "description": im.Desc,
		"os_flavor": im.Flavor, "os_version": im.Version, "architecture": im.Arch, "labels": im.Labels, "deprecated": nil}
}

func renderIP(ip *PrimaryIP) any {
	var as any
	if ip.Assignee != 0 {
		as = ip.Assignee
	}
	return map[string]any{"id": ip.ID, "type": ip.Type, "ip": ip.IP, "auto_delete": ip.AutoDelete, "assignee_id": as, "assignee_type": "server"}
}

func (s *Server) renderServer(v *Srv) any {
	pn := map[string]any{"ipv4": nil, "ipv6": nil, "floating_ips": []any{}}
	if ip, ok := s.IPs[v.IPv4]; ok && ip.Assignee == v.ID {
		pn["ipv4"] = map[string]any{"id": ip.ID, "ip": ip.IP, "blocked": false}
	}
	if ip, ok := s.IPs[v.IPv6]; ok && ip.Assignee == v.ID {
		pn["ipv6"] = map[string]any{"id": ip.ID, "ip": ip.IP, "blocked": false}
	}
	var fws []any
	for _, f := range v.Firewalls {
		fws = append(fws, map[string]any{"id": f.ID, "status": f.Status})
	}
	pn["firewalls"] = fws
	return map[string]any{"id": v.ID, "name": v.Name, "status": v.Status, "labels": v.Labels, "location": map[string]any{"name": v.Location},
		"server_type": map[string]any{"name": v.Type}, "public_net": pn, "private_net": []any{}}
}

func (s *Server) renderFirewall(f *Firewall) any {
	var applied []any
	for _, id := range s.sortedServers() {
		v := s.Servers[id]
		for _, fs := range v.Firewalls {
			if fs.ID == f.ID {
				applied = append(applied, map[string]any{"type": "server", "server": map[string]any{"id": v.ID}})
			}
		}
	}
	return map[string]any{"id": f.ID, "name": f.Name, "labels": f.Labels, "rules": f.Rules, "applied_to": applied}
}

func (s *Server) renderAction(a *Action) any {
	var e any
	if a.Status == "error" {
		e = map[string]string{"code": a.failCode, "message": "the mock failed the action"}
	}
	return map[string]any{"id": a.ID, "command": a.Command, "status": a.Status, "progress": 0, "error": e}
}

// action starts an action; onDone runs (under Mu) when it succeeds.
func (s *Server) action(cmd string, onDone func()) *Action {
	a := &Action{ID: s.id(), Command: cmd, Status: "running", onDone: onDone}
	if code := s.ActionFail[cmd]; code != "" {
		delete(s.ActionFail, cmd)
		a.failCode = code
	}
	s.Actions[a.ID] = a
	s.tick(a)
	return a
}

func (s *Server) tick(a *Action) {
	if a.Status != "running" {
		return
	}
	if a.polls < s.ActionPolls {
		a.polls++
		return
	}
	if a.failCode != "" {
		a.Status = "error"
		return
	}
	a.Status = "success"
	if a.onDone != nil {
		a.onDone()
	}
}

func (s *Server) tickFirewalls(v *Srv) {
	for _, f := range v.Firewalls {
		if f.Status == "pending" {
			if f.polls < s.FirewallPolls {
				f.polls++
			} else {
				f.Status = "applied"
			}
		}
	}
	if v.createAction != 0 {
		if a := s.Actions[v.createAction]; a != nil {
			s.tick(a)
		}
	}
}

func checkRules(rules []Rule) *herr {
	for _, r := range rules {
		if r.Direction != "in" && r.Direction != "out" {
			return &herr{422, "invalid_input", "invalid input in field 'direction'"}
		}
		switch r.Protocol {
		case "tcp", "udp":
			if r.Port == "" {
				return &herr{422, "invalid_input", "invalid input in field 'port'"}
			}
		case "icmp", "esp", "gre":
		default:
			return &herr{422, "invalid_input", "invalid input in field 'protocol'"}
		}
		if r.Direction == "in" && (len(r.SourceIPs) == 0 || len(r.SourceIPs) > 100) {
			return &herr{422, "invalid_input", "invalid input in field 'source_ips'"}
		}
	}
	return nil
}

func (s *Server) createServer(body []byte) (int, any, *herr) {
	var in struct {
		Name             string            `json:"name"`
		Location         string            `json:"location"`
		ServerType       string            `json:"server_type"`
		Image            string            `json:"image"`
		StartAfterCreate *bool             `json:"start_after_create"`
		SSHKeys          []int64           `json:"ssh_keys"`
		UserData         string            `json:"user_data"`
		Labels           map[string]string `json:"labels"`
		Firewalls        []struct {
			Firewall int64 `json:"firewall"`
		} `json:"firewalls"`
		PublicNet *struct {
			EnableIPv4 bool `json:"enable_ipv4"`
			EnableIPv6 bool `json:"enable_ipv6"`
		} `json:"public_net"`
	}
	if json.Unmarshal(body, &in) != nil {
		return 0, nil, &herr{400, "json_error", "invalid JSON"}
	}
	if !nameRe.MatchString(in.Name) {
		return 0, nil, &herr{422, "invalid_input", "invalid input in field 'name'"}
	}
	if len(in.UserData) > UserDataLimit {
		return 0, nil, &herr{422, "invalid_input", "invalid input in field 'user_data': is too long"}
	}
	for k, v := range in.Labels {
		if !labelRe.MatchString(k) || (v != "" && !labelRe.MatchString(v)) {
			return 0, nil, &herr{422, "invalid_input", "invalid input in field 'labels'"}
		}
	}
	var st *ServerType
	for i := range s.Types {
		if s.Types[i].Name == in.ServerType {
			st = &s.Types[i]
		}
	}
	if st == nil {
		return 0, nil, &herr{422, "invalid_input", "invalid input in field 'server_type'"}
	}
	if _, ok := st.Prices[in.Location]; !ok {
		return 0, nil, &herr{422, "invalid_input", "server type not supported in this location"}
	}
	if st.Unavailable[in.Location] {
		return 0, nil, &herr{412, "resource_unavailable", "server type " + st.Name + " is unavailable in " + in.Location}
	}
	var img *Image
	for i := range s.Images {
		if strconv.FormatInt(s.Images[i].ID, 10) == in.Image || s.Images[i].Name == in.Image {
			if s.Images[i].Arch == st.Arch {
				img = &s.Images[i]
			}
		}
	}
	if img == nil {
		return 0, nil, &herr{422, "invalid_input", "image not found or does not match the server type's architecture"}
	}
	for _, v := range s.Servers {
		if !v.Deleted && v.Name == in.Name {
			return 0, nil, &herr{409, "uniqueness_error", "server name is already used"}
		}
	}
	if s.ServerLimit > 0 {
		live := 0
		for _, v := range s.Servers {
			if !v.Deleted {
				live++
			}
		}
		if live >= s.ServerLimit {
			return 0, nil, &herr{403, "resource_limit_exceeded", "server limit exceeded"}
		}
	}
	for _, f := range in.Firewalls {
		if _, ok := s.FWs[f.Firewall]; !ok {
			return 0, nil, &herr{422, "firewall_resource_not_found", "firewall not found"}
		}
	}
	for _, k := range in.SSHKeys {
		if _, ok := s.Keys[k]; !ok {
			return 0, nil, &herr{422, "invalid_input", "ssh key not found"}
		}
	}
	start := in.StartAfterCreate == nil || *in.StartAfterCreate
	v := &Srv{ID: s.id(), Name: in.Name, Status: "initializing", Location: in.Location, Type: in.ServerType, Image: in.Image,
		Labels: in.Labels, UserData: in.UserData, SSHKeys: in.SSHKeys, StartAfterCreate: start}
	if v.Labels == nil {
		v.Labels = map[string]string{}
	}
	s.nextIP++
	if in.PublicNet == nil || in.PublicNet.EnableIPv4 {
		ip := &PrimaryIP{ID: s.id(), Type: "ipv4", IP: fmt.Sprintf("203.0.113.%d", s.nextIP%250+1), AutoDelete: true, Assignee: v.ID, Location: in.Location}
		s.IPs[ip.ID] = ip
		v.IPv4 = ip.ID
	}
	if in.PublicNet == nil || in.PublicNet.EnableIPv6 {
		ip := &PrimaryIP{ID: s.id(), Type: "ipv6", IP: fmt.Sprintf("2001:db8:%x::/64", s.nextIP), AutoDelete: true, Assignee: v.ID, Location: in.Location}
		s.IPs[ip.ID] = ip
		v.IPv6 = ip.ID
	}
	for _, f := range in.Firewalls {
		v.Firewalls = append(v.Firewalls, &FirewallState{ID: f.Firewall, Status: "pending"})
	}
	s.Servers[v.ID] = v
	var next []any
	var run func()
	a := s.action("create_server", func() {
		if v.Status == "initializing" {
			v.Status = "off"
		}
	})
	v.createAction = a.ID
	if start {
		h := s.powerOn(v).(runHook)
		run = h.run
		next = append(next, h.out.(map[string]any)["action"])
	}
	out := map[string]any{"server": s.renderServer(v), "action": s.renderAction(a), "next_actions": next, "root_password": nil}
	if len(in.SSHKeys) == 0 {
		out["root_password"] = "mock-root-password-never-use"
	}
	if run != nil {
		return 201, runHook{out: out, run: run}, nil
	}
	return 201, out, nil
}

var labelRe = regexp.MustCompile(`^([a-z0-9.-]+/)?[a-zA-Z0-9]([a-zA-Z0-9._-]{0,61}[a-zA-Z0-9])?$`)

// powerOn starts v (status running at once) and runs OnRun outside the lock.
func (s *Server) powerOn(v *Srv) any {
	for _, f := range v.Firewalls {
		if f.Status != "applied" {
			v.UnfilteredStart = true
		}
	}
	if len(v.Firewalls) == 0 {
		v.UnfilteredStart = true
	}
	v.Status = "running"
	a := s.action("start_server", nil)
	cp := *v
	ip := ""
	if p, ok := s.IPs[v.IPv4]; ok {
		ip = p.IP
	}
	hook := s.OnRun
	return runHook{out: map[string]any{"action": s.renderAction(a)}, run: func() {
		if hook != nil {
			hook(cp, ip)
		}
	}}
}

func (s *Server) firewallAction(f *Firewall, act string, body []byte) (int, any, *herr) {
	switch act {
	case "set_rules":
		var in struct {
			Rules []Rule `json:"rules"`
		}
		if json.Unmarshal(body, &in) != nil {
			return 0, nil, &herr{400, "json_error", "invalid JSON"}
		}
		if e := checkRules(in.Rules); e != nil {
			return 0, nil, e
		}
		f.Rules = in.Rules
		a := s.action("set_firewall_rules", nil)
		return 201, map[string]any{"actions": []any{s.renderAction(a)}}, nil
	case "apply_to_resources", "remove_from_resources":
		field := "apply_to"
		if act == "remove_from_resources" {
			field = "remove_from"
		}
		var in map[string][]struct {
			Type   string `json:"type"`
			Server struct {
				ID int64 `json:"id"`
			} `json:"server"`
		}
		if json.Unmarshal(body, &in) != nil || len(in[field]) == 0 {
			return 0, nil, &herr{422, "invalid_input", "invalid input in field '" + field + "'"}
		}
		var actions []any
		for _, res := range in[field] {
			v, ok := s.Servers[res.Server.ID]
			if !ok || v.Deleted {
				return 0, nil, &herr{404, "firewall_resource_not_found", "server not found"}
			}
			idx := -1
			for i, fs := range v.Firewalls {
				if fs.ID == f.ID {
					idx = i
				}
			}
			if field == "apply_to" {
				if idx >= 0 {
					return 0, nil, &herr{422, "firewall_already_applied", "firewall is already applied"}
				}
				fs := &FirewallState{ID: f.ID, Status: "pending"}
				v.Firewalls = append(v.Firewalls, fs)
				actions = append(actions, s.renderAction(s.action("apply_firewall", func() { fs.Status = "applied" })))
			} else {
				if idx < 0 {
					return 0, nil, &herr{422, "firewall_already_removed", "firewall is already removed"}
				}
				v.Firewalls = append(v.Firewalls[:idx], v.Firewalls[idx+1:]...)
				actions = append(actions, s.renderAction(s.action("remove_firewall", nil)))
			}
		}
		return 201, map[string]any{"actions": actions}, nil
	}
	return 0, nil, &herr{404, "not_found", "unknown firewall action"}
}

// FirewallNames returns the names of the firewalls on server id.
func (s *Server) FirewallNames(id int64) []string {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var out []string
	if v, ok := s.Servers[id]; ok {
		for _, fs := range v.Firewalls {
			if f, ok := s.FWs[fs.ID]; ok {
				out = append(out, f.Name)
			}
		}
	}
	return out
}

// FirewallByName returns a copy of the firewall called name.
func (s *Server) FirewallByName(name string) (Firewall, bool) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	for _, f := range s.FWs {
		if f.Name == name {
			return *f, true
		}
	}
	return Firewall{}, false
}

func matchSelector(sel string, labels map[string]string) bool {
	for _, part := range strings.Split(sel, ",") {
		k, v, ok := strings.Cut(part, "==")
		if !ok {
			k, v, ok = strings.Cut(part, "=")
		}
		if !ok {
			if _, has := labels[part]; !has {
				return false
			}
			continue
		}
		if got, has := labels[k]; !has || got != v {
			return false
		}
	}
	return true
}

func (s *Server) sortedServers() []int64 { return sortedKeys(s.Servers) }

func sortedKeys[V any](m map[int64]V) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Redacted is the call log without IDs that could identify anything
// secret (the mock never logs tokens or bodies).
func (s *Server) Redacted() []Call {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return append([]Call(nil), s.Calls...)
}

// Endpoint returns the adapter's BaseURL for a mock served at base.
func Endpoint(base string) string { return strings.TrimSuffix(base, "/") + "/v1" }

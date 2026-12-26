// Package vultrmock is an in-process mock of the parts of the Vultr API v2
// the adapter (internal/cloud/vultr) uses: account, regions, plans,
// availability, OS images, instances, firewall groups and rules, reserved
// IPs. It follows the CS8 mock rules: exported Server with Mu and fields,
// ServeHTTP, served at <URL>/v2; it does not import the adapter and must
// never be reachable from ./cmd/eridian. Plans, regions and OS images are
// the real public lists (GET without a key, 2026-12-24) in data/.
//
// Behaviour the mock pins (Vultr's documented or observed API; what the
// docs could not confirm is listed in docs/evidence/b3-vultr):
//
//   - Bearer key; a wrong key answers 401 {"error":"Invalid API token.",...},
//     a refused source address 401 "Unauthorized IP address: <ip>".
//   - Lists are cursor paged: per_page, cursor, meta.links.next.
//   - Instances start pending with main_ip 0.0.0.0 and become active
//     (an address assigned, OnActive called) on a later GET.
//   - POST /instances takes firewall_group_id, tags, base64 user_data;
//     there is no idempotency key. PATCH changes user_data and
//     firewall_group_id; a hostname change reinstalls (counted).
//   - Errors: {"error": "...", "status": n}.
package vultrmock

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Key is the API key the mock accepts (Vultr shape: 36 uppercase letters
// and digits). It is a fixture value, never a real key.
const Key = "MOCKVULTRKEY0000000000000000000000AB"

// TokenTag must equal the adapter's TokenTag (TestMockMatchesAdapter).
const TokenTag = "eridian-token="

// Egress is the address the mock reports in "Unauthorized IP address".
const Egress = "198.51.100.7"

//go:embed data/plans.json
var plansJSON []byte

//go:embed data/regions.json
var regionsJSON []byte

//go:embed data/os.json
var osJSON []byte

// Inst is a mocked instance.
type Inst struct {
	ID, Region, Plan       string
	OSID                   int
	Label, Hostname        string
	Tags                   []string
	FirewallGroupID        string
	UserData               string // decoded
	Status, Power, Server  string
	MainIP, V6MainIP       string
	DateCreated            string
	EnableIPv6             bool
	Backups                string
	Gets                   int // GETs seen (activation)
	listHidden             int // list calls it is still hidden from
	UserDataUpdates        int
	FirewallGroupChanges   int
	Reinstalls             int
	CreatedWithoutFirewall bool
}

// Group is a mocked firewall group.
type Group struct {
	ID, Description, DateCreated string
	Rules                        []Rule
	nextRule                     int
}

// Rule is a mocked firewall rule.
type Rule struct {
	ID         int    `json:"id"`
	Action     string `json:"action"`
	IPType     string `json:"ip_type"`
	Protocol   string `json:"protocol"`
	Port       string `json:"port"`
	Subnet     string `json:"subnet"`
	SubnetSize int    `json:"subnet_size"`
	Source     string `json:"source"`
	Notes      string `json:"notes"`
}

// Fail is a queued failure answer.
type Fail struct {
	Status  int
	Message string
}

// ReservedIP is a reserved address attached to an instance.
type ReservedIP struct {
	Subnet, InstanceID, Region string
}

// Server is the mock. Lock Mu (or use Set) to change fields while it
// serves.
type Server struct {
	Mu sync.Mutex
	// Instances by ID; Order is creation order (deleted ones stay in
	// Deleted).
	Instances map[string]*Inst
	Order     []string
	Deleted   map[string]bool
	Groups    map[string]*Group
	GOrder    []string
	Reserved  []ReservedIP
	Calls     map[string]int
	// Fail queues HTTP failures per action; Lose makes an action take
	// effect and then drops the connection (lost answer).
	Fail map[string][]Fail
	Lose map[string]int
	// RefuseIP answers every authenticated call 401 Unauthorized IP.
	RefuseIP bool
	// ACLs of the key's user (nil: the "acls" field is left out).
	ACLs []string
	// SoldOut lists "<region>/<plan>" missing from availability.
	SoldOut map[string]bool
	// InstanceLimit refuses creates beyond it (0: none).
	InstanceLimit int
	// ListLag hides a new instance from that many list calls
	// (eventual consistency).
	ListLag int
	// ActivateAfter is how many GETs an instance stays pending (default 1).
	ActivateAfter int
	// SetupGets (card B8, real API) is how many further GETs an activated
	// instance reports status active, power_status stopped and
	// server_status installingbooting before it runs; deleting it then
	// answers 409 "Server is currently locked" (0: runs at once).
	SetupGets int
	// PageSize caps every page (default 100).
	PageSize int
	// MaxRules per firewall group (default 50).
	MaxRules int
	// OnActive is called (outside Mu) when an instance becomes active.
	OnActive func(inst Inst)

	plans   []map[string]any
	regions []map[string]any
	oses    []map[string]any
	seq     int
	ipSeq   int
	clock   time.Time
}

// New returns a mock with the real public plans, regions and OS images.
func New() *Server {
	m := &Server{Instances: map[string]*Inst{}, Deleted: map[string]bool{}, Groups: map[string]*Group{}, Calls: map[string]int{},
		Fail: map[string][]Fail{}, Lose: map[string]int{}, SoldOut: map[string]bool{}, ActivateAfter: 1, PageSize: 100, MaxRules: 50,
		ACLs:  []string{"manage_users", "subscriptions_view", "subscriptions", "billing", "support", "provisioning", "dns", "abuse", "upgrade", "firewall", "alerts", "objstore", "loadbalancer"},
		clock: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	var p struct {
		Plans []map[string]any `json:"plans"`
	}
	var r struct {
		Regions []map[string]any `json:"regions"`
	}
	var o struct {
		OS []map[string]any `json:"os"`
	}
	if json.Unmarshal(plansJSON, &p) != nil || json.Unmarshal(regionsJSON, &r) != nil || json.Unmarshal(osJSON, &o) != nil {
		panic("vultrmock: embedded data is not JSON")
	}
	m.plans, m.regions, m.oses = p.Plans, r.Regions, o.OS
	return m
}

// Set runs fn with Mu held.
func (m *Server) Set(fn func(m *Server)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

// Count is how often action was called.
func (m *Server) Count(action string) int {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return m.Calls[action]
}

// List returns the live instances in creation order.
func (m *Server) List() []Inst {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	var out []Inst
	for _, id := range m.Order {
		if in, ok := m.Instances[id]; ok {
			out = append(out, *in)
		}
	}
	return out
}

// Created is how many instances were ever created.
func (m *Server) Created() int {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return len(m.Order)
}

// GroupList returns the firewall groups in creation order.
func (m *Server) GroupList() []Group {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	var out []Group
	for _, id := range m.GOrder {
		if g, ok := m.Groups[id]; ok {
			cp := *g
			cp.Rules = slices.Clone(g.Rules)
			out = append(out, cp)
		}
	}
	return out
}

// AddGroup adds a group (operator's own, for tests).
func (m *Server) AddGroup(description string, rules ...Rule) string {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	g := m.newGroup(description)
	for _, r := range rules {
		g.nextRule++
		r.ID, r.Action = g.nextRule, "accept"
		g.Rules = append(g.Rules, r)
	}
	return g.ID
}

func (m *Server) newGroup(d string) *Group {
	m.seq++
	g := &Group{ID: fmt.Sprintf("%08x-0000-4000-8000-%012x", m.seq, m.seq), Description: d, DateCreated: m.now()}
	m.Groups[g.ID] = g
	m.GOrder = append(m.GOrder, g.ID)
	return g
}

func (m *Server) now() string {
	m.clock = m.clock.Add(time.Second)
	return m.clock.Format(time.RFC3339)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func vErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg, "status": status})
}

// Route names the API call of a request ("" when the mock has none).
func Route(method, path string) (action string, args []string) {
	p := strings.Split(strings.Trim(strings.TrimPrefix(path, "/v2"), "/"), "/")
	if !strings.HasPrefix(path, "/v2/") {
		return "", nil
	}
	switch {
	case len(p) == 1 && p[0] == "account" && method == http.MethodGet:
		return "account.get", nil
	case len(p) == 1 && p[0] == "regions" && method == http.MethodGet:
		return "regions.list", nil
	case len(p) == 3 && p[0] == "regions" && p[2] == "availability" && method == http.MethodGet:
		return "regions.availability", p[1:2]
	case len(p) == 1 && p[0] == "plans" && method == http.MethodGet:
		return "plans.list", nil
	case len(p) == 1 && p[0] == "os" && method == http.MethodGet:
		return "os.list", nil
	case len(p) == 1 && p[0] == "instances" && method == http.MethodGet:
		return "instances.list", nil
	case len(p) == 1 && p[0] == "instances" && method == http.MethodPost:
		return "instances.create", nil
	case len(p) == 2 && p[0] == "instances" && method == http.MethodGet:
		return "instances.get", p[1:]
	case len(p) == 2 && p[0] == "instances" && method == http.MethodPatch:
		return "instances.update", p[1:]
	case len(p) == 2 && p[0] == "instances" && method == http.MethodDelete:
		return "instances.delete", p[1:]
	case len(p) == 3 && p[0] == "instances" && p[2] == "user-data" && method == http.MethodGet:
		return "instances.userdata", p[1:2]
	case len(p) == 1 && p[0] == "firewalls" && method == http.MethodGet:
		return "firewalls.list", nil
	case len(p) == 1 && p[0] == "firewalls" && method == http.MethodPost:
		return "firewalls.create", nil
	case len(p) == 2 && p[0] == "firewalls" && method == http.MethodGet:
		return "firewalls.get", p[1:]
	case len(p) == 2 && p[0] == "firewalls" && method == http.MethodDelete:
		return "firewalls.delete", p[1:]
	case len(p) == 3 && p[0] == "firewalls" && p[2] == "rules" && method == http.MethodGet:
		return "rules.list", p[1:2]
	case len(p) == 3 && p[0] == "firewalls" && p[2] == "rules" && method == http.MethodPost:
		return "rules.create", p[1:2]
	case len(p) == 4 && p[0] == "firewalls" && p[2] == "rules" && method == http.MethodDelete:
		return "rules.delete", []string{p[1], p[3]}
	case len(p) == 1 && p[0] == "reserved-ips" && method == http.MethodGet:
		return "reservedips.list", nil
	}
	return "", nil
}

var public = map[string]bool{"regions.list": true, "regions.availability": true, "plans.list": true, "os.list": true}

// ServeHTTP answers /v2/... requests.
func (m *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action, args := Route(r.Method, r.URL.Path)
	if action == "" {
		vErr(w, 404, "Invalid API endpoint.")
		return
	}
	body, _ := io.ReadAll(r.Body)
	m.Mu.Lock()
	m.Calls[action]++
	if q := m.Fail[action]; len(q) > 0 {
		f := q[0]
		m.Fail[action] = q[1:]
		m.Mu.Unlock()
		if f.Status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "0")
		}
		vErr(w, f.Status, f.Message)
		return
	}
	lose := m.Lose[action] > 0
	if lose {
		m.Lose[action]--
	}
	refuse := m.RefuseIP
	m.Mu.Unlock()
	auth := r.Header.Get("Authorization")
	if !public[action] || auth != "" {
		if auth != "Bearer "+Key {
			vErr(w, 401, "Invalid API token.")
			return
		}
		if refuse {
			vErr(w, 401, "Unauthorized IP address: "+Egress)
			return
		}
	}
	rec := httptest.NewRecorder()
	after := m.handle(rec, r, action, args, body)
	if lose {
		// The call took effect; the answer never arrives.
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				_ = c.Close()
			}
		} else {
			vErr(w, 502, "lost answer")
		}
	} else {
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}
	if after != nil {
		after()
	}
}

// page answers one cursor page of items under key.
func (m *Server) page(w http.ResponseWriter, r *http.Request, key string, items []any) {
	size := m.PageSize
	if n, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil && n > 0 && n < size {
		size = n
	}
	if size <= 0 {
		size = 100
	}
	start := 0
	if c := r.URL.Query().Get("cursor"); c != "" {
		b, err := base64.RawURLEncoding.DecodeString(c)
		n, err2 := strconv.Atoi(strings.TrimPrefix(string(b), "next__"))
		if err != nil || err2 != nil || n < 0 || n > len(items) {
			vErr(w, 400, "Invalid cursor.")
			return
		}
		start = n
	}
	end := min(start+size, len(items))
	next := ""
	if end < len(items) {
		next = base64.RawURLEncoding.EncodeToString([]byte("next__" + strconv.Itoa(end)))
	}
	if items == nil {
		items = []any{}
	}
	writeJSON(w, 200, map[string]any{key: items[start:end], "meta": map[string]any{"total": len(items),
		"links": map[string]string{"next": next, "prev": ""}}})
}

func (m *Server) planByID(id string) map[string]any {
	for _, p := range m.plans {
		if p["id"] == id {
			return p
		}
	}
	return nil
}

func hasLocation(p map[string]any, region string) bool {
	locs, _ := p["locations"].([]any)
	for _, l := range locs {
		if l == region {
			return true
		}
	}
	return false
}

func (m *Server) regionKnown(id string) bool {
	for _, r := range m.regions {
		if r["id"] == id {
			return true
		}
	}
	return false
}

func instJSON(in *Inst) map[string]any {
	fw := in.FirewallGroupID
	return map[string]any{"id": in.ID, "region": in.Region, "plan": in.Plan, "os_id": in.OSID, "label": in.Label,
		"hostname": in.Hostname, "tags": in.Tags, "main_ip": in.MainIP, "v6_main_ip": in.V6MainIP, "status": in.Status,
		"power_status": in.Power, "server_status": in.Server, "firewall_group_id": fw, "date_created": in.DateCreated,
		"default_password": "", "features": []string{}}
}

func groupJSON(m *Server, g *Group) map[string]any {
	count := 0
	for _, in := range m.Instances {
		if in.FirewallGroupID == g.ID {
			count++
		}
	}
	return map[string]any{"id": g.ID, "description": g.Description, "date_created": g.DateCreated, "date_modified": g.DateCreated,
		"instance_count": count, "rule_count": len(g.Rules), "max_rule_count": m.MaxRules}
}

func (m *Server) handle(w http.ResponseWriter, r *http.Request, action string, args []string, body []byte) (after func()) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	switch action {
	case "account.get":
		acct := map[string]any{"name": "Mock Vultr account", "email": "owner@example.invalid", "balance": -10, "pending_charges": 0}
		if m.ACLs != nil {
			acct["acls"] = m.ACLs
		}
		writeJSON(w, 200, map[string]any{"account": acct})
	case "regions.list":
		items := make([]any, len(m.regions))
		for i, x := range m.regions {
			items[i] = x
		}
		m.page(w, r, "regions", items)
	case "regions.availability":
		if !m.regionKnown(args[0]) {
			vErr(w, 404, "Invalid region.")
			return nil
		}
		avail := []string{}
		for _, p := range m.plans {
			id, _ := p["id"].(string)
			if hasLocation(p, args[0]) && !m.SoldOut[args[0]+"/"+id] {
				avail = append(avail, id)
			}
		}
		writeJSON(w, 200, map[string]any{"available_plans": avail, "available_vpc_only_plans": []string{}})
	case "plans.list":
		items := make([]any, len(m.plans))
		for i, x := range m.plans {
			items[i] = x
		}
		m.page(w, r, "plans", items)
	case "os.list":
		items := make([]any, len(m.oses))
		for i, x := range m.oses {
			items[i] = x
		}
		m.page(w, r, "os", items)
	case "instances.list":
		tag := r.URL.Query().Get("tag")
		var items []any
		for _, id := range m.Order {
			in, ok := m.Instances[id]
			if !ok {
				continue
			}
			if in.listHidden > 0 {
				in.listHidden--
				continue
			}
			if tag != "" && !slices.Contains(in.Tags, tag) {
				continue
			}
			items = append(items, instJSON(in))
		}
		m.page(w, r, "instances", items)
	case "instances.create":
		return m.create(w, body)
	case "instances.get":
		in, ok := m.Instances[args[0]]
		if !ok {
			vErr(w, 404, "Invalid instance-id.")
			return nil
		}
		in.Gets++
		if in.Status == "active" && in.Server == "installingbooting" && in.Gets >= max(m.ActivateAfter, 1)+m.SetupGets {
			in.Power, in.Server = "running", "ok"
		}
		if in.Status == "pending" && in.Gets >= max(m.ActivateAfter, 1) {
			m.ipSeq++
			in.Status, in.Power, in.Server = "active", "running", "ok"
			if m.SetupGets > 0 {
				in.Power, in.Server = "stopped", "installingbooting"
			}
			in.MainIP = fmt.Sprintf("203.0.113.%d", m.ipSeq%250+1)
			if in.EnableIPv6 {
				in.V6MainIP = fmt.Sprintf("2001:db8::%x", m.ipSeq)
			}
			cp := *in
			if m.OnActive != nil {
				fn := m.OnActive
				after = func() { fn(cp) }
			}
		}
		writeJSON(w, 200, map[string]any{"instance": instJSON(in)})
		return after
	case "instances.update":
		in, ok := m.Instances[args[0]]
		if !ok {
			vErr(w, 404, "Invalid instance-id.")
			return nil
		}
		var u map[string]any
		if json.Unmarshal(body, &u) != nil {
			vErr(w, 400, "Invalid JSON.")
			return nil
		}
		if v, ok := u["user_data"].(string); ok {
			dec, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				vErr(w, 400, "user_data must be base64 encoded.")
				return nil
			}
			in.UserData = string(dec)
			in.UserDataUpdates++
		}
		if v, ok := u["firewall_group_id"].(string); ok {
			if _, exists := m.Groups[v]; !exists {
				vErr(w, 400, "Invalid firewall group.")
				return nil
			}
			in.FirewallGroupID = v
			in.FirewallGroupChanges++
		}
		if v, ok := u["hostname"].(string); ok && v != in.Hostname {
			in.Hostname = v
			in.Reinstalls++
		}
		w.WriteHeader(http.StatusAccepted)
	case "instances.delete":
		in, ok := m.Instances[args[0]]
		if !ok {
			vErr(w, 404, "Invalid instance-id.")
			return nil
		}
		if in.Server == "installingbooting" {
			vErr(w, 409, "Server is currently locked")
			return nil
		}
		delete(m.Instances, args[0])
		m.Deleted[args[0]] = true
		w.WriteHeader(http.StatusNoContent)
	case "instances.userdata":
		in, ok := m.Instances[args[0]]
		if !ok {
			vErr(w, 404, "Invalid instance-id.")
			return nil
		}
		writeJSON(w, 200, map[string]any{"user_data": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(in.UserData))}})
	case "firewalls.list":
		var items []any
		for _, id := range m.GOrder {
			if g, ok := m.Groups[id]; ok {
				items = append(items, groupJSON(m, g))
			}
		}
		m.page(w, r, "firewall_groups", items)
	case "firewalls.create":
		var b struct {
			Description string `json:"description"`
		}
		_ = json.Unmarshal(body, &b)
		g := m.newGroup(b.Description)
		writeJSON(w, 201, map[string]any{"firewall_group": groupJSON(m, g)})
	case "firewalls.get":
		g, ok := m.Groups[args[0]]
		if !ok {
			vErr(w, 404, "Invalid firewall group.")
			return nil
		}
		writeJSON(w, 200, map[string]any{"firewall_group": groupJSON(m, g)})
	case "firewalls.delete":
		g, ok := m.Groups[args[0]]
		if !ok {
			vErr(w, 404, "Invalid firewall group.")
			return nil
		}
		for _, in := range m.Instances {
			if in.FirewallGroupID == g.ID {
				vErr(w, 400, "Unable to delete firewall group: it is attached to instances.")
				return nil
			}
		}
		delete(m.Groups, g.ID)
		w.WriteHeader(http.StatusNoContent)
	case "rules.list":
		g, ok := m.Groups[args[0]]
		if !ok {
			vErr(w, 404, "Invalid firewall group.")
			return nil
		}
		items := make([]any, len(g.Rules))
		for i, x := range g.Rules {
			items[i] = x
		}
		m.page(w, r, "firewall_rules", items)
	case "rules.create":
		g, ok := m.Groups[args[0]]
		if !ok {
			vErr(w, 404, "Invalid firewall group.")
			return nil
		}
		var rl Rule
		dec := json.NewDecoder(bytes.NewReader(body))
		if dec.Decode(&rl) != nil || (rl.IPType != "v4" && rl.IPType != "v6") || (rl.Protocol != "tcp" && rl.Protocol != "udp" && rl.Protocol != "icmp") || rl.Subnet == "" {
			vErr(w, 400, "Invalid firewall rule.")
			return nil
		}
		if len(g.Rules) >= m.MaxRules {
			vErr(w, 400, "Firewall group rule limit reached.")
			return nil
		}
		for _, x := range g.Rules {
			if x.IPType == rl.IPType && x.Protocol == rl.Protocol && x.Port == rl.Port && x.Subnet == rl.Subnet && x.SubnetSize == rl.SubnetSize {
				vErr(w, 400, "Duplicate firewall rule.")
				return nil
			}
		}
		g.nextRule++
		rl.ID, rl.Action = g.nextRule, "accept"
		g.Rules = append(g.Rules, rl)
		writeJSON(w, 201, map[string]any{"firewall_rule": rl})
	case "rules.delete":
		g, ok := m.Groups[args[0]]
		n, _ := strconv.Atoi(args[1])
		if !ok {
			vErr(w, 404, "Invalid firewall group.")
			return nil
		}
		i := slices.IndexFunc(g.Rules, func(x Rule) bool { return x.ID == n })
		if i < 0 {
			vErr(w, 404, "Invalid firewall rule.")
			return nil
		}
		g.Rules = slices.Delete(g.Rules, i, i+1)
		w.WriteHeader(http.StatusNoContent)
	case "reservedips.list":
		var items []any
		for _, ip := range m.Reserved {
			items = append(items, map[string]any{"id": "rip-" + ip.Subnet, "region": ip.Region, "ip_type": "v4", "subnet": ip.Subnet,
				"subnet_size": 32, "instance_id": ip.InstanceID})
		}
		m.page(w, r, "reserved_ips", items)
	}
	return nil
}

type createReq struct {
	Region          string   `json:"region"`
	Plan            string   `json:"plan"`
	OSID            int      `json:"os_id"`
	Label           string   `json:"label"`
	Hostname        string   `json:"hostname"`
	Tags            []string `json:"tags"`
	FirewallGroupID string   `json:"firewall_group_id"`
	EnableIPv6      bool     `json:"enable_ipv6"`
	Backups         string   `json:"backups"`
	UserData        string   `json:"user_data"`
}

func (m *Server) create(w http.ResponseWriter, body []byte) func() {
	var req createReq
	if err := json.Unmarshal(body, &req); err != nil {
		vErr(w, 400, "Invalid JSON.")
		return nil
	}
	pl := m.planByID(req.Plan)
	switch {
	case !m.regionKnown(req.Region):
		vErr(w, 400, "Invalid region.")
		return nil
	case pl == nil:
		vErr(w, 400, "Invalid plan.")
		return nil
	case !hasLocation(pl, req.Region) || m.SoldOut[req.Region+"/"+req.Plan]:
		vErr(w, 400, "Plan is not available in the selected location.")
		return nil
	case !slices.ContainsFunc(m.oses, func(o map[string]any) bool { f, _ := o["id"].(float64); return int(f) == req.OSID }):
		vErr(w, 400, "Invalid operating system.")
		return nil
	case req.FirewallGroupID != "" && m.Groups[req.FirewallGroupID] == nil:
		vErr(w, 400, "Invalid firewall group.")
		return nil
	}
	if m.InstanceLimit > 0 && len(m.Instances) >= m.InstanceLimit {
		vErr(w, 400, "You have reached the maximum number of active instances for this account. Please contact support to raise the limit.")
		return nil
	}
	ud, err := base64.StdEncoding.DecodeString(req.UserData)
	if err != nil {
		vErr(w, 400, "user_data must be base64 encoded.")
		return nil
	}
	m.seq++
	in := &Inst{ID: fmt.Sprintf("%08x-1111-4000-8000-%012x", m.seq, m.seq), Region: req.Region, Plan: req.Plan, OSID: req.OSID,
		Label: req.Label, Hostname: req.Hostname, Tags: slices.Clone(req.Tags), FirewallGroupID: req.FirewallGroupID,
		UserData: string(ud), Status: "pending", Power: "running", Server: "none", MainIP: "0.0.0.0", DateCreated: m.now(),
		EnableIPv6: req.EnableIPv6, Backups: req.Backups, listHidden: m.ListLag, CreatedWithoutFirewall: req.FirewallGroupID == ""}
	if in.Tags == nil {
		in.Tags = []string{}
	}
	sort.Strings(in.Tags)
	m.Instances[in.ID] = in
	m.Order = append(m.Order, in.ID)
	writeJSON(w, 202, map[string]any{"instance": instJSON(in)})
	return nil
}

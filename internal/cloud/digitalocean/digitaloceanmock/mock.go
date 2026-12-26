// Package digitaloceanmock is an in-process mock of the DigitalOcean API v2
// endpoints the Eridian adapter (internal/cloud/digitalocean) calls: account,
// regions, sizes, images, VPCs, SSH keys, tags, cloud firewalls, Droplets and
// reserved IPs. It checks every request against the endpoint's documented
// OAuth scope (docs.digitalocean.com/reference/api/scopes, the OpenAPI
// "security" of each operation) so the adapter's scope list is tested, and
// it can inject failures (rate limits, lost responses, droplet limit, sold
// out sizes). It never contacts DigitalOcean.
//
// The package does not import the adapter (CS8 rule: the adapter's internal
// tests import the mock) and is never reachable from ./cmd/eridian.
package digitaloceanmock

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Token is the fixture API token (the documented shape: dop_v1_ + 64 hex).
const Token = "dop_v1_" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// API facts the adapter must agree with (TestMockMatchesAdapter).
const (
	TokenTagPrefix  = "eridian-token:"
	NodeTag         = "eridian-node"
	LockoutKeyName  = "eridian-no-password-login"
	MaxUserData     = 64 << 10
	MaxFirewallTags = 5
	MaxRules        = 50
)

// Scope of each action (from the operation's "security" in DigitalOcean's
// OpenAPI specification).
var Scope = map[string][]string{
	"account.get":       {"account:read"},
	"regions.list":      {"regions:read"},
	"sizes.list":        {"sizes:read"},
	"images.list":       {"image:read"},
	"images.get":        {"image:read"},
	"vpcs.list":         {"vpc:read"},
	"keys.list":         {"ssh_key:read"},
	"keys.create":       {"ssh_key:create"},
	"tags.create":       {"tag:create"},
	"tags.get":          {"tag:read"},
	"tags.delete":       {"tag:delete"},
	"tags.assign":       {"tag:create", "droplet:update"},
	"tags.unassign":     {"tag:delete", "droplet:update"},
	"firewalls.list":    {"firewall:read"},
	"firewalls.create":  {"firewall:create"},
	"firewalls.update":  {"firewall:update"},
	"droplets.list":     {"droplet:read"},
	"droplets.create":   {"droplet:create"},
	"droplets.get":      {"droplet:read"},
	"droplets.delete":   {"droplet:delete"},
	"reserved_ips.list": {"reserved_ip:read"},
}

// Conditional scopes: request fields documented with "Requires <scope>"
// (droplet_create.yml: image, ssh_keys, tags, vpc_uuid; firewall.yml: tags).
var Conditional = map[string]map[string]string{
	"droplets.create":  {"image": "image:read", "ssh_keys": "ssh_key:read", "tags": "tag:create", "vpc_uuid": "vpc:read"},
	"firewalls.create": {"tags": "tag:read"},
	"firewalls.update": {"tags": "tag:read"},
}

// deniedField returns the denied scope a request body field needs ("" when
// none).
func (m *Server) deniedField(action string, body []byte) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return ""
	}
	for f, scope := range Conditional[action] {
		if v, ok := fields[f]; ok && string(v) != "null" && string(v) != "[]" && m.Denied[scope] {
			return scope
		}
	}
	return ""
}

var (
	nameRe     = regexp.MustCompile(`^[a-zA-Z0-9]?[a-z0-9A-Z.\-]*[a-z0-9A-Z]$`)
	tagRe      = regexp.MustCompile(`^[a-zA-Z0-9_\-:]{1,255}$`)
	firewallRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]+$`)
	portsRe    = regexp.MustCompile(`^(0|[1-9][0-9]{0,4}(-[1-9][0-9]{0,4})?)$`)
)

// ValidTag reports whether s is a valid tag name (letters, digits, colons,
// dashes, underscores; at most 255).
func ValidTag(s string) bool { return tagRe.MatchString(s) }

// ValidName reports whether s is a valid Droplet name.
func ValidName(s string) bool { return len(s) <= 255 && nameRe.MatchString(s) }

// Fail is a queued error answer.
type Fail struct {
	Status  int
	ID      string
	Message string
}

// Droplet is one mocked Droplet.
type Droplet struct {
	ID        int
	Name      string
	Region    string
	Size      string
	Image     string
	Tags      []string
	UserData  string
	SSHKeys   []string
	VPC       string
	IPv6      bool
	Status    string // new, active, off, archive
	IPv4      string
	IPv6Addr  string
	PrivateIP string
	Deleted   bool
	polls     int
}

// Rule is a firewall rule as sent.
type Rule struct {
	Protocol     string  `json:"protocol"`
	Ports        string  `json:"ports"`
	Sources      *Target `json:"sources,omitempty"`
	Destinations *Target `json:"destinations,omitempty"`
}

// Target is a firewall rule's sources or destinations.
type Target struct {
	Addresses []string `json:"addresses,omitempty"`
	Tags      []string `json:"tags,omitempty"`
}

// Firewall is one mocked cloud firewall.
type Firewall struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	Inbound    []Rule   `json:"inbound_rules"`
	Outbound   []Rule   `json:"outbound_rules"`
	Tags       []string `json:"tags"`
	DropletIDs []int    `json:"droplet_ids"`
}

// Key is an uploaded SSH public key.
type Key struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
}

// ReservedIP is a reserved IPv4 address (DropletID 0: unassigned).
type ReservedIP struct {
	IP        string
	Region    string
	DropletID int
}

// Server is the mock. Lock Mu (or use Set) to change fields while serving.
type Server struct {
	Mu sync.Mutex
	// Denied scopes are not granted to Token (every other scope is).
	Denied map[string]bool
	// Tokens accepted (default: Token).
	Tokens map[string]bool

	Droplets  map[int]*Droplet
	Order     []int
	Firewalls map[string]*Firewall
	FwOrder   []string
	Tags      map[string]bool
	Keys      []Key
	Reserved  []ReservedIP

	Calls map[string]int
	Fail  map[string][]Fail
	// Lose: perform the request, then answer 500 (the response is lost).
	Lose map[string]int
	// DropletLimit is the account's droplet limit (default 25).
	DropletLimit int
	// SoldOut sizes ("region/size") are refused by create.
	SoldOut map[string]bool
	// ActivePolls is the number of droplets.get answers with status
	// "new" before a Droplet becomes active (default 1).
	ActivePolls int
	// PageSize caps per_page (default 200, the API's maximum).
	PageSize int
	// OnCreate runs (after the answer) when a Droplet is created.
	OnCreate func(d Droplet)
	// AccountStatus is the account status (default active).
	AccountStatus string

	RegionsData []map[string]any
	SizesData   []map[string]any
	ImagesData  []map[string]any
	VPCsData    []map[string]any

	nextID int
	nextFw int
	ipSeq  int
}

// New returns a mock with the fixture catalog.
func New() *Server {
	return &Server{Denied: map[string]bool{}, Tokens: map[string]bool{Token: true}, Droplets: map[int]*Droplet{},
		Firewalls: map[string]*Firewall{}, Tags: map[string]bool{}, Calls: map[string]int{}, Fail: map[string][]Fail{},
		Lose: map[string]int{}, DropletLimit: 25, SoldOut: map[string]bool{}, ActivePolls: 1, PageSize: 200,
		AccountStatus: "active", RegionsData: Regions(), SizesData: Sizes(), ImagesData: Images(), VPCsData: VPCs(),
		nextID: 500000, nextFw: 1}
}

// Set runs fn with Mu held.
func (m *Server) Set(fn func(m *Server)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

// Count is how often action ("droplets.create" …) was called.
func (m *Server) Count(action string) int {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return m.Calls[action]
}

// List returns every Droplet ever created (deleted ones too), in order.
func (m *Server) List() []Droplet {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	var out []Droplet
	for _, id := range m.Order {
		out = append(out, *m.Droplets[id])
	}
	return out
}

// Live returns the Droplets that exist.
func (m *Server) Live() []Droplet {
	var out []Droplet
	for _, d := range m.List() {
		if !d.Deleted {
			out = append(out, d)
		}
	}
	return out
}

// FirewallList returns the firewalls in creation order.
func (m *Server) FirewallList() []Firewall {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	var out []Firewall
	for _, id := range m.FwOrder {
		out = append(out, *m.Firewalls[id])
	}
	return out
}

// FirewallByName returns the firewall named name.
func (m *Server) FirewallByName(name string) (Firewall, bool) {
	for _, f := range m.FirewallList() {
		if f.Name == name {
			return f, true
		}
	}
	return Firewall{}, false
}

// SetStatus sets a Droplet's status.
func (m *Server) SetStatus(id int, status string) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if d := m.Droplets[id]; d != nil {
		d.Status = status
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func doErr(w http.ResponseWriter, status int, id, msg string) {
	if status == 429 {
		w.Header().Set("Ratelimit-Limit", "5000")
		w.Header().Set("Ratelimit-Remaining", "0")
	}
	writeJSON(w, status, map[string]string{"id": id, "message": msg})
}

// Route names the operation of a request ("" when the mock has none).
func Route(method, path string) (action string, args []string) {
	p := strings.Split(strings.Trim(path, "/"), "/")
	if len(p) < 2 || p[0] != "v2" {
		return "", nil
	}
	p = p[1:]
	get, post, put, del := method == http.MethodGet, method == http.MethodPost, method == http.MethodPut, method == http.MethodDelete
	switch {
	case len(p) == 1 && p[0] == "account" && get:
		return "account.get", nil
	case len(p) == 2 && p[0] == "account" && p[1] == "keys" && get:
		return "keys.list", nil
	case len(p) == 2 && p[0] == "account" && p[1] == "keys" && post:
		return "keys.create", nil
	case len(p) == 1 && p[0] == "regions" && get:
		return "regions.list", nil
	case len(p) == 1 && p[0] == "sizes" && get:
		return "sizes.list", nil
	case len(p) == 1 && p[0] == "images" && get:
		return "images.list", nil
	case len(p) == 2 && p[0] == "images" && get:
		return "images.get", []string{p[1]}
	case len(p) == 1 && p[0] == "vpcs" && get:
		return "vpcs.list", nil
	case len(p) == 1 && p[0] == "tags" && post:
		return "tags.create", nil
	case len(p) == 2 && p[0] == "tags" && get:
		return "tags.get", []string{p[1]}
	case len(p) == 2 && p[0] == "tags" && del:
		return "tags.delete", []string{p[1]}
	case len(p) == 3 && p[0] == "tags" && p[2] == "resources" && post:
		return "tags.assign", []string{p[1]}
	case len(p) == 3 && p[0] == "tags" && p[2] == "resources" && del:
		return "tags.unassign", []string{p[1]}
	case len(p) == 1 && p[0] == "firewalls" && get:
		return "firewalls.list", nil
	case len(p) == 1 && p[0] == "firewalls" && post:
		return "firewalls.create", nil
	case len(p) == 2 && p[0] == "firewalls" && put:
		return "firewalls.update", []string{p[1]}
	case len(p) == 1 && p[0] == "droplets" && get:
		return "droplets.list", nil
	case len(p) == 1 && p[0] == "droplets" && post:
		return "droplets.create", nil
	case len(p) == 2 && p[0] == "droplets" && get:
		return "droplets.get", []string{p[1]}
	case len(p) == 2 && p[0] == "droplets" && del:
		return "droplets.delete", []string{p[1]}
	case len(p) == 1 && p[0] == "reserved_ips" && get:
		return "reserved_ips.list", nil
	}
	return "", nil
}

// ServeHTTP answers /v2/… requests.
func (m *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action, args := Route(r.Method, r.URL.Path)
	if action == "" {
		doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
		return
	}
	body, _ := io.ReadAll(r.Body)
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	m.Mu.Lock()
	m.Calls[action]++
	if q := m.Fail[action]; len(q) > 0 {
		f := q[0]
		m.Fail[action] = q[1:]
		m.Mu.Unlock()
		doErr(w, f.Status, f.ID, f.Message)
		return
	}
	if !m.Tokens[tok] {
		m.Mu.Unlock()
		doErr(w, 401, "Unauthorized", "Unable to authenticate you")
		return
	}
	for _, s := range Scope[action] {
		if m.Denied[s] {
			m.Mu.Unlock()
			doErr(w, 403, "Forbidden", "You are not authorized to perform this operation")
			return
		}
	}
	if s := m.deniedField(action, body); s != "" {
		m.Mu.Unlock()
		doErr(w, 403, "Forbidden", "You are not authorized to perform this operation")
		return
	}
	lose := m.Lose[action] > 0
	if lose {
		m.Lose[action]--
	}
	rec := httptest.NewRecorder()
	after := m.handle(rec, r, action, args, body)
	m.Mu.Unlock()
	if lose {
		doErr(w, 500, "server_error", "lost response")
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

// page answers a paged list under key.
func (m *Server) page(w http.ResponseWriter, r *http.Request, key string, items []map[string]any) {
	per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if per <= 0 {
		per = 20
	}
	per = min(per, 200, max(m.PageSize, 1))
	pg, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if pg <= 0 {
		pg = 1
	}
	start := min((pg-1)*per, len(items))
	end := min(start+per, len(items))
	out := map[string]any{key: items[start:end], "meta": map[string]any{"total": len(items)}}
	links := map[string]any{}
	if end < len(items) {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(pg+1))
		links["pages"] = map[string]any{"next": "https://api.digitalocean.com" + r.URL.Path + "?" + q.Encode()}
	}
	out["links"] = links
	writeJSON(w, 200, out)
}

func (m *Server) dropletJSON(d *Droplet) map[string]any {
	v4 := []map[string]any{}
	v6 := []map[string]any{}
	if d.Status != "new" {
		v4 = append(v4, map[string]any{"ip_address": d.PrivateIP, "type": "private"})
		if d.IPv4 != "" {
			v4 = append(v4, map[string]any{"ip_address": d.IPv4, "type": "public"})
		}
		if d.IPv6Addr != "" {
			v6 = append(v6, map[string]any{"ip_address": d.IPv6Addr, "type": "public"})
		}
	}
	return map[string]any{"id": d.ID, "name": d.Name, "status": d.Status, "tags": d.Tags, "vpc_uuid": d.VPC,
		"region": map[string]any{"slug": d.Region}, "size_slug": d.Size, "image": map[string]any{"slug": d.Image},
		"networks": map[string]any{"v4": v4, "v6": v6}}
}

func (m *Server) handle(w http.ResponseWriter, r *http.Request, action string, args []string, body []byte) (after func()) {
	q := r.URL.Query()
	switch action {
	case "account.get":
		writeJSON(w, 200, map[string]any{"account": map[string]any{"uuid": "b6fr89dbf6d9156cace5f3c78dc9851d957381ef",
			"droplet_limit": m.DropletLimit, "status": m.AccountStatus, "email_verified": true,
			"team": map[string]any{"uuid": "5df3e3004a17e242b7c20ca6c9fc25b701a47ece", "name": "Eridian test team"}}})
	case "regions.list":
		m.page(w, r, "regions", m.RegionsData)
	case "sizes.list":
		m.page(w, r, "sizes", m.SizesData)
	case "images.list":
		var items []map[string]any
		for _, im := range m.ImagesData {
			public, _ := im["public"].(bool)
			switch {
			case q.Get("type") == "distribution" && (!public || im["type"] != "base"):
			case q.Get("private") == "true" && public:
			default:
				items = append(items, im)
			}
		}
		m.page(w, r, "images", items)
	case "images.get":
		for _, im := range m.ImagesData {
			if fmt.Sprint(im["id"]) == args[0] || im["slug"] == args[0] {
				writeJSON(w, 200, map[string]any{"image": im})
				return nil
			}
		}
		doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
	case "vpcs.list":
		m.page(w, r, "vpcs", m.VPCsData)
	case "keys.list":
		var items []map[string]any
		for _, k := range m.Keys {
			items = append(items, map[string]any{"id": k.ID, "name": k.Name, "public_key": k.PublicKey})
		}
		m.page(w, r, "ssh_keys", items)
	case "keys.create":
		var k Key
		if json.Unmarshal(body, &k) != nil || k.Name == "" || !strings.HasPrefix(k.PublicKey, "ssh-") {
			doErr(w, 422, "unprocessable_entity", "Key invalid, key should be of the form 'type key [comment]'")
			return nil
		}
		for _, e := range m.Keys {
			if e.PublicKey == k.PublicKey {
				doErr(w, 422, "unprocessable_entity", "SSH Key is already in use on your account")
				return nil
			}
		}
		m.nextID++
		k.ID = m.nextID
		m.Keys = append(m.Keys, k)
		writeJSON(w, 201, map[string]any{"ssh_key": map[string]any{"id": k.ID, "name": k.Name, "public_key": k.PublicKey}})
	case "tags.create":
		var t struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(body, &t) != nil || !ValidTag(t.Name) {
			doErr(w, 422, "unprocessable_entity", "name is invalid")
			return nil
		}
		m.Tags[t.Name] = true
		writeJSON(w, 201, map[string]any{"tag": map[string]any{"name": t.Name}})
	case "tags.get":
		if !m.Tags[args[0]] {
			doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
			return nil
		}
		writeJSON(w, 200, map[string]any{"tag": map[string]any{"name": args[0]}})
	case "tags.delete":
		if !m.Tags[args[0]] {
			doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
			return nil
		}
		delete(m.Tags, args[0])
		for _, d := range m.Droplets {
			d.Tags = slices.DeleteFunc(d.Tags, func(t string) bool { return t == args[0] })
		}
		writeJSON(w, 204, nil)
	case "tags.assign", "tags.unassign":
		var res struct {
			Resources []struct {
				ID   string `json:"resource_id"`
				Type string `json:"resource_type"`
			} `json:"resources"`
		}
		if json.Unmarshal(body, &res) != nil || len(res.Resources) == 0 {
			doErr(w, 422, "unprocessable_entity", "resources required")
			return nil
		}
		if !m.Tags[args[0]] {
			doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
			return nil
		}
		for _, rr := range res.Resources {
			id, _ := strconv.Atoi(rr.ID)
			d := m.Droplets[id]
			if rr.Type != "droplet" || d == nil || d.Deleted {
				doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
				return nil
			}
			d.Tags = slices.DeleteFunc(d.Tags, func(t string) bool { return t == args[0] })
			if action == "tags.assign" {
				d.Tags = append(d.Tags, args[0])
			}
		}
		writeJSON(w, 204, nil)
	case "firewalls.list":
		var items []map[string]any
		for _, id := range m.FwOrder {
			items = append(items, fwJSON(m.Firewalls[id]))
		}
		m.page(w, r, "firewalls", items)
	case "firewalls.create", "firewalls.update":
		var f Firewall
		if json.Unmarshal(body, &f) != nil {
			doErr(w, 400, "bad_request", "invalid JSON")
			return nil
		}
		if msg := m.checkFirewall(&f); msg != "" {
			doErr(w, 422, "unprocessable_entity", msg)
			return nil
		}
		if action == "firewalls.create" {
			// DigitalOcean does not require unique firewall names; neither
			// does the mock (the adapter must look before creating).
			f.ID = fmt.Sprintf("fb6045f1-cf1d-4ca3-bfac-18832663%04d", m.nextFw)
			m.nextFw++
			m.FwOrder = append(m.FwOrder, f.ID)
			f.Status = "succeeded"
			m.Firewalls[f.ID] = &f
			writeJSON(w, 202, map[string]any{"firewall": fwJSON(&f)})
			return nil
		}
		cur := m.Firewalls[args[0]]
		if cur == nil {
			doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
			return nil
		}
		f.ID, f.Status = cur.ID, "succeeded"
		*cur = f
		writeJSON(w, 200, map[string]any{"firewall": fwJSON(cur)})
	case "droplets.list":
		var items []map[string]any
		for _, id := range m.Order {
			d := m.Droplets[id]
			if d.Deleted || (q.Get("tag_name") != "" && !slices.Contains(d.Tags, q.Get("tag_name"))) ||
				(q.Get("name") != "" && d.Name != q.Get("name")) {
				continue
			}
			items = append(items, m.dropletJSON(d))
		}
		m.page(w, r, "droplets", items)
	case "droplets.get":
		id, _ := strconv.Atoi(args[0])
		d := m.Droplets[id]
		if d == nil || d.Deleted {
			doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
			return nil
		}
		if d.Status == "new" {
			if d.polls++; d.polls > m.ActivePolls {
				d.Status = "active"
			}
		}
		writeJSON(w, 200, map[string]any{"droplet": m.dropletJSON(d)})
	case "droplets.delete":
		id, _ := strconv.Atoi(args[0])
		d := m.Droplets[id]
		if d == nil || d.Deleted {
			doErr(w, 404, "not_found", "The resource you were accessing could not be found.")
			return nil
		}
		d.Deleted, d.Status = true, "archive"
		writeJSON(w, 204, nil)
	case "droplets.create":
		return m.create(w, body)
	case "reserved_ips.list":
		var items []map[string]any
		for _, rip := range m.Reserved {
			it := map[string]any{"ip": rip.IP, "region": map[string]any{"slug": rip.Region}}
			if rip.DropletID != 0 {
				it["droplet"] = map[string]any{"id": rip.DropletID}
			}
			items = append(items, it)
		}
		m.page(w, r, "reserved_ips", items)
	}
	return nil
}

func fwJSON(f *Firewall) map[string]any {
	b, _ := json.Marshal(f)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func (m *Server) checkFirewall(f *Firewall) string {
	switch {
	case !firewallRe.MatchString(f.Name):
		return "name must begin with an alphanumeric character and contain only alphanumerics, '.' and '-'"
	case len(f.Inbound)+len(f.Outbound) == 0:
		return "at least one inbound or outbound rule is required"
	case len(f.Inbound)+len(f.Outbound) > MaxRules:
		return "a firewall can have at most 50 rules"
	case len(f.Tags) > MaxFirewallTags:
		return "a firewall can have at most 5 tags"
	}
	for _, t := range f.Tags {
		if !m.Tags[t] {
			return "tag " + t + " does not exist"
		}
	}
	for _, r := range append(append([]Rule(nil), f.Inbound...), f.Outbound...) {
		if r.Protocol != "tcp" && r.Protocol != "udp" && r.Protocol != "icmp" {
			return "protocol must be tcp, udp or icmp"
		}
		if r.Protocol != "icmp" && !portsRe.MatchString(r.Ports) {
			return "ports must be a port, a range or 0"
		}
	}
	for _, r := range f.Inbound {
		if r.Sources == nil || len(r.Sources.Addresses)+len(r.Sources.Tags) == 0 {
			return "inbound rules need sources"
		}
	}
	for _, r := range f.Outbound {
		if r.Destinations == nil || len(r.Destinations.Addresses)+len(r.Destinations.Tags) == 0 {
			return "outbound rules need destinations"
		}
	}
	return ""
}

func (m *Server) create(w http.ResponseWriter, body []byte) func() {
	var req struct {
		Name     string   `json:"name"`
		Region   string   `json:"region"`
		Size     string   `json:"size"`
		Image    any      `json:"image"`
		SSHKeys  []any    `json:"ssh_keys"`
		IPv6     bool     `json:"ipv6"`
		Tags     []string `json:"tags"`
		UserData string   `json:"user_data"`
		VPC      string   `json:"vpc_uuid"`
	}
	if json.Unmarshal(body, &req) != nil || req.Size == "" || req.Image == nil {
		doErr(w, 422, "unprocessable_entity", "You specified invalid parameters: size and image are required")
		return nil
	}
	if !ValidName(req.Name) {
		doErr(w, 422, "unprocessable_entity", "Name is invalid, only valid hostname characters are allowed (a-z, A-Z, 0-9, . and -)")
		return nil
	}
	region := m.find(m.RegionsData, "slug", req.Region)
	if region == nil || region["available"] != true {
		doErr(w, 422, "unprocessable_entity", "Region is not available")
		return nil
	}
	if !slices.Contains(strList(region["sizes"]), req.Size) || m.SoldOut[req.Region+"/"+req.Size] {
		doErr(w, 422, "unprocessable_entity", "Size is not available in this region.")
		return nil
	}
	img := m.find(m.ImagesData, "slug", fmt.Sprint(req.Image))
	if img == nil {
		img = m.find(m.ImagesData, "id", fmt.Sprint(req.Image))
	}
	if img == nil || !slices.Contains(strList(img["regions"]), req.Region) {
		doErr(w, 422, "unprocessable_entity", "Image is not available in this region")
		return nil
	}
	if len(req.UserData) > MaxUserData {
		doErr(w, 422, "unprocessable_entity", "user_data exceeds 64 KiB")
		return nil
	}
	for _, t := range req.Tags {
		if !ValidTag(t) {
			doErr(w, 422, "unprocessable_entity", "tag "+t+" is invalid")
			return nil
		}
	}
	var keys []string
	for _, k := range req.SSHKeys {
		ks := fmt.Sprint(k)
		found := false
		for _, e := range m.Keys {
			if strconv.Itoa(e.ID) == ks {
				found = true
			}
		}
		if !found {
			doErr(w, 422, "unprocessable_entity", "ssh key "+ks+" not found")
			return nil
		}
		keys = append(keys, ks)
	}
	live := 0
	for _, d := range m.Droplets {
		if !d.Deleted {
			live++
		}
	}
	if live >= m.DropletLimit {
		doErr(w, 422, "unprocessable_entity", "creating this/these droplet(s) will exceed your droplet limit")
		return nil
	}
	for _, t := range req.Tags {
		m.Tags[t] = true // tags given at create are created when missing
	}
	m.nextID++
	m.ipSeq++
	d := &Droplet{ID: m.nextID, Name: req.Name, Region: req.Region, Size: req.Size, Image: fmt.Sprint(req.Image), Tags: req.Tags,
		UserData: req.UserData, SSHKeys: keys, VPC: req.VPC, IPv6: req.IPv6, Status: "new",
		IPv4: fmt.Sprintf("203.0.113.%d", 10+m.ipSeq), PrivateIP: fmt.Sprintf("10.110.0.%d", 10+m.ipSeq)}
	if req.IPv6 {
		d.IPv6Addr = fmt.Sprintf("2001:db8:d0::%x", 16+m.ipSeq)
	}
	m.Droplets[d.ID] = d
	m.Order = append(m.Order, d.ID)
	writeJSON(w, 202, map[string]any{"droplet": m.dropletJSON(d)})
	cp := *d
	cb := m.OnCreate
	return func() {
		if cb != nil {
			cb(cp)
		}
	}
}

func (m *Server) find(list []map[string]any, key, val string) map[string]any {
	for _, it := range list {
		if fmt.Sprint(it[key]) == val {
			return it
		}
	}
	return nil
}

func strList(v any) []string {
	switch l := v.(type) {
	case []string:
		return l
	case []any:
		out := make([]string, 0, len(l))
		for _, x := range l {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	return nil
}

// TagsOf returns a Droplet's tags, sorted.
func (m *Server) TagsOf(id int) []string {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	d := m.Droplets[id]
	if d == nil {
		return nil
	}
	out := slices.Clone(d.Tags)
	sort.Strings(out)
	return out
}

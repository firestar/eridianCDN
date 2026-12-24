// Package gcpmock is an in-process stand-in for the OAuth token endpoint
// and the Compute Engine, Cloud Resource Manager and Cloud Billing Catalog
// APIs the GCP adapter calls: it verifies the signed JWT, requires the
// issued bearer token, keeps instances, firewall rules and operations in
// memory, enforces unique instance names, and injects rate limits, lost
// responses, quota and capacity errors, denied permissions and disabled
// APIs. Nothing reaches Google.
//
// It is shared by the adapter's tests (internal/cloud/gcp) and the
// browser fixture (tools/cloudfixture -mock-apis). It must never be
// imported by the shipped binary: only _test.go files and tools/ use it.
package gcpmock

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Fixture identities.
const (
	Project = "eridian-test-1"
	Email   = "eridian@eridian-test-1.iam.gserviceaccount.com"
	KeyID   = "0123456789abcdef0123456789abcdef01234567"
	// PrivateProject's images exist but are not shared with the service
	// account.
	PrivateProject = "private-proj-1"
)

// API facts the mock checks requests against. The adapter's tests assert
// they equal the adapter's own.
const (
	CloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
	JWTBearerGrant     = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	ComputeServiceID   = "6F81-5844-456A"
	ImageLabel         = "eridian-image"
)

// PublicProjects are the public image projects images.list may read.
var PublicProjects = []string{"ubuntu-os-cloud", "ubuntu-os-pro-cloud", "debian-cloud", "rhel-cloud", "rocky-linux-cloud",
	"almalinux-cloud", "suse-cloud", "opensuse-cloud", "windows-cloud"}

var nameRe = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// ValidName reports whether n is a valid Compute Engine resource name.
func ValidName(n string) bool { return nameRe.MatchString(n) }

var (
	keyOnce sync.Once
	key     *rsa.PrivateKey
	keyPEM  string
)

// Key is the service account key the mock accepts (generated once per
// process; a fixture key, never a real one) and its PKCS#8 PEM.
func Key() (*rsa.PrivateKey, string) {
	keyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		der, _ := x509.MarshalPKCS8PrivateKey(k)
		key, keyPEM = k, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	})
	return key, keyPEM
}

// CredentialJSON is a service account key file for the mock with extra
// fields merged in.
func CredentialJSON(extra map[string]any) []byte {
	_, p := Key()
	m := map[string]any{"type": "service_account", "project_id": Project, "private_key_id": KeyID,
		"private_key": p, "client_email": Email, "client_id": "100000000000000000001",
		"token_uri": "https://oauth2.googleapis.com/token"}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

// Endpoint returns the adapter's Options.Endpoint for a mock served at
// base (no trailing slash).
func Endpoint(base string) func(service string) string {
	return func(service string) string {
		if service == "oauth2" {
			return base + "/oauth2/token"
		}
		return base + "/" + service + "/"
	}
}

// Compute Engine request bodies (the fields the mock reads).
type InsertBody struct {
	Name              string            `json:"name"`
	MachineType       string            `json:"machineType"`
	Labels            map[string]string `json:"labels"`
	Tags              *InstanceTags     `json:"tags,omitempty"`
	Disks             []AttachedDisk    `json:"disks"`
	NetworkInterfaces []NetworkIface    `json:"networkInterfaces"`
	Metadata          Metadata          `json:"metadata"`
}

type InstanceTags struct {
	Items []string `json:"items"`
}

type AttachedDisk struct {
	Boot             bool       `json:"boot"`
	AutoDelete       bool       `json:"autoDelete"`
	InitializeParams DiskParams `json:"initializeParams"`
}

type DiskParams struct {
	SourceImage string            `json:"sourceImage"`
	DiskSizeGb  string            `json:"diskSizeGb"`
	DiskType    string            `json:"diskType"`
	Labels      map[string]string `json:"labels"`
}

type NetworkIface struct {
	Subnetwork    string         `json:"subnetwork"`
	AccessConfigs []AccessConfig `json:"accessConfigs,omitempty"`
}

type AccessConfig struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type Metadata struct {
	Fingerprint string         `json:"fingerprint,omitempty"`
	Items       []MetadataItem `json:"items"`
}

type MetadataItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type FirewallAllowed struct {
	IPProtocol string   `json:"IPProtocol"`
	Ports      []string `json:"ports"`
}

// Firewall is a Compute Engine firewall rule.
type Firewall struct {
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	Network      string            `json:"network"`
	Direction    string            `json:"direction"`
	Priority     int               `json:"priority"`
	SourceRanges []string          `json:"sourceRanges"`
	TargetTags   []string          `json:"targetTags"`
	Allowed      []FirewallAllowed `json:"allowed"`
	Disabled     bool              `json:"disabled,omitempty"`
}

// Inst is an instance instances.insert created.
type Inst struct {
	Name, Zone, Status string
	Body               InsertBody
	Raw                map[string]any
	Script             string
	// NatIP is the instance's external address (with an access config);
	// Metadata its current metadata (setMetadata changes it; Fingerprint
	// counts versions); Console what serial port 1 shows (SetConsole).
	NatIP    string
	Metadata Metadata
	Console  string
	// TagsFingerprint versions the network tags (setTags, card D5).
	TagsFingerprint string
}

// SetConsole sets serial port 1 output of zone/name.
func (m *Server) SetConsole(zone, name, text string) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if inst, ok := m.Insts[zone+"/"+name]; ok {
		inst.Console = text
	}
}

// Fail is a queued HTTP failure answer.
type Fail struct {
	Status int
	Reason string
}

type operation struct {
	name, zone, inst, kind string
	polls                  int
	errCode                string
	errStatus              int
	done                   bool
}

// Server is the mock. Lock Mu (or use Set) to change its fields while it
// serves. Set URL to the base URL it is served at before the first
// request (the token audience is URL+"/oauth2/token").
type Server struct {
	URL string

	Mu          sync.Mutex
	Insts       map[string]*Inst // zone/name
	Order       []string
	ops         map[string]*operation
	opSerial    int
	Calls       map[string]int
	Fail        map[string][]Fail   // queued HTTP failures per action
	Lose        map[string]int      // process, then answer 500
	OpFail      map[string][]string // queued operation error codes per action (insert, delete)
	OpPolls     int                 // waits before an operation is DONE
	Denied      map[string]bool     // IAM permissions not granted
	Disabled    map[string]bool     // service -> SERVICE_DISABLED
	Tokens      map[string]bool
	BadJWT      int
	LastFilter  string
	SKUPageSize int
	// OnInsert is called (after the answer) when an instance starts
	// running.
	OnInsert func(inst Inst)
	// ExtraTypes are generated machine types per zone (large catalogs);
	// TypePage is the machineTypes.list page size (default 500).
	ExtraTypes map[string][]map[string]any
	TypePage   int
	Firewalls  map[string]Firewall // global firewall rules by name
	ImagePage  int                 // images.list page size (default 500)
	// Reserved are reserved static external addresses (addresses.list,
	// card D5).
	Reserved []string
}

// New returns a mock with the fixture project, zones, subnetworks,
// images, prices and one operator firewall rule.
func New() *Server {
	return &Server{Insts: map[string]*Inst{}, ops: map[string]*operation{}, Calls: map[string]int{},
		Fail: map[string][]Fail{}, Lose: map[string]int{}, OpFail: map[string][]string{}, Denied: map[string]bool{},
		Disabled: map[string]bool{}, Tokens: map[string]bool{}, SKUPageSize: 3, ExtraTypes: map[string][]map[string]any{},
		Firewalls: map[string]Firewall{
			// An operator's own rule: never changed by the adapter.
			"allow-https-edge": {Name: "allow-https-edge", Network: "projects/" + Project + "/global/networks/default",
				Direction: "INGRESS", Priority: 900, SourceRanges: []string{"0.0.0.0/0"}, TargetTags: []string{"eridian-edge"},
				Allowed: []FirewallAllowed{{IPProtocol: "tcp", Ports: []string{"443"}}}},
		}}
}

// Count is how often action ("instances.insert", "firewalls.insert" …)
// was called.
func (m *Server) Count(action string) int {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return m.Calls[action]
}

// Instances lists instances in creation order.
func (m *Server) Instances() []Inst {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	var out []Inst
	for _, k := range m.Order {
		out = append(out, *m.Insts[k])
	}
	return out
}

// SetStatus sets an instance's status.
func (m *Server) SetStatus(zone, name, status string) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.Insts[zone+"/"+name].Status = status
}

// Set runs fn with Mu held.
func (m *Server) Set(fn func(m *Server)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

var googleStatus = map[int]string{400: "INVALID_ARGUMENT", 401: "UNAUTHENTICATED", 403: "PERMISSION_DENIED", 404: "NOT_FOUND",
	409: "ALREADY_EXISTS", 429: "RESOURCE_EXHAUSTED", 500: "INTERNAL", 503: "UNAVAILABLE"}

func gErr(w http.ResponseWriter, status int, reason, msg string) {
	e := map[string]any{"code": status, "message": msg, "status": googleStatus[status],
		"errors": []map[string]string{{"reason": reason, "message": msg, "domain": "global"}}}
	if reason == "SERVICE_DISABLED" {
		e["errors"] = []map[string]string{{"reason": "accessNotConfigured", "message": msg, "domain": "usageLimits"}}
		e["details"] = []map[string]string{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "SERVICE_DISABLED"}}
	}
	writeJSON(w, status, map[string]any{"error": e})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Route names the API method of a request ("" when the mock has none).
func Route(method, path string) (action string, args []string) {
	p := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/oauth2/token" && method == http.MethodPost:
		return "token", nil
	case len(p) == 3 && p[0] == "crm" && p[1] == "projects" && strings.HasSuffix(p[2], ":testIamPermissions"):
		return "testIamPermissions", []string{strings.TrimSuffix(p[2], ":testIamPermissions")}
	case len(p) == 4 && p[0] == "billing" && p[1] == "services" && p[3] == "skus":
		return "skus", []string{p[2]}
	case len(p) < 3 || p[0] != "compute" || p[1] != "projects":
		return "", nil
	}
	proj, rest := p[2], p[3:]
	switch {
	case len(rest) == 0 && method == http.MethodGet:
		return "projects.get", []string{proj}
	case len(rest) == 1 && rest[0] == "zones":
		return "zones.list", []string{proj}
	case len(rest) == 3 && rest[0] == "zones" && rest[2] == "machineTypes" && method == http.MethodGet:
		return "machineTypes.list", []string{proj, rest[1]}
	case len(rest) == 3 && rest[0] == "regions" && rest[2] == "subnetworks" && method == http.MethodGet:
		return "subnetworks.list", []string{proj, rest[1]}
	case len(rest) == 4 && rest[0] == "regions" && rest[2] == "subnetworks" && method == http.MethodGet:
		return "subnetworks.get", []string{proj, rest[1], rest[3]}
	case len(rest) == 2 && rest[0] == "global" && rest[1] == "firewalls" && method == http.MethodPost:
		return "firewalls.insert", []string{proj}
	case len(rest) == 3 && rest[0] == "global" && rest[1] == "firewalls" && method == http.MethodGet:
		return "firewalls.get", []string{proj, rest[2]}
	case len(rest) == 3 && rest[0] == "global" && rest[1] == "firewalls" && method == http.MethodPatch:
		return "firewalls.patch", []string{proj, rest[2]}
	case len(rest) == 5 && rest[0] == "zones" && rest[2] == "instances" && rest[4] == "serialPort" && method == http.MethodGet:
		return "instances.getSerialPortOutput", []string{proj, rest[1], rest[3]}
	case len(rest) == 5 && rest[0] == "zones" && rest[2] == "instances" && rest[4] == "setMetadata" && method == http.MethodPost:
		return "instances.setMetadata", []string{proj, rest[1], rest[3]}
	case len(rest) == 5 && rest[0] == "zones" && rest[2] == "instances" && rest[4] == "setTags" && method == http.MethodPost:
		return "instances.setTags", []string{proj, rest[1], rest[3]}
	case len(rest) == 3 && rest[0] == "regions" && rest[2] == "addresses" && method == http.MethodGet:
		return "addresses.list", []string{proj, rest[1]}
	case len(rest) == 2 && rest[0] == "aggregated" && rest[1] == "machineTypes":
		return "machineTypes.aggregatedList", []string{proj}
	case len(rest) == 2 && rest[0] == "aggregated" && rest[1] == "subnetworks":
		return "subnetworks.aggregatedList", []string{proj}
	case len(rest) == 4 && rest[0] == "global" && rest[1] == "images" && rest[2] == "family":
		return "images.getFromFamily", []string{proj, rest[3]}
	case len(rest) == 2 && rest[0] == "global" && rest[1] == "images":
		return "images.list", []string{proj}
	case len(rest) == 3 && rest[0] == "global" && rest[1] == "images":
		return "images.get", []string{proj, rest[2]}
	case len(rest) == 3 && rest[0] == "zones" && rest[2] == "instances" && method == http.MethodPost:
		return "instances.insert", []string{proj, rest[1]}
	case len(rest) == 4 && rest[0] == "zones" && rest[2] == "instances" && method == http.MethodGet:
		return "instances.get", []string{proj, rest[1], rest[3]}
	case len(rest) == 4 && rest[0] == "zones" && rest[2] == "instances" && method == http.MethodDelete:
		return "instances.delete", []string{proj, rest[1], rest[3]}
	case len(rest) == 5 && rest[0] == "zones" && rest[2] == "operations" && rest[4] == "wait" && method == http.MethodPost:
		return "zoneOperations.wait", []string{proj, rest[1], rest[3]}
	}
	return "", nil
}

// ServeHTTP answers /oauth2/token, /compute/…, /crm/… and /billing/…
// requests.
func (m *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action, args := Route(r.Method, r.URL.Path)
	if action == "" {
		gErr(w, 404, "notFound", "no such method "+r.Method+" "+r.URL.Path)
		return
	}
	body, _ := io.ReadAll(r.Body)
	m.Mu.Lock()
	m.Calls[action]++
	if q := m.Fail[action]; len(q) > 0 {
		f := q[0]
		m.Fail[action] = q[1:]
		m.Mu.Unlock()
		if action == "token" {
			writeJSON(w, f.Status, map[string]string{"error": f.Reason, "error_description": "injected"})
			return
		}
		gErr(w, f.Status, f.Reason, "injected "+f.Reason)
		return
	}
	lose := m.Lose[action] > 0
	if lose {
		m.Lose[action]--
	}
	m.Mu.Unlock()
	if action != "token" && !m.authorized(r) {
		gErr(w, 401, "authError", "Request had invalid authentication credentials.")
		return
	}
	rec := httptest.NewRecorder()
	var after func()
	switch action {
	case "token":
		m.token(rec, r, body)
	default:
		after = m.handle(rec, r, action, args, body)
	}
	if lose {
		// The request took effect, but the answer is lost.
		gErr(w, 500, "backendError", "lost response")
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

func (m *Server) authorized(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return ok && m.Tokens[tok]
}

// token verifies the RS256 JWT assertion and issues an access token.
func (m *Server) token(w http.ResponseWriter, r *http.Request, body []byte) {
	form, _ := url.ParseQuery(string(body))
	bad := func(why string) {
		m.Mu.Lock()
		m.BadJWT++
		m.Mu.Unlock()
		writeJSON(w, 400, map[string]string{"error": "invalid_grant", "error_description": why})
	}
	if form.Get("grant_type") != JWTBearerGrant {
		bad("unsupported grant type")
		return
	}
	parts := strings.Split(form.Get("assertion"), ".")
	if len(parts) != 3 {
		bad("malformed assertion")
		return
	}
	enc := base64.RawURLEncoding
	hb, _ := enc.DecodeString(parts[0])
	cb, _ := enc.DecodeString(parts[1])
	sig, _ := enc.DecodeString(parts[2])
	var hdr map[string]string
	var claims struct {
		Iss, Scope, Aud string
		Iat, Exp        int64
	}
	if json.Unmarshal(hb, &hdr) != nil || json.Unmarshal(cb, &claims) != nil || hdr["alg"] != "RS256" || hdr["kid"] != KeyID {
		bad("malformed assertion")
		return
	}
	k, _ := Key()
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&k.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		bad("Invalid JWT Signature.")
		return
	}
	if claims.Iss != Email || claims.Aud != Endpoint(m.URL)("oauth2") || claims.Scope != CloudPlatformScope || claims.Exp-claims.Iat != 3600 {
		bad("Invalid JWT claims.")
		return
	}
	m.Mu.Lock()
	tok := fmt.Sprintf("ya29.mock-%d", len(m.Tokens)+1)
	m.Tokens[tok] = true
	m.Mu.Unlock()
	writeJSON(w, 200, map[string]any{"access_token": tok, "expires_in": 3599, "token_type": "Bearer"})
}

// zoneRegion is the region of zone ("us-central1-a" -> "us-central1").
func zoneRegion(zone string) string {
	if i := strings.LastIndexByte(zone, '-'); i > 0 {
		return zone[:i]
	}
	return zone
}

func publicProject(p string) bool {
	for _, x := range PublicProjects {
		if x == p {
			return true
		}
	}
	return false
}

// page writes one page of items (pageToken is the start offset).
func (m *Server) page(w http.ResponseWriter, q url.Values, items []map[string]any, size int) {
	if size <= 0 {
		size = 500
	}
	if n, _ := strconv.Atoi(q.Get("maxResults")); n > 0 && n < size {
		size = n
	}
	start, _ := strconv.Atoi(q.Get("pageToken"))
	start = min(start, len(items))
	end := min(start+size, len(items))
	out := map[string]any{"items": items[start:end]}
	if end < len(items) {
		out["nextPageToken"] = strconv.Itoa(end)
	}
	writeJSON(w, 200, out)
}

func imageJSON(key string) map[string]any {
	proj, name, _ := strings.Cut(key, "/")
	out := map[string]any{"kind": "compute#image", "name": name, "status": "READY",
		"selfLink": "https://www.googleapis.com/compute/v1/projects/" + proj + "/global/images/" + name}
	for k, v := range images[key] {
		out[k] = v
	}
	return out
}

func (m *Server) handle(w http.ResponseWriter, r *http.Request, action string, args []string, body []byte) (after func()) {
	publicList := action == "images.list" && publicProject(args[0])
	if len(args) > 0 && action != "skus" && action != "images.getFromFamily" && action != "images.get" && !publicList && args[0] != Project {
		gErr(w, 403, "forbidden", "Required permission on project "+args[0])
		return nil
	}
	service := "compute"
	switch action {
	case "testIamPermissions":
		service = "crm"
	case "skus":
		service = "billing"
	}
	m.Mu.Lock()
	disabled := m.Disabled[service]
	m.Mu.Unlock()
	if disabled {
		gErr(w, 403, "SERVICE_DISABLED", service+" API has not been used in project "+Project+" before or it is disabled.")
		return nil
	}
	q := r.URL.Query()
	switch action {
	case "testIamPermissions":
		var in struct {
			Permissions []string `json:"permissions"`
		}
		_ = json.Unmarshal(body, &in)
		var granted []string
		m.Mu.Lock()
		for _, p := range in.Permissions {
			if !m.Denied[p] {
				granted = append(granted, p)
			}
		}
		m.Mu.Unlock()
		writeJSON(w, 200, map[string]any{"permissions": granted})
	case "projects.get":
		writeJSON(w, 200, map[string]any{"kind": "compute#project", "name": Project, "id": "123456789012"})
	case "zones.list":
		var items []map[string]any
		for _, z := range zones {
			it := map[string]any{"name": z.name, "status": z.status, "description": z.name,
				"region": "https://www.googleapis.com/compute/v1/projects/" + Project + "/regions/" + zoneRegion(z.name)}
			if z.deprecated != "" {
				it["deprecated"] = map[string]string{"state": z.deprecated}
			}
			items = append(items, it)
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case "machineTypes.list":
		zone := args[1]
		known := false
		for _, z := range zones {
			known = known || z.name == zone
		}
		if !known {
			gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/zones/"+zone+"' was not found")
			return nil
		}
		var all []map[string]any
		for _, t := range offered[zone] {
			mt := map[string]any{"name": t, "zone": zone}
			for k, v := range machineTypes[t] {
				mt[k] = v
			}
			all = append(all, mt)
		}
		m.Mu.Lock()
		all = append(all, m.ExtraTypes[zone]...)
		size := m.TypePage
		m.Mu.Unlock()
		m.page(w, q, all, size)
	case "subnetworks.list":
		var items []map[string]string
		for _, s := range subnets["regions/"+args[1]] {
			items = append(items, s)
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case "subnetworks.get":
		subs := append(append([]map[string]string(nil), subnets["regions/"+args[1]]...), sharedSubnets["regions/"+args[1]]...)
		for _, s := range subs {
			if s["name"] == args[2] {
				out := map[string]string{}
				for k, v := range s {
					out[k] = v
				}
				if !strings.Contains(out["network"], "/") {
					out["network"] = "https://www.googleapis.com/compute/v1/projects/" + Project + "/global/networks/" + out["network"]
				}
				writeJSON(w, 200, out)
				return nil
			}
		}
		gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/regions/"+args[1]+"/subnetworks/"+args[2]+"' was not found")
	case "firewalls.get":
		m.Mu.Lock()
		fw, ok := m.Firewalls[args[1]]
		m.Mu.Unlock()
		if !ok {
			gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/global/firewalls/"+args[1]+"' was not found")
			return nil
		}
		writeJSON(w, 200, fw)
	case "firewalls.patch":
		var patch struct {
			SourceRanges []string          `json:"sourceRanges"`
			Allowed      []FirewallAllowed `json:"allowed"`
		}
		m.Mu.Lock()
		fw, ok := m.Firewalls[args[1]]
		if ok && json.Unmarshal(body, &patch) == nil {
			if patch.SourceRanges != nil {
				fw.SourceRanges = patch.SourceRanges
			}
			if patch.Allowed != nil {
				fw.Allowed = patch.Allowed
			}
			m.Firewalls[args[1]] = fw
		}
		m.opSerial++
		name := fmt.Sprintf("operation-%d-firewall", m.opSerial)
		m.Mu.Unlock()
		if !ok {
			gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/global/firewalls/"+args[1]+"' was not found")
			return nil
		}
		writeJSON(w, 200, map[string]any{"kind": "compute#operation", "name": name, "status": "RUNNING", "operationType": "patch"})
	case "instances.getSerialPortOutput":
		m.Mu.Lock()
		inst, ok := m.Insts[args[1]+"/"+args[2]]
		out := ""
		if ok {
			out = inst.Console
		}
		m.Mu.Unlock()
		if !ok || q.Get("port") != "1" {
			gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/zones/"+args[1]+"/instances/"+args[2]+"' was not found")
			return nil
		}
		writeJSON(w, 200, map[string]any{"kind": "compute#serialPortOutput", "contents": out, "start": "0", "next": strconv.Itoa(len(out))})
	case "instances.setMetadata":
		var md Metadata
		m.Mu.Lock()
		inst, ok := m.Insts[args[1]+"/"+args[2]]
		stale := ok && (json.Unmarshal(body, &md) != nil || md.Fingerprint != inst.Metadata.Fingerprint)
		var op map[string]any
		if ok && !stale {
			inst.Metadata = Metadata{Fingerprint: inst.Metadata.Fingerprint + "x", Items: md.Items}
			op = m.newOp(args[1], args[2], "setMetadata")
		}
		m.Mu.Unlock()
		switch {
		case !ok:
			gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/zones/"+args[1]+"/instances/"+args[2]+"' was not found")
		case stale:
			gErr(w, 412, "conditionNotMet", "Supplied fingerprint does not match current metadata fingerprint.")
		default:
			writeJSON(w, 200, op)
		}
	case "instances.setTags":
		// Card D5: network tags with fingerprint (412 when stale).
		var tags struct {
			Items       []string `json:"items"`
			Fingerprint string   `json:"fingerprint"`
		}
		m.Mu.Lock()
		inst, ok := m.Insts[args[1]+"/"+args[2]]
		stale := ok && (json.Unmarshal(body, &tags) != nil || tags.Fingerprint != inst.TagsFingerprint)
		var op map[string]any
		if ok && !stale {
			if inst.Body.Tags == nil {
				inst.Body.Tags = &InstanceTags{}
			}
			inst.Body.Tags.Items, inst.TagsFingerprint = tags.Items, inst.TagsFingerprint+"t"
			op = m.newOp(args[1], args[2], "setTags")
		}
		m.Mu.Unlock()
		switch {
		case !ok:
			gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/zones/"+args[1]+"/instances/"+args[2]+"' was not found")
		case stale:
			gErr(w, 412, "conditionNotMet", "Supplied fingerprint does not match current tags fingerprint.")
		default:
			writeJSON(w, 200, op)
		}
	case "addresses.list":
		m.Mu.Lock()
		var items []any
		for _, a := range m.Reserved {
			if q.Get("filter") == "" || strings.Contains(q.Get("filter"), `"`+a+`"`) {
				items = append(items, map[string]any{"address": a, "status": "IN_USE"})
			}
		}
		m.Mu.Unlock()
		writeJSON(w, 200, map[string]any{"kind": "compute#addressList", "items": items})
	case "firewalls.insert":
		var fw Firewall
		if json.Unmarshal(body, &fw) != nil || !nameRe.MatchString(fw.Name) || len(fw.Allowed) == 0 || len(fw.TargetTags) != 1 ||
			!strings.HasPrefix(fw.Network, "projects/"+Project+"/global/networks/") || fw.Direction != "INGRESS" {
			gErr(w, 400, "invalid", "Invalid value for field 'resource'")
			return nil
		}
		m.Mu.Lock()
		if _, ok := m.Firewalls[fw.Name]; ok {
			m.Mu.Unlock()
			gErr(w, 409, "alreadyExists", "The resource 'projects/"+Project+"/global/firewalls/"+fw.Name+"' already exists")
			return nil
		}
		m.Firewalls[fw.Name] = fw
		m.opSerial++
		name := fmt.Sprintf("operation-%d-firewall", m.opSerial)
		m.Mu.Unlock()
		writeJSON(w, 200, map[string]any{"kind": "compute#operation", "name": name, "status": "RUNNING", "operationType": "insert"})
	case "machineTypes.aggregatedList":
		m.Mu.Lock()
		m.LastFilter = q.Get("filter")
		m.Mu.Unlock()
		want := map[string]bool{}
		for _, mm := range filterNameRe.FindAllStringSubmatch(q.Get("filter"), -1) {
			want[mm[1]] = true
		}
		items := map[string]any{}
		for zone, types := range offered {
			var list []map[string]any
			for _, t := range types {
				if !want[t] {
					continue
				}
				mt := map[string]any{"name": t, "zone": zone}
				for k, v := range machineTypes[t] {
					mt[k] = v
				}
				list = append(list, mt)
			}
			items["zones/"+zone] = map[string]any{"machineTypes": list}
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case "subnetworks.aggregatedList":
		items := map[string]any{"regions/asia-east1": map[string]any{"warning": map[string]string{"code": "NO_RESULTS_ON_PAGE"}}}
		for k, v := range subnets {
			items[k] = map[string]any{"subnetworks": v}
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case "images.getFromFamily":
		best := ""
		for key, im := range images {
			_, dep := im["deprecated"]
			if strings.HasPrefix(key, args[0]+"/") && im["family"] == args[1] && !dep && (best == "" ||
				fmt.Sprint(im["creationTimestamp"]) > fmt.Sprint(images[best]["creationTimestamp"])) {
				best = key
			}
		}
		if best == "" {
			gErr(w, 404, "notFound", "The resource 'projects/"+args[0]+"/global/images/family/"+args[1]+"' was not found")
			return nil
		}
		writeJSON(w, 200, imageJSON(best))
	case "images.list":
		var items []map[string]any
		var keys []string
		for key := range images {
			if strings.HasPrefix(key, args[0]+"/") {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			items = append(items, imageJSON(k))
		}
		m.Mu.Lock()
		size := m.ImagePage
		m.Mu.Unlock()
		m.page(w, q, items, size)
	case "images.get":
		if args[0] == PrivateProject {
			gErr(w, 403, "forbidden", "Required 'compute.images.get' permission for 'projects/"+args[0]+"/global/images/"+args[1]+"'")
			return nil
		}
		if _, ok := images[args[0]+"/"+args[1]]; !ok {
			gErr(w, 404, "notFound", "The resource 'projects/"+args[0]+"/global/images/"+args[1]+"' was not found")
			return nil
		}
		writeJSON(w, 200, imageJSON(args[0]+"/"+args[1]))
	case "skus":
		if args[0] != ComputeServiceID {
			gErr(w, 404, "notFound", "service not found")
			return nil
		}
		size, _ := strconv.Atoi(q.Get("pageSize"))
		m.Mu.Lock()
		size = min(max(size, 1), m.SKUPageSize)
		m.Mu.Unlock()
		start, _ := strconv.Atoi(q.Get("pageToken"))
		end := min(start+size, len(SKUs))
		next := ""
		if end < len(SKUs) {
			next = strconv.Itoa(end)
		}
		writeJSON(w, 200, map[string]any{"skus": SKUs[start:end], "nextPageToken": next})
	case "instances.insert":
		return m.insert(w, args[1], body)
	case "instances.get":
		m.Mu.Lock()
		inst, ok := m.Insts[args[1]+"/"+args[2]]
		var g map[string]any
		if ok && inst.Status != "DELETED" {
			g = instanceJSON(inst)
		}
		var after func()
		for _, op := range m.ops {
			if op.zone == args[1] && op.inst == args[2] && !op.done {
				if fn := m.tick(op); fn != nil {
					after = fn
				}
			}
		}
		m.Mu.Unlock()
		if g == nil {
			gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/zones/"+args[1]+"/instances/"+args[2]+"' was not found")
			return after
		}
		writeJSON(w, 200, g)
		return after
	case "instances.delete":
		m.Mu.Lock()
		inst, ok := m.Insts[args[1]+"/"+args[2]]
		if !ok || inst.Status == "DELETED" {
			m.Mu.Unlock()
			gErr(w, 404, "notFound", "The resource 'projects/"+Project+"/zones/"+args[1]+"/instances/"+args[2]+"' was not found")
			return nil
		}
		inst.Status = "STOPPING"
		op := m.newOp(args[1], args[2], "delete")
		m.Mu.Unlock()
		writeJSON(w, 200, op)
	case "zoneOperations.wait":
		return m.waitOp(w, args[1], args[2])
	}
	return nil
}

func instanceJSON(inst *Inst) map[string]any {
	ip := map[string]any{"networkIP": "10.128.0." + strconv.Itoa(len(inst.Name)%200+2)}
	if len(inst.Body.NetworkInterfaces) > 0 && len(inst.Body.NetworkInterfaces[0].AccessConfigs) > 0 {
		ip["accessConfigs"] = []map[string]string{{"type": "ONE_TO_ONE_NAT", "natIP": inst.NatIP}}
	}
	tags := map[string]any{"items": []string{}, "fingerprint": inst.TagsFingerprint}
	if inst.Body.Tags != nil && inst.Body.Tags.Items != nil {
		tags["items"] = inst.Body.Tags.Items
	}
	return map[string]any{"kind": "compute#instance", "name": inst.Name, "status": inst.Status, "labels": inst.Body.Labels,
		"zone":              "https://www.googleapis.com/compute/v1/projects/" + Project + "/zones/" + inst.Zone,
		"networkInterfaces": []map[string]any{ip}, "metadata": inst.Metadata, "tags": tags}
}

// newOp registers an operation (Mu held) and returns its JSON.
func (m *Server) newOp(zone, inst, kind string) map[string]any {
	m.opSerial++
	op := &operation{name: fmt.Sprintf("operation-%d-%s", m.opSerial, kind), zone: zone, inst: inst, kind: kind}
	if q := m.OpFail[kind]; len(q) > 0 {
		op.errCode, m.OpFail[kind] = q[0], q[1:]
		op.errStatus = 403
		if strings.Contains(op.errCode, "RESOURCE_POOL") {
			op.errStatus = 503
		}
	}
	m.ops[op.name] = op
	return opJSON(op)
}

func opJSON(op *operation) map[string]any {
	out := map[string]any{"kind": "compute#operation", "name": op.name, "status": "RUNNING", "operationType": op.kind,
		"targetLink": "https://www.googleapis.com/compute/v1/projects/" + Project + "/zones/" + op.zone + "/instances/" + op.inst}
	if op.done {
		out["status"] = "DONE"
		if op.errCode != "" {
			out["httpErrorStatusCode"] = op.errStatus
			out["error"] = map[string]any{"errors": []map[string]string{{"code": op.errCode, "message": "injected " + op.errCode +
				": Quota 'CPUS' exceeded. Limit: 8.0 in region " + zoneRegion(op.zone) + "."}}}
		}
	}
	return out
}

var (
	machineTypeURLRe = regexp.MustCompile(`^zones/([a-z0-9-]+)/machineTypes/([a-z0-9-]+)$`)
	diskTypeURLRe    = regexp.MustCompile(`^zones/([a-z0-9-]+)/diskTypes/pd-balanced$`)
	imageURLRe       = regexp.MustCompile(`^projects/([a-z0-9-]+)/global/images/([a-z0-9-]+)$`)
	subnetURLRe      = regexp.MustCompile(`^regions/([a-z0-9-]+)/subnetworks/([a-z0-9-]+)$`)
)

func (m *Server) insert(w http.ResponseWriter, zone string, body []byte) func() {
	var in InsertBody
	var raw map[string]any
	if json.Unmarshal(body, &in) != nil || json.Unmarshal(body, &raw) != nil {
		gErr(w, 400, "invalid", "malformed body")
		return nil
	}
	mt := machineTypeURLRe.FindStringSubmatch(in.MachineType)
	if !nameRe.MatchString(in.Name) || mt == nil || mt[1] != zone || len(in.Disks) != 1 || len(in.NetworkInterfaces) != 1 {
		gErr(w, 400, "invalid", "Invalid value for field 'resource'")
		return nil
	}
	isOffered := false
	for _, t := range offered[zone] {
		isOffered = isOffered || t == mt[2]
	}
	d := in.Disks[0].InitializeParams
	im := imageURLRe.FindStringSubmatch(d.SourceImage)
	dt := diskTypeURLRe.FindStringSubmatch(d.DiskType)
	sn := subnetURLRe.FindStringSubmatch(in.NetworkInterfaces[0].Subnetwork)
	switch {
	case !isOffered:
		gErr(w, 400, "invalid", "Invalid value for field 'resource.machineType'")
		return nil
	case im == nil || images[im[1]+"/"+im[2]] == nil:
		gErr(w, 404, "notFound", "The resource image was not found")
		return nil
	case dt == nil || dt[1] != zone:
		gErr(w, 400, "invalid", "Invalid value for field 'resource.disks[0].initializeParams.diskType'")
		return nil
	case sn == nil || sn[1] != zoneRegion(zone):
		gErr(w, 400, "invalid", "Invalid value for field 'resource.networkInterfaces[0].subnetwork'")
		return nil
	}
	m.Mu.Lock()
	key := zone + "/" + in.Name
	if cur, ok := m.Insts[key]; ok && cur.Status != "DELETED" {
		m.Mu.Unlock()
		gErr(w, 409, "alreadyExists", "The resource 'projects/"+Project+"/zones/"+zone+"/instances/"+in.Name+"' already exists")
		return nil
	}
	inst := &Inst{Name: in.Name, Zone: zone, Status: "PROVISIONING", Body: in, Raw: raw,
		NatIP: fmt.Sprintf("203.0.113.%d", len(m.Order)%250+1), Metadata: Metadata{Fingerprint: "fp1", Items: in.Metadata.Items}}
	if len(in.Metadata.Items) == 1 {
		inst.Script = in.Metadata.Items[0].Value
	}
	if _, ok := m.Insts[key]; !ok {
		m.Order = append(m.Order, key)
	}
	m.Insts[key] = inst
	op := m.newOp(zone, in.Name, "insert")
	m.Mu.Unlock()
	writeJSON(w, 200, op)
	return nil
}

func (m *Server) waitOp(w http.ResponseWriter, zone, name string) func() {
	m.Mu.Lock()
	op, ok := m.ops[name]
	if !ok || op.zone != zone {
		m.Mu.Unlock()
		gErr(w, 404, "notFound", "operation not found")
		return nil
	}
	after := m.tick(op)
	out := opJSON(op)
	m.Mu.Unlock()
	writeJSON(w, 200, out)
	return after
}

// tick advances an operation by one poll (Mu held); an operation finishes
// after OpPolls polls. Instance reads tick too, so an operation nobody
// waits on (lost insert answer) still completes, as on Google.
func (m *Server) tick(op *operation) (after func()) {
	op.polls++
	if op.done || op.polls <= m.OpPolls {
		return nil
	}
	op.done = true
	inst := m.Insts[op.zone+"/"+op.inst]
	switch {
	case op.kind == "insert" && op.errCode != "":
		inst.Status = "DELETED"
	case op.kind == "insert":
		inst.Status = "RUNNING"
		if m.OnInsert != nil {
			snapshot, fn := *inst, m.OnInsert
			after = func() { fn(snapshot) }
		}
	case op.kind == "delete" && op.errCode == "":
		inst.Status = "DELETED"
	}
	return after
}

package gcp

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
	"testing"
	"time"

	"meridian/internal/cloud"
)

// mockGCP is an in-process stand-in for the OAuth token endpoint and the
// Compute Engine, Cloud Resource Manager and Cloud Billing Catalog APIs:
// it verifies the signed JWT, requires the issued bearer token, keeps
// instances and operations in memory, enforces unique instance names, and
// injects rate limits, lost responses, quota and capacity errors, denied
// permissions and disabled APIs. Nothing reaches Google.
const (
	mockProject = "meridian-test-1"
	mockEmail   = "meridian@meridian-test-1.iam.gserviceaccount.com"
	mockKeyID   = "0123456789abcdef0123456789abcdef01234567"
)

var (
	keyOnce sync.Once
	testKey *rsa.PrivateKey
	keyPEM  string
)

func mockKey() (*rsa.PrivateKey, string) {
	keyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		der, _ := x509.MarshalPKCS8PrivateKey(k)
		testKey, keyPEM = k, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	})
	return testKey, keyPEM
}

// testCredJSON is a service account key file (fixture key generated per
// test run) with extra fields merged in.
func testCredJSON(extra map[string]any) []byte {
	_, p := mockKey()
	m := map[string]any{"type": "service_account", "project_id": mockProject, "private_key_id": mockKeyID,
		"private_key": p, "client_email": mockEmail, "client_id": "100000000000000000001",
		"token_uri": "https://oauth2.googleapis.com/token"}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func testCred(extra map[string]any) cloud.Credential {
	return cloud.Credential{Ref: "gcp-test", Data: testCredJSON(extra)}
}

type mockInst struct {
	Name, Zone, Status string
	Body               insertBody
	Raw                map[string]any
	Script             string
}

type mockFail struct {
	status int
	reason string
}

type mockOp struct {
	name, zone, inst, kind string
	polls                  int
	errCode                string
	errStatus              int
	done                   bool
}

type mockGCP struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	insts       map[string]*mockInst // zone/name
	order       []string
	ops         map[string]*mockOp
	opSerial    int
	calls       map[string]int
	fail        map[string][]mockFail // queued HTTP failures per action
	lose        map[string]int        // process, then answer 500
	opFail      map[string][]string   // queued operation error codes per action (insert, delete)
	opPolls     int                   // waits before an operation is DONE
	denied      map[string]bool       // IAM permissions not granted
	disabled    map[string]bool       // service -> SERVICE_DISABLED
	tokens      map[string]bool
	badJWT      int
	lastFilter  string
	skuPageSize int
	onInsert    func(inst mockInst)
}

func newMock(t *testing.T) *mockGCP {
	m := &mockGCP{t: t, insts: map[string]*mockInst{}, ops: map[string]*mockOp{}, calls: map[string]int{},
		fail: map[string][]mockFail{}, lose: map[string]int{}, opFail: map[string][]string{}, denied: map[string]bool{},
		disabled: map[string]bool{}, tokens: map[string]bool{}, skuPageSize: 3}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockGCP) endpoint(service string) string {
	if service == "oauth2" {
		return m.srv.URL + "/oauth2/token"
	}
	return m.srv.URL + "/" + service + "/"
}

// provider returns an adapter wired to the mock with fast retries.
func (m *mockGCP) provider() *Provider {
	return New(Options{Endpoint: m.endpoint, Backoff: time.Millisecond, OpPoll: time.Millisecond, HTTPClient: m.srv.Client()})
}

func (m *mockGCP) count(action string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[action]
}

func (m *mockGCP) instances() []mockInst {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []mockInst
	for _, k := range m.order {
		out = append(out, *m.insts[k])
	}
	return out
}

func (m *mockGCP) setStatus(zone, name, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.insts[zone+"/"+name].Status = status
}

func (m *mockGCP) set(fn func(m *mockGCP)) {
	m.mu.Lock()
	defer m.mu.Unlock()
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

// route names the API method of a request.
func route(method, path string) (action string, args []string) {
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

func (m *mockGCP) serve(w http.ResponseWriter, r *http.Request) {
	action, args := route(r.Method, r.URL.Path)
	if action == "" {
		gErr(w, 404, "notFound", "no such method "+r.Method+" "+r.URL.Path)
		return
	}
	body, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.calls[action]++
	if q := m.fail[action]; len(q) > 0 {
		f := q[0]
		m.fail[action] = q[1:]
		m.mu.Unlock()
		if action == "token" {
			writeJSON(w, f.status, map[string]string{"error": f.reason, "error_description": "injected"})
			return
		}
		gErr(w, f.status, f.reason, "injected "+f.reason)
		return
	}
	lose := m.lose[action] > 0
	if lose {
		m.lose[action]--
	}
	m.mu.Unlock()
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

func (m *mockGCP) authorized(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	m.mu.Lock()
	defer m.mu.Unlock()
	return ok && m.tokens[tok]
}

// token verifies the RS256 JWT assertion and issues an access token.
func (m *mockGCP) token(w http.ResponseWriter, r *http.Request, body []byte) {
	form, _ := url.ParseQuery(string(body))
	bad := func(why string) {
		m.mu.Lock()
		m.badJWT++
		m.mu.Unlock()
		writeJSON(w, 400, map[string]string{"error": "invalid_grant", "error_description": why})
	}
	if form.Get("grant_type") != jwtBearerGrant {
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
	if json.Unmarshal(hb, &hdr) != nil || json.Unmarshal(cb, &claims) != nil || hdr["alg"] != "RS256" || hdr["kid"] != mockKeyID {
		bad("malformed assertion")
		return
	}
	k, _ := mockKey()
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&k.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		bad("Invalid JWT Signature.")
		return
	}
	if claims.Iss != mockEmail || claims.Aud != m.endpoint("oauth2") || claims.Scope != cloudPlatformScope || claims.Exp-claims.Iat != 3600 {
		bad("Invalid JWT claims.")
		return
	}
	m.mu.Lock()
	tok := fmt.Sprintf("ya29.mock-%d", len(m.tokens)+1)
	m.tokens[tok] = true
	m.mu.Unlock()
	writeJSON(w, 200, map[string]any{"access_token": tok, "expires_in": 3599, "token_type": "Bearer"})
}

// Fixture data.
var (
	mockZones = []struct{ name, status string }{
		{"us-central1-a", "UP"}, {"us-central1-b", "UP"}, {"europe-west4-a", "UP"}, {"us-east1-b", "DOWN"},
	}
	mockTypes = map[string]map[string]any{
		"e2-medium":      {"guestCpus": 2, "memoryMb": 4096, "isSharedCpu": true, "architecture": "X86_64"},
		"n2-standard-2":  {"guestCpus": 2, "memoryMb": 8192, "isSharedCpu": false, "architecture": "X86_64"},
		"t2a-standard-2": {"guestCpus": 2, "memoryMb": 8192, "isSharedCpu": false},
		"n1-standard-1":  {"guestCpus": 1, "memoryMb": 3840, "isSharedCpu": false, "architecture": "X86_64"},
	}
	// mockOffered lists machine types per zone.
	mockOffered = map[string][]string{
		"us-central1-a":  {"e2-medium", "n2-standard-2", "t2a-standard-2", "n1-standard-1"},
		"us-central1-b":  {"e2-medium", "n2-standard-2", "n1-standard-1"},
		"europe-west4-a": {"e2-medium", "n2-standard-2"},
		"us-east1-b":     {"e2-medium"},
	}
	mockImages = map[string]map[string]any{
		"ubuntu-os-cloud/ubuntu-2404-noble-amd64-v20241115": {"family": "ubuntu-2404-lts-amd64", "architecture": "X86_64", "diskSizeGb": "10",
			"creationTimestamp": "2024-11-15T00:00:00.000-08:00"},
		"ubuntu-os-cloud/ubuntu-2404-noble-arm64-v20241115": {"family": "ubuntu-2404-lts-arm64", "architecture": "ARM64", "diskSizeGb": "10",
			"creationTimestamp": "2024-11-15T00:00:00.000-08:00"},
		"windows-cloud/windows-server-2022-dc-v20241112": {"family": "windows-2022", "architecture": "X86_64", "diskSizeGb": "50",
			"licenses":          []string{"https://www.googleapis.com/compute/v1/projects/windows-cloud/global/licenses/windows-server-2022-dc"},
			"guestOsFeatures":   []map[string]string{{"type": "WINDOWS"}, {"type": "UEFI_COMPATIBLE"}},
			"creationTimestamp": "2024-11-12T00:00:00.000-08:00"},
		mockProject + "/meridian-agent-v3": {"architecture": "X86_64", "diskSizeGb": "20", "labels": map[string]string{ImageLabel: "1"},
			"description": "Meridian agent", "creationTimestamp": "2024-12-01T00:00:00.000-08:00"},
		mockProject + "/meridian-agent-v2": {"architecture": "X86_64", "diskSizeGb": "20", "labels": map[string]string{ImageLabel: "1"},
			"deprecated": map[string]string{"state": "OBSOLETE"}, "creationTimestamp": "2024-10-01T00:00:00.000-08:00"},
		mockProject + "/scratch-image": {"architecture": "X86_64", "diskSizeGb": "10", "creationTimestamp": "2024-09-01T00:00:00.000-08:00"},
	}
	mockSubnets = map[string][]map[string]string{
		"regions/us-central1": {
			{"name": "default", "network": "https://www.googleapis.com/compute/v1/projects/" + mockProject + "/global/networks/default",
				"ipCidrRange": "10.128.0.0/20", "region": "https://www.googleapis.com/compute/v1/projects/" + mockProject + "/regions/us-central1"},
			{"name": "proxy-only", "network": "default", "ipCidrRange": "10.129.0.0/23", "purpose": "REGIONAL_MANAGED_PROXY",
				"region": "https://www.googleapis.com/compute/v1/projects/" + mockProject + "/regions/us-central1"},
		},
		"regions/europe-west4": {{"name": "edge-eu", "network": "projects/" + mockProject + "/global/networks/meridian",
			"ipCidrRange": "10.164.0.0/20", "region": "projects/" + mockProject + "/regions/europe-west4"}},
		"regions/us-east1": {{"name": "default", "network": "default", "ipCidrRange": "10.142.0.0/20",
			"region": "projects/" + mockProject + "/regions/us-east1"}},
	}
)

func mockSKU(desc, family, group, usage string, regions []string, unit string, prices ...string) map[string]any {
	var tiers []map[string]any
	for i, pr := range prices {
		units, frac, _ := strings.Cut(pr, ".")
		frac = (frac + "000000000")[:9]
		nanos, _ := strconv.ParseInt(frac, 10, 64)
		tiers = append(tiers, map[string]any{"startUsageAmount": i * 100,
			"unitPrice": map[string]any{"currencyCode": "USD", "units": units, "nanos": nanos}})
	}
	return map[string]any{"name": "services/" + computeServiceID + "/skus/" + fmt.Sprintf("%X", sha256.Sum256([]byte(desc)))[:14],
		"description": desc, "serviceRegions": regions,
		"category":    map[string]string{"serviceDisplayName": "Compute Engine", "resourceFamily": family, "resourceGroup": group, "usageType": usage},
		"pricingInfo": []map[string]any{{"pricingExpression": map[string]any{"usageUnit": unit, "tieredRates": tiers}}}}
}

var (
	americas = []string{"us-central1", "us-east1"}
	emea     = []string{"europe-west4"}
	mockSKUs = []map[string]any{
		mockSKU("E2 Instance Core running in Americas", "Compute", "CPU", "OnDemand", americas, "h", "0", "0.02181159"),
		mockSKU("E2 Instance Ram running in Americas", "Compute", "RAM", "OnDemand", americas, "GiBy.h", "0.00292353"),
		mockSKU("E2 Instance Core running in EMEA", "Compute", "CPU", "OnDemand", emea, "h", "0.024"),
		mockSKU("E2 Instance Ram running in EMEA", "Compute", "RAM", "OnDemand", emea, "GiBy.h", "0.0032"),
		mockSKU("N2 Instance Core running in Americas", "Compute", "CPU", "OnDemand", americas, "h", "0.031611"),
		mockSKU("N2 Instance Ram running in Americas", "Compute", "RAM", "OnDemand", americas, "GiBy.h", "0.004237"),
		mockSKU("N2 Instance Core running in EMEA", "Compute", "CPU", "OnDemand", emea, "h", "0.0348"),
		mockSKU("N2 Instance Ram running in EMEA", "Compute", "RAM", "OnDemand", emea, "GiBy.h", "0.00466"),
		mockSKU("Tau T2A Arm Instance Core running in Americas", "Compute", "CPU", "OnDemand", americas, "h", "0.0275"),
		mockSKU("Tau T2A Arm Instance Ram running in Americas", "Compute", "RAM", "OnDemand", americas, "GiBy.h", "0.0034"),
		// Not list prices of predefined on-demand machine types: ignored.
		mockSKU("Spot Preemptible E2 Instance Core running in Americas", "Compute", "CPU", "Preemptible", americas, "h", "0.0001"),
		mockSKU("Commitment v1: E2 Cpu in Americas for 1 Year", "Compute", "CPU", "Commit1Yr", americas, "h", "0.0001"),
		mockSKU("N2 Custom Instance Core running in Americas", "Compute", "CPU", "OnDemand", americas, "h", "0.9"),
		mockSKU("N2 Sole Tenancy Instance Core running in Americas", "Compute", "CPU", "OnDemand", americas, "h", "0.9"),
		mockSKU("Licensing Fee for Windows Server 2022 Datacenter Edition (CPU cost)", "License", "WindowsServer", "OnDemand", []string{"global"}, "h", "0.046"),
		mockSKU("Balanced PD Capacity in Americas", "Storage", "SSD", "OnDemand", americas, "GiBy.mo", "0.1"),
		mockSKU("Balanced PD Capacity in Netherlands", "Storage", "SSD", "OnDemand", emea, "GiBy.mo", "0.11"),
		mockSKU("Regional Balanced PD Capacity in Americas", "Storage", "SSD", "OnDemand", americas, "GiBy.mo", "0.2"),
	}
	filterNameRe = regexp.MustCompile(`name = "([^"]+)"`)
)

func imageJSON(key string) map[string]any {
	proj, name, _ := strings.Cut(key, "/")
	out := map[string]any{"kind": "compute#image", "name": name, "status": "READY",
		"selfLink": "https://www.googleapis.com/compute/v1/projects/" + proj + "/global/images/" + name}
	for k, v := range mockImages[key] {
		out[k] = v
	}
	return out
}

func (m *mockGCP) handle(w http.ResponseWriter, r *http.Request, action string, args []string, body []byte) (after func()) {
	if len(args) > 0 && action != "skus" && action != "images.getFromFamily" && action != "images.get" && args[0] != mockProject {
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
	m.mu.Lock()
	disabled := m.disabled[service]
	m.mu.Unlock()
	if disabled {
		gErr(w, 403, "SERVICE_DISABLED", service+" API has not been used in project "+mockProject+" before or it is disabled.")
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
		m.mu.Lock()
		for _, p := range in.Permissions {
			if !m.denied[p] {
				granted = append(granted, p)
			}
		}
		m.mu.Unlock()
		writeJSON(w, 200, map[string]any{"permissions": granted})
	case "projects.get":
		writeJSON(w, 200, map[string]any{"kind": "compute#project", "name": mockProject, "id": "123456789012"})
	case "zones.list":
		var items []map[string]string
		for _, z := range mockZones {
			items = append(items, map[string]string{"name": z.name, "status": z.status,
				"region": "https://www.googleapis.com/compute/v1/projects/" + mockProject + "/regions/" + zoneRegion(z.name)})
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case "machineTypes.aggregatedList":
		m.mu.Lock()
		m.lastFilter = q.Get("filter")
		m.mu.Unlock()
		want := map[string]bool{}
		for _, mm := range filterNameRe.FindAllStringSubmatch(q.Get("filter"), -1) {
			want[mm[1]] = true
		}
		items := map[string]any{}
		for zone, types := range mockOffered {
			var list []map[string]any
			for _, t := range types {
				if !want[t] {
					continue
				}
				mt := map[string]any{"name": t, "zone": zone}
				for k, v := range mockTypes[t] {
					mt[k] = v
				}
				list = append(list, mt)
			}
			items["zones/"+zone] = map[string]any{"machineTypes": list}
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case "subnetworks.aggregatedList":
		items := map[string]any{"regions/asia-east1": map[string]any{"warning": map[string]string{"code": "NO_RESULTS_ON_PAGE"}}}
		for k, v := range mockSubnets {
			items[k] = map[string]any{"subnetworks": v}
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case "images.getFromFamily":
		for key, im := range mockImages {
			if strings.HasPrefix(key, args[0]+"/") && im["family"] == args[1] {
				writeJSON(w, 200, imageJSON(key))
				return nil
			}
		}
		gErr(w, 404, "notFound", "The resource 'projects/"+args[0]+"/global/images/family/"+args[1]+"' was not found")
	case "images.list":
		var items []map[string]any
		var keys []string
		for key := range mockImages {
			if strings.HasPrefix(key, args[0]+"/") {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			items = append(items, imageJSON(k))
		}
		writeJSON(w, 200, map[string]any{"items": items})
	case "images.get":
		if _, ok := mockImages[args[0]+"/"+args[1]]; !ok {
			gErr(w, 404, "notFound", "The resource 'projects/"+args[0]+"/global/images/"+args[1]+"' was not found")
			return nil
		}
		writeJSON(w, 200, imageJSON(args[0]+"/"+args[1]))
	case "skus":
		if args[0] != computeServiceID {
			gErr(w, 404, "notFound", "service not found")
			return nil
		}
		size, _ := strconv.Atoi(q.Get("pageSize"))
		m.mu.Lock()
		size = min(max(size, 1), m.skuPageSize)
		m.mu.Unlock()
		start, _ := strconv.Atoi(q.Get("pageToken"))
		end := min(start+size, len(mockSKUs))
		next := ""
		if end < len(mockSKUs) {
			next = strconv.Itoa(end)
		}
		writeJSON(w, 200, map[string]any{"skus": mockSKUs[start:end], "nextPageToken": next})
	case "instances.insert":
		return m.insert(w, args[1], body)
	case "instances.get":
		m.mu.Lock()
		inst, ok := m.insts[args[1]+"/"+args[2]]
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
		m.mu.Unlock()
		if g == nil {
			gErr(w, 404, "notFound", "The resource 'projects/"+mockProject+"/zones/"+args[1]+"/instances/"+args[2]+"' was not found")
			return after
		}
		writeJSON(w, 200, g)
		return after
	case "instances.delete":
		m.mu.Lock()
		inst, ok := m.insts[args[1]+"/"+args[2]]
		if !ok || inst.Status == "DELETED" {
			m.mu.Unlock()
			gErr(w, 404, "notFound", "The resource 'projects/"+mockProject+"/zones/"+args[1]+"/instances/"+args[2]+"' was not found")
			return nil
		}
		inst.Status = "STOPPING"
		op := m.newOp(args[1], args[2], "delete")
		m.mu.Unlock()
		writeJSON(w, 200, op)
	case "zoneOperations.wait":
		return m.waitOp(w, args[1], args[2])
	}
	return nil
}

func instanceJSON(inst *mockInst) map[string]any {
	ip := map[string]any{"networkIP": "10.128.0." + strconv.Itoa(len(inst.Name)%200+2)}
	if len(inst.Body.NetworkInterfaces) > 0 && len(inst.Body.NetworkInterfaces[0].AccessConfigs) > 0 {
		ip["accessConfigs"] = []map[string]string{{"type": "ONE_TO_ONE_NAT", "natIP": "203.0.113." + strconv.Itoa(len(inst.Name)%200+2)}}
	}
	return map[string]any{"kind": "compute#instance", "name": inst.Name, "status": inst.Status, "labels": inst.Body.Labels,
		"zone":              "https://www.googleapis.com/compute/v1/projects/" + mockProject + "/zones/" + inst.Zone,
		"networkInterfaces": []map[string]any{ip}}
}

// newOp registers an operation (m.mu held) and returns its JSON.
func (m *mockGCP) newOp(zone, inst, kind string) map[string]any {
	m.opSerial++
	op := &mockOp{name: fmt.Sprintf("operation-%d-%s", m.opSerial, kind), zone: zone, inst: inst, kind: kind}
	if q := m.opFail[kind]; len(q) > 0 {
		op.errCode, m.opFail[kind] = q[0], q[1:]
		op.errStatus = 403
		if strings.Contains(op.errCode, "RESOURCE_POOL") {
			op.errStatus = 503
		}
	}
	m.ops[op.name] = op
	return opJSON(op)
}

func opJSON(op *mockOp) map[string]any {
	out := map[string]any{"kind": "compute#operation", "name": op.name, "status": "RUNNING", "operationType": op.kind,
		"targetLink": "https://www.googleapis.com/compute/v1/projects/" + mockProject + "/zones/" + op.zone + "/instances/" + op.inst}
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

func (m *mockGCP) insert(w http.ResponseWriter, zone string, body []byte) func() {
	var in insertBody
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
	offered := false
	for _, t := range mockOffered[zone] {
		offered = offered || t == mt[2]
	}
	d := in.Disks[0].InitializeParams
	im := imageURLRe.FindStringSubmatch(d.SourceImage)
	dt := diskTypeURLRe.FindStringSubmatch(d.DiskType)
	sn := subnetURLRe.FindStringSubmatch(in.NetworkInterfaces[0].Subnetwork)
	switch {
	case !offered:
		gErr(w, 400, "invalid", "Invalid value for field 'resource.machineType'")
		return nil
	case im == nil || mockImages[im[1]+"/"+im[2]] == nil:
		gErr(w, 404, "notFound", "The resource image was not found")
		return nil
	case dt == nil || dt[1] != zone:
		gErr(w, 400, "invalid", "Invalid value for field 'resource.disks[0].initializeParams.diskType'")
		return nil
	case sn == nil || sn[1] != zoneRegion(zone):
		gErr(w, 400, "invalid", "Invalid value for field 'resource.networkInterfaces[0].subnetwork'")
		return nil
	}
	m.mu.Lock()
	key := zone + "/" + in.Name
	if cur, ok := m.insts[key]; ok && cur.Status != "DELETED" {
		m.mu.Unlock()
		gErr(w, 409, "alreadyExists", "The resource 'projects/"+mockProject+"/zones/"+zone+"/instances/"+in.Name+"' already exists")
		return nil
	}
	inst := &mockInst{Name: in.Name, Zone: zone, Status: "PROVISIONING", Body: in, Raw: raw}
	if len(in.Metadata.Items) == 1 {
		inst.Script = in.Metadata.Items[0].Value
	}
	if _, ok := m.insts[key]; !ok {
		m.order = append(m.order, key)
	}
	m.insts[key] = inst
	op := m.newOp(zone, in.Name, "insert")
	m.mu.Unlock()
	writeJSON(w, 200, op)
	return nil
}

func (m *mockGCP) waitOp(w http.ResponseWriter, zone, name string) func() {
	m.mu.Lock()
	op, ok := m.ops[name]
	if !ok || op.zone != zone {
		m.mu.Unlock()
		gErr(w, 404, "notFound", "operation not found")
		return nil
	}
	after := m.tick(op)
	out := opJSON(op)
	m.mu.Unlock()
	writeJSON(w, 200, out)
	return after
}

// tick advances an operation by one poll (m.mu held); an operation
// finishes after opPolls polls. Instance reads tick too, so an operation
// nobody waits on (lost insert answer) still completes, as on Google.
func (m *mockGCP) tick(op *mockOp) (after func()) {
	op.polls++
	if op.done || op.polls <= m.opPolls {
		return nil
	}
	op.done = true
	inst := m.insts[op.zone+"/"+op.inst]
	switch {
	case op.kind == "insert" && op.errCode != "":
		inst.Status = "DELETED"
	case op.kind == "insert":
		inst.Status = "RUNNING"
		if m.onInsert != nil {
			snapshot, fn := *inst, m.onInsert
			after = func() { fn(snapshot) }
		}
	case op.kind == "delete" && op.errCode == "":
		inst.Status = "DELETED"
	}
	return after
}

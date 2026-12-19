package azure

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"meridian/internal/cloud"
)

// mockAzure is an in-process stand-in for Entra ID sign-in, Azure Resource
// Manager and the Retail Prices API: it checks bearer tokens, keeps
// deployments and resources in memory, runs deployments and deletes as
// asynchronous operations, and injects throttling, lost responses,
// expired tokens, failed deployments and denied permissions. Nothing
// reaches Azure.
const (
	mockTenant = "11111111-2222-3333-4444-555555555555"
	mockClient = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	mockSecret = "mock-client-secret-do-not-use-0001"
	mockSub    = "00000000-1111-2222-3333-444444444444"
	mockSub2   = "99999999-1111-2222-3333-444444444444"
	mockRG     = "meridian-nodes"
	mockAccess = "mock-access-token-0001"
	ubuntuURN  = "Canonical:ubuntu-24_04-lts:server:latest"
	armURN     = "Canonical:ubuntu-24_04-lts:server-arm64:latest"
	windowsURN = "MicrosoftWindowsServer:WindowsServer:2022-datacenter-azure-edition:latest"
	netWE      = "net:vnet-edge:edge"
)

func testCred(extra string) cloud.Credential {
	return cloud.Credential{Ref: "azure-test", Data: []byte(`{"tenant_id":"` + mockTenant + `","client_id":"` + mockClient +
		`","client_secret":"` + mockSecret + `","resource_group":"` + mockRG + `"` + extra + `}`)}
}

type mockFail struct {
	status int
	code   string
	detail string // inner error code (InvalidTemplateDeployment details)
}

// mockDeployment is a deployment and what it was asked to create.
type mockDeployment struct {
	Name, State string
	Tags        map[string]string
	Body        map[string]any
	CustomData  string
	Password    string
	polls       int
	failCode    string
	canceled    bool
}

type mockOp struct {
	polls  int
	done   func()
	failed string
}

type mockAzure struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	subs        []string
	deployments map[string]*mockDeployment
	resources   map[string]map[string]any // lower-case resource path -> body
	ops         map[string]*mockOp
	serial      int
	calls       map[string]int
	fail        map[string][]mockFail // queued failures by op ("PUT deployment", "DELETE vm", "login" …)
	lose        map[string]int        // process, then answer 500
	denied      []string              // notActions in every permission set
	deployPolls int                   // GETs a deployment stays Running
	opPolls     int                   // polls an asynchronous delete stays InProgress
	deployFail  []string              // codes the next deployments fail with
	expire      int                   // next ARM calls answer 401 ExpiredAuthenticationToken
	logins      int
	onDeploy    func(d mockDeployment)
	unauth      int
}

func newMock(t *testing.T) *mockAzure {
	m := &mockAzure{t: t, subs: []string{mockSub}, deployments: map[string]*mockDeployment{}, resources: map[string]map[string]any{},
		ops: map[string]*mockOp{}, calls: map[string]int{}, fail: map[string][]mockFail{}, lose: map[string]int{}, deployPolls: 1, opPolls: 1}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

var testKey = func() ssh.PublicKey {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEFvVXxSFnUjOXdvFB8I1pSW7Hy2Pr7dgUiEZFJ6aPgp meridian-test"))
	if err != nil {
		panic(err)
	}
	return k
}()

// provider returns an adapter wired to the mock with fast retries and
// polling.
func (m *mockAzure) provider() *Provider {
	return New(Options{LoginURL: m.srv.URL + "/login", ManagementURL: m.srv.URL + "/arm", PricesURL: m.srv.URL + "/prices",
		HTTPClient: m.srv.Client(), Backoff: time.Millisecond, PollInterval: time.Millisecond, MaxPoll: 5 * time.Millisecond,
		GenerateKey: func() (ssh.PublicKey, error) { return testKey, nil }})
}

func (m *mockAzure) set(fn func(m *mockAzure)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn(m)
}

func (m *mockAzure) count(op string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[op]
}

func (m *mockAzure) deployment(name string) *mockDeployment {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.deployments[name]; d != nil {
		c := *d
		return &c
	}
	return nil
}

// resourceNames lists remaining resources (type/name), sorted.
func (m *mockAzure) resourceNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for p := range m.resources {
		parts := strings.Split(p, "/")
		out = append(out, parts[len(parts)-2]+"/"+parts[len(parts)-1])
	}
	for n := range m.deployments {
		out = append(out, "deployments/"+n)
	}
	sort.Strings(out)
	return out
}

func (m *mockAzure) rgPath() string {
	return strings.ToLower("/subscriptions/" + mockSub + "/resourceGroups/" + mockRG)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func armErr(w http.ResponseWriter, status int, code, msg string, detail string) {
	e := map[string]any{"code": code, "message": msg}
	if detail != "" {
		e["details"] = []any{map[string]any{"code": detail, "message": "inner " + detail}}
	}
	writeJSON(w, status, map[string]any{"error": e})
}

// take pops a queued failure for op.
func (m *mockAzure) take(op string) (mockFail, bool) {
	q := m.fail[op]
	if len(q) == 0 {
		return mockFail{}, false
	}
	m.fail[op] = q[1:]
	return q[0], true
}

func (m *mockAzure) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	switch {
	case strings.HasPrefix(r.URL.Path, "/login/"):
		m.login(w, r, body)
	case strings.HasPrefix(r.URL.Path, "/prices/"):
		m.prices(w, r)
	case strings.HasPrefix(r.URL.Path, "/arm/"):
		m.arm(w, r, strings.TrimPrefix(r.URL.Path, "/arm"), body)
	default:
		http.NotFound(w, r)
	}
}

func (m *mockAzure) login(w http.ResponseWriter, r *http.Request, body []byte) {
	m.mu.Lock()
	m.calls["login"]++
	f, failed := m.take("login")
	m.mu.Unlock()
	if failed {
		writeJSON(w, f.status, map[string]any{"error": f.code, "error_description": "AADSTS50000: injected"})
		return
	}
	form, _ := url.ParseQuery(string(body))
	if r.Method != http.MethodPost || r.URL.Path != "/login/"+mockTenant+"/oauth2/v2.0/token" {
		writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "AADSTS90002: Tenant not found."})
		return
	}
	if form.Get("grant_type") != "client_credentials" || form.Get("scope") != managementScope {
		writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "bad grant"})
		return
	}
	if form.Get("client_id") != mockClient || form.Get("client_secret") != mockSecret {
		// Entra ID echoes request details in descriptions; the adapter
		// must not pass them on.
		writeJSON(w, 401, map[string]any{"error": "invalid_client",
			"error_description": "AADSTS7000215: Invalid client secret provided. Ensure the secret being sent is " + form.Get("client_secret")})
		return
	}
	m.mu.Lock()
	m.logins++
	m.mu.Unlock()
	writeJSON(w, 200, map[string]any{"token_type": "Bearer", "expires_in": 3599, "access_token": mockAccess})
}

var (
	subRe       = regexp.MustCompile(`^/subscriptions/([^/]+)$`)
	rgRouteRe   = regexp.MustCompile(`^/subscriptions/([^/]+)/resourcegroups/([^/]+)$`)
	permRe      = regexp.MustCompile(`/providers/microsoft\.authorization/permissions$`)
	versionsRe  = regexp.MustCompile(`^/subscriptions/[^/]+/providers/microsoft\.compute/locations/([^/]+)/publishers/([^/]+)/artifacttypes/vmimage/offers/([^/]+)/skus/([^/]+)/versions(/[^/]+)?$`)
	vnetGetRe   = regexp.MustCompile(`^/subscriptions/[^/]+/resourcegroups/([^/]+)/providers/microsoft\.network/virtualnetworks/([^/]+)$`)
	imageGetRe  = regexp.MustCompile(`^/subscriptions/[^/]+/resourcegroups/([^/]+)/providers/microsoft\.compute/images/([^/]+)$`)
	depRe       = regexp.MustCompile(`^(/subscriptions/[^/]+/resourcegroups/[^/]+)/providers/microsoft\.resources/deployments/([^/]+)(/cancel)?$`)
	resRe       = regexp.MustCompile(`^/subscriptions/[^/]+/resourcegroups/[^/]+/providers/microsoft\.(compute|network)/(virtualmachines|networkinterfaces|publicipaddresses|disks)/([^/]+)$`)
	opRe        = regexp.MustCompile(`^/operations/(op-[a-z0-9-]+)$`)
	locFilterRe = regexp.MustCompile(`location eq '([a-z0-9]+)'`)
)

func (m *mockAzure) arm(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	if r.Header.Get("Authorization") != "Bearer "+mockAccess {
		m.mu.Lock()
		m.unauth++
		m.mu.Unlock()
		armErr(w, 401, "InvalidAuthenticationToken", "The access token is invalid.", "")
		return
	}
	m.mu.Lock()
	if m.expire > 0 {
		m.expire--
		m.mu.Unlock()
		armErr(w, 401, "ExpiredAuthenticationToken", "The access token expiry has passed.", "")
		return
	}
	m.mu.Unlock()
	if r.URL.Query().Get("api-version") == "" && !opRe.MatchString(path) {
		armErr(w, 400, "MissingApiVersionParameter", "api-version required", "")
		return
	}
	lp := strings.ToLower(path)
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && lp == "/subscriptions":
		var v []any
		for _, s := range m.subs {
			v = append(v, map[string]any{"subscriptionId": s, "state": "Enabled", "displayName": "Meridian Dev"})
		}
		v = append(v, map[string]any{"subscriptionId": "77777777-1111-2222-3333-444444444444", "state": "Disabled"})
		writeJSON(w, 200, map[string]any{"value": v})
	case r.Method == http.MethodGet && subRe.MatchString(lp):
		id := subRe.FindStringSubmatch(lp)[1]
		for _, s := range m.subs {
			if s == id {
				writeJSON(w, 200, map[string]any{"subscriptionId": s, "state": "Enabled"})
				return
			}
		}
		armErr(w, 404, "SubscriptionNotFound", "The subscription could not be found.", "")
	case r.Method == http.MethodGet && lp == "/subscriptions/"+mockSub+"/locations":
		writeJSON(w, 200, map[string]any{"value": []any{
			map[string]any{"name": "westeurope", "displayName": "West Europe", "metadata": map[string]any{"regionType": "Physical"}},
			map[string]any{"name": "eastus", "displayName": "East US", "metadata": map[string]any{"regionType": "Physical"}},
			map[string]any{"name": "europe", "displayName": "Europe", "metadata": map[string]any{"regionType": "Logical"}},
		}})
	case r.Method == http.MethodGet && rgRouteRe.MatchString(lp):
		if rgRouteRe.FindStringSubmatch(lp)[2] == strings.ToLower(mockRG) {
			writeJSON(w, 200, map[string]any{"name": mockRG, "location": "westeurope"})
			return
		}
		armErr(w, 404, "ResourceGroupNotFound", "Resource group could not be found.", "")
	case r.Method == http.MethodGet && permRe.MatchString(lp):
		m.mu.Lock()
		denied := append([]string{"Microsoft.Authorization/*/Delete"}, m.denied...)
		m.mu.Unlock()
		writeJSON(w, 200, map[string]any{"value": []any{map[string]any{"actions": []string{"*"}, "notActions": denied}}})
	case r.Method == http.MethodGet && lp == "/subscriptions/"+mockSub+"/providers/microsoft.compute/skus":
		m.skus(w, r)
	case r.Method == http.MethodGet && versionsRe.MatchString(lp):
		m.versions(w, versionsRe.FindStringSubmatch(lp))
	case r.Method == http.MethodGet && lp == "/subscriptions/"+mockSub+"/providers/microsoft.compute/images":
		writeJSON(w, 200, map[string]any{"value": []any{goldenImage(), map[string]any{
			"id": "/subscriptions/" + mockSub + "/resourceGroups/golden/providers/Microsoft.Compute/images/scratch", "name": "scratch",
			"location": "westeurope", "properties": map[string]any{"provisioningState": "Succeeded"}}}})
	case r.Method == http.MethodGet && imageGetRe.MatchString(lp):
		if g := imageGetRe.FindStringSubmatch(lp); g[1] == "golden" && g[2] == "meridian-ubuntu-v3" {
			writeJSON(w, 200, goldenImage())
			return
		}
		armErr(w, 404, "ResourceNotFound", "image not found", "")
	case r.Method == http.MethodGet && lp == "/subscriptions/"+mockSub+"/providers/microsoft.network/virtualnetworks":
		writeJSON(w, 200, map[string]any{"value": vnets()})
	case r.Method == http.MethodGet && vnetGetRe.MatchString(lp):
		g := vnetGetRe.FindStringSubmatch(lp)
		for _, v := range vnets() {
			vm := v.(map[string]any)
			if strings.Contains(strings.ToLower(vm["id"].(string)), "/resourcegroups/"+g[1]+"/") && strings.ToLower(vm["name"].(string)) == g[2] {
				writeJSON(w, 200, vm)
				return
			}
		}
		armErr(w, 404, "ResourceNotFound", "vnet not found", "")
	case depRe.MatchString(lp):
		g := depRe.FindStringSubmatch(lp)
		if g[1] != m.rgPath() {
			armErr(w, 404, "ResourceGroupNotFound", "Resource group could not be found.", "")
			return
		}
		m.deploymentRoute(w, r, g[2], g[3] != "", body)
	case resRe.MatchString(lp):
		m.resource(w, r, lp, resRe.FindStringSubmatch(lp)[2], q)
	case r.Method == http.MethodGet && opRe.MatchString(lp):
		m.operation(w, opRe.FindStringSubmatch(lp)[1])
	default:
		m.t.Errorf("mock azure: unexpected %s %s", r.Method, path)
		armErr(w, 400, "BadRequest", "unexpected request "+r.Method+" "+path, "")
	}
}

func goldenImage() map[string]any {
	return map[string]any{"id": "/subscriptions/" + mockSub + "/resourceGroups/golden/providers/Microsoft.Compute/images/meridian-ubuntu-v3",
		"name": "meridian-ubuntu-v3", "location": "westeurope", "tags": map[string]any{"meridian-image": "1"},
		"properties": map[string]any{"provisioningState": "Succeeded", "hyperVGeneration": "V2",
			"storageProfile": map[string]any{"osDisk": map[string]any{"osType": "Linux", "diskSizeGB": 40}}}}
}

func vnets() []any {
	sub := func(name, prefix string, delegated bool) map[string]any {
		p := map[string]any{"addressPrefix": prefix}
		if delegated {
			p["delegations"] = []any{map[string]any{"name": "web"}}
		}
		return map[string]any{"name": name, "properties": p}
	}
	return []any{
		map[string]any{"id": "/subscriptions/" + mockSub + "/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/vnet-edge",
			"name": "vnet-edge", "location": "westeurope", "properties": map[string]any{"subnets": []any{
				sub("edge", "10.10.1.0/24", false), sub("GatewaySubnet", "10.10.255.0/27", false), sub("apps", "10.10.2.0/24", true)}}},
		map[string]any{"id": "/subscriptions/" + mockSub + "/resourceGroups/net-us/providers/Microsoft.Network/virtualNetworks/vnet-us",
			"name": "vnet-us", "location": "eastus", "properties": map[string]any{"subnets": []any{sub("default", "10.20.0.0/24", false)}}},
	}
}

func (m *mockAzure) skus(w http.ResponseWriter, r *http.Request) {
	loc := ""
	if g := locFilterRe.FindStringSubmatch(r.URL.Query().Get("$filter")); g != nil {
		loc = g[1]
	}
	sku := func(name, vcpu, mem, arch, premium, gens string, restricted bool) map[string]any {
		caps := []any{}
		for _, kv := range [][2]string{{"vCPUs", vcpu}, {"MemoryGB", mem}, {"CpuArchitectureType", arch}, {"PremiumIO", premium}, {"HyperVGenerations", gens}} {
			caps = append(caps, map[string]any{"name": kv[0], "value": kv[1]})
		}
		k := map[string]any{"resourceType": "virtualMachines", "name": name, "locations": []string{loc}, "capabilities": caps}
		if restricted {
			k["restrictions"] = []any{map[string]any{"type": "Location", "reasonCode": "NotAvailableForSubscription"}}
		}
		return k
	}
	page1 := []any{
		sku("Standard_B2s", "2", "4", "x64", "True", "V1,V2", false),
		sku("Standard_D2s_v5", "2", "8", "x64", "True", "V1,V2", false),
		map[string]any{"resourceType": "disks", "name": "Premium_LRS", "locations": []string{loc}},
	}
	page2 := []any{
		sku("Standard_D2ps_v5", "2", "8", "Arm64", "True", "V2", false),
		sku("Standard_D4s_v5", "4", "16", "x64", "True", "V1,V2", true),
		sku("Standard_F2s_v2", "2", "4", "x64", "True", "V1", false),
		sku("Standard_D2_v5", "2", "8", "x64", "False", "V1,V2", false),
		sku("Standard_B1ls", "1", "0.5", "x64", "True", "V1,V2", false),
	}
	if r.URL.Query().Get("page") == "2" {
		writeJSON(w, 200, map[string]any{"value": page2})
		return
	}
	next := m.srv.URL + "/arm" + r.URL.Path[len("/arm"):] + "?" + r.URL.RawQuery + "&page=2"
	writeJSON(w, 200, map[string]any{"value": page1, "nextLink": next})
}

func (m *mockAzure) versions(w http.ResponseWriter, g []string) {
	loc, pub, offer, sku, ver := g[1], g[2], g[3], g[4], strings.TrimPrefix(g[5], "/")
	offered := map[string]bool{"canonical/ubuntu-24_04-lts/server": true, "microsoftwindowsserver/windowsserver/2022-datacenter-azure-edition": true,
		"canonical/ubuntu-24_04-lts/server-arm64": loc == "westeurope"}
	key := pub + "/" + offer + "/" + sku
	if !offered[key] {
		if ver == "" {
			writeJSON(w, 200, []any{})
		} else {
			armErr(w, 404, "ImageNotFound", "image not found", "")
		}
		return
	}
	if ver == "" {
		writeJSON(w, 200, []any{map[string]any{"name": "24.04.202412010", "location": loc}})
		return
	}
	os, size, arch := "Linux", 30, "x64"
	if strings.HasPrefix(key, "microsoftwindowsserver") {
		os, size = "Windows", 127
	}
	if strings.HasSuffix(key, "arm64") {
		arch = "Arm64"
	}
	writeJSON(w, 200, map[string]any{"name": ver, "properties": map[string]any{
		"osDiskImage": map[string]any{"operatingSystem": os, "sizeInGb": size}, "architecture": arch, "hyperVGeneration": "V2"}})
}

// ---- deployments ----

func (m *mockAzure) resPath(typ, name string) string {
	return m.rgPath() + "/providers/" + typ + "/" + strings.ToLower(name)
}

// finish completes a deployment: on success every templated resource
// exists; a failure leaves the public IP and NIC behind (a partial create).
func (m *mockAzure) finish(d *mockDeployment, state string) {
	d.State = state
	res := d.Body["properties"].(map[string]any)["template"].(map[string]any)["resources"].([]any)
	for _, x := range res {
		rm := x.(map[string]any)
		typ, name := strings.ToLower(rm["type"].(string)), rm["name"].(string)
		switch typ {
		case "microsoft.network/publicipaddresses", "microsoft.network/networkinterfaces":
			m.resources[m.resPath(typ, name)] = rm
		case "microsoft.compute/virtualmachines":
			if state != "Succeeded" {
				continue
			}
			m.resources[m.resPath(typ, name)] = rm
			m.resources[m.resPath("microsoft.compute/disks", name+"-osdisk")] = map[string]any{"name": name + "-osdisk"}
		}
	}
}

func (m *mockAzure) deploymentRoute(w http.ResponseWriter, r *http.Request, name string, cancel bool, body []byte) {
	m.mu.Lock()
	op := r.Method + " deployment"
	if cancel {
		op = "POST cancel"
	}
	m.calls[op]++
	if f, ok := m.take(op); ok {
		m.mu.Unlock()
		armErr(w, f.status, f.code, "injected "+f.code, f.detail)
		return
	}
	lost := m.lose[op] > 0
	if lost {
		m.lose[op]--
	}
	d := m.deployments[name]
	var hook func()
	switch {
	case cancel:
		if d == nil || d.State != "Running" {
			m.mu.Unlock()
			armErr(w, 409, "DeploymentCannotBeCancelled", "not running", "")
			return
		}
		d.canceled = true
		m.finish(d, "Canceled")
		m.mu.Unlock()
		w.WriteHeader(204)
		return
	case r.Method == http.MethodPut:
		if d != nil && d.State == "Running" {
			m.mu.Unlock()
			armErr(w, 409, "DeploymentActive", "Unable to edit or replace deployment "+name+": previous deployment is still active", "")
			return
		}
		var b map[string]any
		if err := json.Unmarshal(body, &b); err != nil {
			m.mu.Unlock()
			armErr(w, 400, "InvalidRequestContent", err.Error(), "")
			return
		}
		nd := &mockDeployment{Name: name, State: "Running", Body: b}
		if tags, ok := b["tags"].(map[string]any); ok {
			nd.Tags = map[string]string{}
			for k, v := range tags {
				nd.Tags[k], _ = v.(string)
			}
		}
		props := b["properties"].(map[string]any)
		params, _ := props["parameters"].(map[string]any)
		if cd, ok := params["customData"].(map[string]any); ok {
			nd.CustomData, _ = cd["value"].(string)
		}
		if pw, ok := params["adminPassword"].(map[string]any); ok {
			nd.Password, _ = pw["value"].(string)
		}
		if len(m.deployFail) > 0 {
			nd.failCode, m.deployFail = m.deployFail[0], m.deployFail[1:]
		}
		m.deployments[name] = nd
		m.serial++
		m.mu.Unlock()
		if lost {
			armErr(w, 500, "InternalServerError", "lost", "")
			return
		}
		w.Header().Set("Azure-AsyncOperation", fmt.Sprintf("%s/arm/operations/op-dep-%d", m.srv.URL, m.serial))
		writeJSON(w, 201, map[string]any{"name": name, "properties": map[string]any{"provisioningState": "Accepted"}})
		return
	case r.Method == http.MethodGet:
		if d == nil {
			m.mu.Unlock()
			armErr(w, 404, "DeploymentNotFound", "Deployment "+name+" could not be found.", "")
			return
		}
		if d.State == "Running" {
			d.polls++
			if d.polls > m.deployPolls {
				if d.failCode != "" {
					m.finish(d, "Failed")
				} else {
					m.finish(d, "Succeeded")
					if m.onDeploy != nil {
						c, f := *d, m.onDeploy
						hook = func() { f(c) }
					}
				}
			}
		}
		out := map[string]any{"name": name, "tags": d.Tags, "properties": map[string]any{"provisioningState": d.State}}
		if d.State == "Failed" {
			out["properties"].(map[string]any)["error"] = map[string]any{"code": "DeploymentFailed", "message": "At least one resource deployment operation failed.",
				"details": []any{map[string]any{"code": d.failCode, "message": "Allocation failed. We do not have sufficient capacity."}}}
		}
		m.mu.Unlock()
		if hook != nil {
			go hook()
		}
		writeJSON(w, 200, out)
		return
	case r.Method == http.MethodDelete:
		delete(m.deployments, name)
		m.mu.Unlock()
		w.WriteHeader(204)
		return
	}
	m.mu.Unlock()
	armErr(w, 405, "MethodNotAllowed", "no", "")
}

// ---- resources and asynchronous deletes ----

func (m *mockAzure) resource(w http.ResponseWriter, r *http.Request, lp, kind string, q url.Values) {
	m.mu.Lock()
	op := r.Method + " " + kind
	m.calls[op]++
	if f, ok := m.take(op); ok {
		m.mu.Unlock()
		armErr(w, f.status, f.code, "injected "+f.code, f.detail)
		return
	}
	res, ok := m.resources[lp]
	switch r.Method {
	case http.MethodGet:
		m.mu.Unlock()
		if !ok {
			armErr(w, 404, "ResourceNotFound", "The Resource was not found.", "")
			return
		}
		switch kind {
		case "virtualmachines":
			writeJSON(w, 200, map[string]any{"name": res["name"], "properties": map[string]any{"provisioningState": "Succeeded",
				"instanceView": map[string]any{"statuses": []any{map[string]any{"code": "ProvisioningState/succeeded"}, map[string]any{"code": "PowerState/running"}}}}})
		case "publicipaddresses":
			writeJSON(w, 200, map[string]any{"name": res["name"], "properties": map[string]any{"ipAddress": "20.50.0.7"}})
		case "networkinterfaces":
			writeJSON(w, 200, map[string]any{"name": res["name"], "properties": map[string]any{"ipConfigurations": []any{
				map[string]any{"properties": map[string]any{"privateIPAddress": "10.10.1.4"}}}}})
		default:
			writeJSON(w, 200, res)
		}
	case http.MethodDelete:
		if !ok {
			m.mu.Unlock()
			w.WriteHeader(204)
			return
		}
		m.serial++
		id := fmt.Sprintf("op-%d", m.serial)
		m.ops[id] = &mockOp{polls: m.opPolls, done: func() {
			delete(m.resources, lp)
			if kind == "virtualmachines" {
				// deleteOption Delete: the NIC and OS disk go with the VM.
				name := lp[strings.LastIndex(lp, "/")+1:]
				delete(m.resources, m.resPath("microsoft.network/networkinterfaces", name+"-nic"))
				delete(m.resources, m.resPath("microsoft.compute/disks", name+"-osdisk"))
			}
		}}
		m.mu.Unlock()
		w.Header().Set("Azure-AsyncOperation", m.srv.URL+"/arm/operations/"+id)
		w.Header().Set("Location", m.srv.URL+"/arm/operations/"+id+"?location=1")
		w.WriteHeader(202)
	default:
		m.mu.Unlock()
		armErr(w, 405, "MethodNotAllowed", "no", "")
	}
}

func (m *mockAzure) operation(w http.ResponseWriter, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.HasPrefix(id, "op-dep-") {
		writeJSON(w, 200, map[string]any{"status": "InProgress"})
		return
	}
	op := m.ops[id]
	if op == nil {
		armErr(w, 404, "NotFound", "no operation", "")
		return
	}
	if op.polls > 0 {
		op.polls--
		writeJSON(w, 200, map[string]any{"status": "InProgress"})
		return
	}
	if op.failed != "" {
		writeJSON(w, 200, map[string]any{"status": "Failed", "error": map[string]any{"code": op.failed, "message": "injected"}})
		return
	}
	if op.done != nil {
		op.done()
		op.done = nil
	}
	writeJSON(w, 200, map[string]any{"status": "Succeeded"})
}

// ---- Retail Prices API ----

var (
	svcRe    = regexp.MustCompile(`serviceName eq '([^']+)'`)
	regionRe = regexp.MustCompile(`armRegionName eq '([^']+)'`)
)

func (m *mockAzure) prices(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.calls["prices"]++
	f, failed := m.take("prices")
	m.mu.Unlock()
	if failed {
		writeJSON(w, f.status, map[string]any{"Error": map[string]any{"Code": f.code, "Message": "injected"}})
		return
	}
	if r.Header.Get("Authorization") != "" {
		m.t.Errorf("retail prices request carried credentials")
	}
	filter := r.URL.Query().Get("$filter")
	if r.URL.Path != "/prices/api/retail/prices" || !strings.Contains(filter, "priceType eq 'Consumption'") {
		writeJSON(w, 400, map[string]any{"Error": map[string]any{"Code": "BadRequest", "Message": "bad filter"}})
		return
	}
	svc, region := svcRe.FindStringSubmatch(filter), regionRe.FindStringSubmatch(filter)
	if svc == nil || region == nil {
		writeJSON(w, 400, map[string]any{"Error": map[string]any{"Code": "BadRequest", "Message": "bad filter"}})
		return
	}
	loc := region[1]
	item := func(sku, skuName, product, meter, unit, price string) map[string]any {
		return map[string]any{"currencyCode": "USD", "retailPrice": json.RawMessage(price), "unitPrice": json.RawMessage(price),
			"armRegionName": loc, "armSkuName": sku, "skuName": skuName, "productName": product, "meterName": meter,
			"unitOfMeasure": unit, "type": "Consumption"}
	}
	var items []any
	switch svc[1] {
	case "Virtual Machines":
		items = []any{
			item("Standard_B2s", "B2s", "Virtual Machines BS Series", "B2s", "1 Hour", "0.0456"),
			item("Standard_B2s", "B2s", "Virtual Machines BS Series Windows", "B2s", "1 Hour", "0.0624"),
			item("Standard_D2s_v5", "D2s v5", "Virtual Machines Dsv5 Series", "D2s v5", "1 Hour", "0.096"),
			item("Standard_D2s_v5", "D2s v5 Spot", "Virtual Machines Dsv5 Series", "D2s v5 Spot", "1 Hour", "0.0192"),
			item("Standard_D2s_v5", "D2s v5 Low Priority", "Virtual Machines Dsv5 Series", "D2s v5 Low Priority", "1 Hour", "0.0192"),
			item("Standard_D2s_v5", "D2s v5", "Virtual Machines Dsv5 Series Windows", "D2s v5", "1 Hour", "0.188"),
			item("Standard_D2ps_v5", "D2ps v5", "Virtual Machines Dpsv5 Series", "D2ps v5", "1 Hour", "0.077"),
			item("Standard_D2ps_v5", "D2ps v5", "Virtual Machines Dpsv5 Series Windows", "D2ps v5", "1 Hour", "0.150"),
		}
		if loc == "eastus" {
			items[2] = item("Standard_D2s_v5", "D2s v5", "Virtual Machines Dsv5 Series", "D2s v5", "1 Hour", "0.104")
		}
		if r.URL.Query().Get("page") != "2" {
			writeJSON(w, 200, map[string]any{"BillingCurrency": "USD", "Items": items[:4],
				"NextPageLink": m.srv.URL + "/prices/api/retail/prices?" + r.URL.RawQuery + "&page=2"})
			return
		}
		items = items[4:]
	case "Storage":
		p4, p6 := "5.28", "10.21"
		if loc == "eastus" {
			p4 = "5.81"
		}
		items = []any{
			item("", "P4 LRS", "Premium SSD Managed Disks", "P4 LRS Disk", "1/Month", p4),
			item("", "P6 LRS", "Premium SSD Managed Disks", "P6 LRS Disk", "1/Month", p6),
			item("", "P10 LRS", "Premium SSD Managed Disks", "P10 LRS Disk", "1/Month", "19.71"),
			item("", "P1 LRS", "Premium SSD Managed Disks", "P1 LRS Disk", "1/Month", "0.77"),
			item("", "P30 LRS", "Premium SSD Managed Disks", "P30 LRS Disk Mount", "1/Month", "1.00"),
			item("", "P10 ZRS", "Premium SSD Managed Disks", "P10 ZRS Disk", "1/Month", "29.57"),
			item("", "E10 LRS", "Standard SSD Managed Disks", "E10 LRS Disk", "1/Month", "9.60"),
			item("", "E4 LRS", "Standard SSD Managed Disks", "E4 LRS Disk", "1/Month", "2.40"),
			item("", "E10 LRS", "Standard SSD Managed Disks", "E10 LRS Disk Operations", "10K", "0.002"),
		}
	case "Virtual Network":
		items = []any{
			item("", "Standard", "IP Addresses", "Standard IPv4 Static Public IP", "1 Hour", "0.005"),
			item("", "Basic", "IP Addresses", "Basic IPv4 Dynamic Public IP", "1 Hour", "0.004"),
		}
	}
	writeJSON(w, 200, map[string]any{"BillingCurrency": "USD", "Items": items})
}

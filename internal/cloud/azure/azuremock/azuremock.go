// Package azuremock is an in-process stand-in for Entra ID sign-in, Azure
// Resource Manager and the Retail Prices API the Azure adapter calls: it
// checks bearer tokens, keeps deployments and resources in memory, runs
// deployments and deletes as asynchronous operations, and injects
// throttling, lost responses, expired tokens, failed deployments and
// denied permissions. Nothing reaches Azure.
//
// It is shared by the adapter's tests (internal/cloud/azure) and the
// browser fixture (tools/cloudfixture -mock-apis). It must never be
// imported by the shipped binary: only _test.go files and tools/ use it.
package azuremock

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Fixture identities and catalog IDs (never real credentials).
const (
	Tenant      = "11111111-2222-3333-4444-555555555555"
	Client      = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	Secret      = "mock-client-secret-do-not-use-0001"
	Sub         = "00000000-1111-2222-3333-444444444444"
	Sub2        = "99999999-1111-2222-3333-444444444444"
	RG          = "eridian-nodes"
	AccessToken = "mock-access-token-0001"
	UbuntuURN   = "Canonical:ubuntu-24_04-lts:server:latest"
	ArmURN      = "Canonical:ubuntu-24_04-lts:server-arm64:latest"
	WindowsURN  = "MicrosoftWindowsServer:WindowsServer:2022-datacenter-azure-edition:latest"
	NetWE       = "net:vnet-edge:edge"

	// ManagementScope is the OAuth scope the token request must ask for.
	// The adapter's tests assert it equals the adapter's own.
	ManagementScope = "https://management.azure.com/.default"
)

// CredentialJSON is an adapter credential file for the mock's service
// principal with extra JSON fields appended (extra starts with a comma).
func CredentialJSON(extra string) []byte {
	return []byte(`{"tenant_id":"` + Tenant + `","client_id":"` + Client +
		`","client_secret":"` + Secret + `","resource_group":"` + RG + `"` + extra + `}`)
}

// Fail is a queued failure answer.
type Fail struct {
	Status int
	Code   string
	Detail string // inner error code (InvalidTemplateDeployment details)
}

// Deployment is a deployment and what it was asked to create.
type Deployment struct {
	Name, State string
	Tags        map[string]string
	Body        map[string]any
	CustomData  string
	Password    string
	polls       int
	failCode    string
	canceled    bool
}

type operation struct {
	polls  int
	done   func()
	failed string
}

// Server is the mock. Lock Mu (or use Set) to change its fields while it
// serves. Set URL to the base URL it is served at before the first
// request (async-operation and next-page links point there).
type Server struct {
	URL string
	// Errorf reports requests a test did not expect (t.Errorf in tests;
	// nil: ignored, the request still gets a 400).
	Errorf func(format string, args ...any)

	Mu          sync.Mutex
	Subs        []string
	Deployments map[string]*Deployment
	Resources   map[string]map[string]any // lower-case resource path -> body
	ops         map[string]*operation
	Serial      int
	Calls       map[string]int
	Fail        map[string][]Fail // queued failures by op ("PUT deployment", "DELETE vm", "login" …)
	Lose        map[string]int    // process, then answer 500
	Denied      []string          // notActions in every permission set
	DeployPolls int               // GETs a deployment stays Running
	OpPolls     int               // polls an asynchronous delete stays InProgress
	DeployFail  []string          // codes the next deployments fail with
	Expire      int               // next ARM calls answer 401 ExpiredAuthenticationToken
	Logins      int
	// OnDeploy is called (in its own goroutine) when a deployment succeeds.
	OnDeploy func(d Deployment)
	Unauth   int

	// Catalog v2 (card CS3).
	DeniedAt   map[string][]string // extra notActions for permission scopes containing the key (lower case)
	NoVnets    bool                // the subscription has no virtual network
	MoreLocs   bool                // also list northeurope (no subnet) and a restricted location
	ManySKUs   int                 // generate this many extra VM sizes (100 per page)
	Accepted   map[string]bool     // accepted marketplace plans "publisher/product/plan"
	NoGallery  bool                // galleries read denied (403)
	Actions    map[string]bool     // Azure actions the adapter's requests needed (recorded)
	PricePages int                 // Retail Prices pages served

	ipMu sync.Mutex
	ips  map[string]string // public IP addresses by resource name
}

// New returns a mock with one subscription and the fixture resource
// group, networks, images and prices.
func New() *Server {
	return &Server{Subs: []string{Sub}, Deployments: map[string]*Deployment{}, Resources: map[string]map[string]any{},
		ops: map[string]*operation{}, Calls: map[string]int{}, Fail: map[string][]Fail{}, Lose: map[string]int{}, DeployPolls: 1, OpPolls: 1,
		DeniedAt: map[string][]string{}, Accepted: map[string]bool{}}
}

// Set runs fn with Mu held.
func (m *Server) Set(fn func(m *Server)) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	fn(m)
}

// Count is how often op ("PUT deployment", "DELETE virtualmachines",
// "login", "prices" …) was called.
func (m *Server) Count(op string) int {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return m.Calls[op]
}

// Deployment returns a copy of the named deployment (nil: none).
func (m *Server) Deployment(name string) *Deployment {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if d := m.Deployments[name]; d != nil {
		c := *d
		return &c
	}
	return nil
}

// ResourceNames lists remaining resources (type/name), sorted.
func (m *Server) ResourceNames() []string {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	var out []string
	for p := range m.Resources {
		parts := strings.Split(p, "/")
		out = append(out, parts[len(parts)-2]+"/"+parts[len(parts)-1])
	}
	for n := range m.Deployments {
		out = append(out, "deployments/"+n)
	}
	sort.Strings(out)
	return out
}

// RGPath is the lower-case ARM path of the fixture resource group.
func (m *Server) RGPath() string {
	return strings.ToLower("/subscriptions/" + Sub + "/resourceGroups/" + RG)
}

// ResPath is the Resources key of a resource of type typ (lower case,
// "microsoft.network/networkinterfaces") named name.
func (m *Server) ResPath(typ, name string) string {
	return m.RGPath() + "/providers/" + typ + "/" + strings.ToLower(name)
}

func (m *Server) errorf(format string, args ...any) {
	if m.Errorf != nil {
		m.Errorf(format, args...)
	}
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

// take pops a queued failure for op (Mu held).
func (m *Server) take(op string) (Fail, bool) {
	q := m.Fail[op]
	if len(q) == 0 {
		return Fail{}, false
	}
	m.Fail[op] = q[1:]
	return q[0], true
}

// ServeHTTP answers /login/…, /arm/… and /prices/… requests (the adapter's
// LoginURL, ManagementURL and PricesURL are URL+"/login", "/arm" and
// "/prices").
func (m *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

func (m *Server) login(w http.ResponseWriter, r *http.Request, body []byte) {
	m.Mu.Lock()
	m.Calls["login"]++
	f, failed := m.take("login")
	m.Mu.Unlock()
	if failed {
		writeJSON(w, f.Status, map[string]any{"error": f.Code, "error_description": "AADSTS50000: injected"})
		return
	}
	form, _ := url.ParseQuery(string(body))
	if r.Method != http.MethodPost || r.URL.Path != "/login/"+Tenant+"/oauth2/v2.0/token" {
		writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "AADSTS90002: Tenant not found."})
		return
	}
	if form.Get("grant_type") != "client_credentials" || form.Get("scope") != ManagementScope {
		writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "bad grant"})
		return
	}
	if form.Get("client_id") != Client || form.Get("client_secret") != Secret {
		// Entra ID echoes request details in descriptions; the adapter
		// must not pass them on.
		writeJSON(w, 401, map[string]any{"error": "invalid_client",
			"error_description": "AADSTS7000215: Invalid client secret provided. Ensure the secret being sent is " + form.Get("client_secret")})
		return
	}
	m.Mu.Lock()
	m.Logins++
	m.Mu.Unlock()
	writeJSON(w, 200, map[string]any{"token_type": "Bearer", "expires_in": 3599, "access_token": AccessToken})
}

var (
	subRe       = regexp.MustCompile(`^/subscriptions/([^/]+)$`)
	rgRouteRe   = regexp.MustCompile(`^/subscriptions/([^/]+)/resourcegroups/([^/]+)$`)
	permRe      = regexp.MustCompile(`/providers/microsoft\.authorization/permissions$`)
	versionsRe  = regexp.MustCompile(`^/subscriptions/[^/]+/providers/microsoft\.compute/locations/([^/]+)/publishers/([^/]+)/artifacttypes/vmimage/offers/([^/]+)/skus/([^/]+)/versions(/[^/]+)?$`)
	vnetGetRe   = regexp.MustCompile(`^/subscriptions/[^/]+/resourcegroups/([^/]+)/providers/microsoft\.network/virtualnetworks/([^/]+)$`)
	imageGetRe  = regexp.MustCompile(`^/subscriptions/[^/]+/resourcegroups/([^/]+)/providers/microsoft\.compute/images/([^/]+)$`)
	depRe       = regexp.MustCompile(`^(/subscriptions/[^/]+/resourcegroups/[^/]+)/providers/microsoft\.resources/deployments/([^/]+)(/cancel)?$`)
	resRe       = regexp.MustCompile(`^/subscriptions/[^/]+/resourcegroups/[^/]+/providers/microsoft\.(compute|network)/(virtualmachines|networkinterfaces|publicipaddresses|networksecuritygroups|disks)/([^/]+)$`)
	opRe        = regexp.MustCompile(`^/operations/(op-[a-z0-9-]+)$`)
	locFilterRe = regexp.MustCompile(`location eq '([a-z0-9]+)'`)
)

func (m *Server) arm(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	if r.Header.Get("Authorization") != "Bearer "+AccessToken {
		m.Mu.Lock()
		m.Unauth++
		m.Mu.Unlock()
		armErr(w, 401, "InvalidAuthenticationToken", "The access token is invalid.", "")
		return
	}
	m.Mu.Lock()
	if m.Expire > 0 {
		m.Expire--
		m.Mu.Unlock()
		armErr(w, 401, "ExpiredAuthenticationToken", "The access token expiry has passed.", "")
		return
	}
	m.Mu.Unlock()
	if r.URL.Query().Get("api-version") == "" && !opRe.MatchString(path) {
		armErr(w, 400, "MissingApiVersionParameter", "api-version required", "")
		return
	}
	lp := strings.ToLower(path)
	q := r.URL.Query()
	m.record(r.Method, lp, body)
	if m.catalogRoute(w, r, lp) {
		return
	}
	switch {
	case r.Method == http.MethodGet && lp == "/subscriptions":
		var v []any
		m.Mu.Lock()
		for _, s := range m.Subs {
			v = append(v, map[string]any{"subscriptionId": s, "state": "Enabled", "displayName": "Eridian Dev"})
		}
		m.Mu.Unlock()
		v = append(v, map[string]any{"subscriptionId": "77777777-1111-2222-3333-444444444444", "state": "Disabled"})
		writeJSON(w, 200, map[string]any{"value": v})
	case r.Method == http.MethodGet && subRe.MatchString(lp):
		id := subRe.FindStringSubmatch(lp)[1]
		m.Mu.Lock()
		subs := append([]string(nil), m.Subs...)
		m.Mu.Unlock()
		for _, s := range subs {
			if s == id {
				writeJSON(w, 200, map[string]any{"subscriptionId": s, "state": "Enabled"})
				return
			}
		}
		armErr(w, 404, "SubscriptionNotFound", "The subscription could not be found.", "")
	case r.Method == http.MethodGet && lp == "/subscriptions/"+Sub+"/locations":
		locs := []any{
			map[string]any{"name": "westeurope", "displayName": "West Europe", "metadata": map[string]any{"regionType": "Physical", "geographyGroup": "Europe"}},
			map[string]any{"name": "eastus", "displayName": "East US", "metadata": map[string]any{"regionType": "Physical", "geographyGroup": "US"}},
			map[string]any{"name": "europe", "displayName": "Europe", "metadata": map[string]any{"regionType": "Logical"}},
		}
		m.Mu.Lock()
		if m.MoreLocs {
			locs = append(locs, map[string]any{"name": "northeurope", "displayName": "North Europe", "metadata": map[string]any{"regionType": "Physical", "geographyGroup": "Europe"}},
				map[string]any{"name": "switzerlandwest", "displayName": "Switzerland West", "metadata": map[string]any{"regionType": "Physical", "geographyGroup": "Europe"}})
		}
		m.Mu.Unlock()
		writeJSON(w, 200, map[string]any{"value": locs})
	case r.Method == http.MethodGet && rgRouteRe.MatchString(lp):
		if rgRouteRe.FindStringSubmatch(lp)[2] == strings.ToLower(RG) {
			writeJSON(w, 200, map[string]any{"name": RG, "location": "westeurope"})
			return
		}
		armErr(w, 404, "ResourceGroupNotFound", "Resource group could not be found.", "")
	case r.Method == http.MethodGet && permRe.MatchString(lp):
		m.Mu.Lock()
		denied := append([]string{"Microsoft.Authorization/*/Delete"}, m.Denied...)
		for scope, extra := range m.DeniedAt {
			// Keys starting with "=" match one scope exactly.
			sc := strings.TrimSuffix(lp, "/providers/microsoft.authorization/permissions")
			if e, exact := strings.CutPrefix(scope, "="); (exact && sc == e) || (!exact && strings.Contains(sc+"/", scope)) {
				denied = append(denied, extra...)
			}
		}
		m.Mu.Unlock()
		writeJSON(w, 200, map[string]any{"value": []any{map[string]any{"actions": []string{"*"}, "notActions": denied}}})
	case r.Method == http.MethodGet && lp == "/subscriptions/"+Sub+"/providers/microsoft.compute/skus":
		m.skus(w, r)
	case r.Method == http.MethodGet && versionsRe.MatchString(lp):
		m.versions(w, versionsRe.FindStringSubmatch(lp))
	case r.Method == http.MethodGet && lp == "/subscriptions/"+Sub+"/providers/microsoft.compute/images":
		writeJSON(w, 200, map[string]any{"value": []any{goldenImage(), map[string]any{
			"id": "/subscriptions/" + Sub + "/resourceGroups/golden/providers/Microsoft.Compute/images/scratch", "name": "scratch",
			"location": "westeurope", "properties": map[string]any{"provisioningState": "Succeeded"}}}})
	case r.Method == http.MethodGet && imageGetRe.MatchString(lp):
		if g := imageGetRe.FindStringSubmatch(lp); g[1] == "golden" && g[2] == "eridian-ubuntu-v3" {
			writeJSON(w, 200, goldenImage())
			return
		}
		armErr(w, 404, "ResourceNotFound", "image not found", "")
	case r.Method == http.MethodGet && lp == "/subscriptions/"+Sub+"/providers/microsoft.network/virtualnetworks":
		m.Mu.Lock()
		none := m.NoVnets
		m.Mu.Unlock()
		if none {
			writeJSON(w, 200, map[string]any{"value": []any{}})
			return
		}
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
		if g[1] != m.RGPath() {
			armErr(w, 404, "ResourceGroupNotFound", "Resource group could not be found.", "")
			return
		}
		m.deploymentRoute(w, r, g[2], g[3] != "", body)
	case resRe.MatchString(lp):
		m.resource(w, r, lp, resRe.FindStringSubmatch(lp)[2], q, body)
	case r.Method == http.MethodGet && opRe.MatchString(lp):
		m.operation(w, opRe.FindStringSubmatch(lp)[1])
	default:
		m.errorf("mock azure: unexpected %s %s", r.Method, path)
		armErr(w, 400, "BadRequest", "unexpected request "+r.Method+" "+path, "")
	}
}

// PublicIP is the address the mock gives the public IP resource name
// (the first one is 20.50.0.7, then .8, ...).
func (m *Server) PublicIP(name string) string {
	m.ipMu.Lock()
	defer m.ipMu.Unlock()
	if m.ips == nil {
		m.ips = map[string]string{}
	}
	if ip, ok := m.ips[name]; ok {
		return ip
	}
	ip := fmt.Sprintf("20.50.0.%d", 7+len(m.ips))
	m.ips[name] = ip
	return ip
}
func goldenImage() map[string]any {
	return map[string]any{"id": "/subscriptions/" + Sub + "/resourceGroups/golden/providers/Microsoft.Compute/images/eridian-ubuntu-v3",
		"name": "eridian-ubuntu-v3", "location": "westeurope", "tags": map[string]any{"eridian-image": "1"},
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
		map[string]any{"id": "/subscriptions/" + Sub + "/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/vnet-edge",
			"name": "vnet-edge", "location": "westeurope", "properties": map[string]any{"subnets": []any{
				sub("edge", "10.10.1.0/24", false), sub("GatewaySubnet", "10.10.255.0/27", false), sub("apps", "10.10.2.0/24", true)}}},
		map[string]any{"id": "/subscriptions/" + Sub + "/resourceGroups/net-us/providers/Microsoft.Network/virtualNetworks/vnet-us",
			"name": "vnet-us", "location": "eastus", "properties": map[string]any{"subnets": []any{sub("default", "10.20.0.0/24", false)}}},
	}
}

func (m *Server) skus(w http.ResponseWriter, r *http.Request) {
	loc := ""
	if g := locFilterRe.FindStringSubmatch(r.URL.Query().Get("$filter")); g != nil {
		loc = g[1]
	}
	sku := func(name, vcpu, mem, arch, premium, gens string, restricted bool) map[string]any {
		caps := []any{}
		for _, kv := range [][2]string{{"vCPUs", vcpu}, {"MemoryGB", mem}, {"CpuArchitectureType", arch}, {"PremiumIO", premium}, {"HyperVGenerations", gens},
			{"AcceleratedNetworkingEnabled", "True"}} {
			caps = append(caps, map[string]any{"name": kv[0], "value": kv[1]})
		}
		k := map[string]any{"resourceType": "virtualMachines", "name": name, "family": "standard" + strings.TrimPrefix(name, "Standard_") + "Family",
			"locations": []string{loc}, "capabilities": caps}
		if restricted {
			k["restrictions"] = []any{map[string]any{"type": "Location", "values": []string{loc}, "reasonCode": "NotAvailableForSubscription",
				"restrictionInfo": map[string]any{"locations": []string{loc}}}}
		}
		return k
	}
	gpu := sku("Standard_NC4as_T4_v3", "4", "28", "x64", "True", "V1,V2", false)
	gpu["capabilities"] = append(gpu["capabilities"].([]any), map[string]any{"name": "GPUs", "value": "1"})
	zonal := sku("Standard_E2s_v5", "2", "16", "x64", "True", "V1,V2", false)
	zonal["restrictions"] = []any{map[string]any{"type": "Zone", "values": []string{loc}, "reasonCode": "NotAvailableForSubscription",
		"restrictionInfo": map[string]any{"locations": []string{loc}, "zones": []string{"3", "1", "2"}}}}
	pages := [][]any{{
		sku("Standard_B2s", "2", "4", "x64", "True", "V1,V2", false),
		sku("Standard_D2s_v5", "2", "8", "x64", "True", "V1,V2", false),
		map[string]any{"resourceType": "disks", "name": "Premium_LRS", "locations": []string{loc}},
	}, {
		sku("Standard_D2ps_v5", "2", "8", "Arm64", "True", "V2", false),
		sku("Standard_D4s_v5", "4", "16", "x64", "True", "V1,V2", true),
		sku("Standard_F2s_v2", "2", "4", "x64", "True", "V1", false),
		sku("Standard_D2_v5", "2", "8", "x64", "False", "V1,V2", false),
		sku("Standard_B1ls", "1", "0.5", "x64", "True", "V1,V2", false),
		gpu, zonal,
	}}
	m.Mu.Lock()
	n := m.ManySKUs
	m.Mu.Unlock()
	for i := 0; i < n; i += 100 {
		var p []any
		for j := i; j < min(i+100, n); j++ {
			p = append(p, sku(fmt.Sprintf("Standard_X%ds_v9", j+1), fmt.Sprint(2+j%64), fmt.Sprint(4+j%256), []string{"x64", "Arm64"}[j%2], "True", "V2", j%7 == 0))
		}
		pages = append(pages, p)
	}
	page := 1
	if s := r.URL.Query().Get("page"); s != "" {
		fmt.Sscan(s, &page)
	}
	out := map[string]any{"value": pages[page-1]}
	if page < len(pages) {
		q := r.URL.Query()
		q.Set("page", fmt.Sprint(page+1))
		out["nextLink"] = m.URL + r.URL.Path + "?" + q.Encode()
	}
	writeJSON(w, 200, out)
}

func (m *Server) versions(w http.ResponseWriter, g []string) {
	loc, pub, offer, sku, ver := g[1], g[2], g[3], g[4], strings.TrimPrefix(g[5], "/")
	im, ok := findImage(loc, pub, offer, sku)
	if !ok || (ver != "" && ver != im.version) {
		if ver == "" {
			writeJSON(w, 200, []any{})
		} else {
			armErr(w, 404, "ImageNotFound", "image not found", "")
		}
		return
	}
	if ver == "" {
		writeJSON(w, 200, []any{map[string]any{"name": im.version, "location": loc}})
		return
	}
	size := 30
	if im.os == "Windows" {
		size = 127
	}
	props := map[string]any{"osDiskImage": map[string]any{"operatingSystem": im.os, "sizeInGb": size}, "architecture": im.arch, "hyperVGeneration": im.gen}
	if im.plan {
		props["plan"] = map[string]any{"publisher": im.pub, "product": im.offer, "name": im.sku}
	}
	writeJSON(w, 200, map[string]any{"name": ver, "properties": props})
}

// ---- deployments ----

// finish completes a deployment (Mu held): on success every templated
// resource exists; a failure leaves the public IP and NIC behind (a
// partial create).
func (m *Server) finish(d *Deployment, state string) {
	d.State = state
	res := d.Body["properties"].(map[string]any)["template"].(map[string]any)["resources"].([]any)
	for _, x := range res {
		rm := x.(map[string]any)
		typ, name := strings.ToLower(rm["type"].(string)), rm["name"].(string)
		switch typ {
		case "microsoft.network/publicipaddresses", "microsoft.network/networkinterfaces", "microsoft.network/networksecuritygroups":
			m.Resources[m.ResPath(typ, name)] = rm
		case "microsoft.compute/virtualmachines":
			if state != "Succeeded" {
				continue
			}
			m.Resources[m.ResPath(typ, name)] = rm
			m.Resources[m.ResPath("microsoft.compute/disks", name+"-osdisk")] = map[string]any{"name": name + "-osdisk"}
		}
	}
}

func (m *Server) deploymentRoute(w http.ResponseWriter, r *http.Request, name string, cancel bool, body []byte) {
	m.Mu.Lock()
	op := r.Method + " deployment"
	if cancel {
		op = "POST cancel"
	}
	m.Calls[op]++
	if f, ok := m.take(op); ok {
		m.Mu.Unlock()
		armErr(w, f.Status, f.Code, "injected "+f.Code, f.Detail)
		return
	}
	lost := m.Lose[op] > 0
	if lost {
		m.Lose[op]--
	}
	d := m.Deployments[name]
	var hook func()
	switch {
	case cancel:
		if d == nil || d.State != "Running" {
			m.Mu.Unlock()
			armErr(w, 409, "DeploymentCannotBeCancelled", "not running", "")
			return
		}
		d.canceled = true
		m.finish(d, "Canceled")
		m.Mu.Unlock()
		w.WriteHeader(204)
		return
	case r.Method == http.MethodPut:
		if d != nil && d.State == "Running" {
			m.Mu.Unlock()
			armErr(w, 409, "DeploymentActive", "Unable to edit or replace deployment "+name+": previous deployment is still active", "")
			return
		}
		var b map[string]any
		if err := json.Unmarshal(body, &b); err != nil {
			m.Mu.Unlock()
			armErr(w, 400, "InvalidRequestContent", err.Error(), "")
			return
		}
		nd := &Deployment{Name: name, State: "Running", Body: b}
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
		if len(m.DeployFail) > 0 {
			nd.failCode, m.DeployFail = m.DeployFail[0], m.DeployFail[1:]
		}
		m.Deployments[name] = nd
		m.Serial++
		serial := m.Serial
		m.Mu.Unlock()
		if lost {
			armErr(w, 500, "InternalServerError", "lost", "")
			return
		}
		w.Header().Set("Azure-AsyncOperation", fmt.Sprintf("%s/arm/operations/op-dep-%d", m.URL, serial))
		writeJSON(w, 201, map[string]any{"name": name, "properties": map[string]any{"provisioningState": "Accepted"}})
		return
	case r.Method == http.MethodGet:
		if d == nil {
			m.Mu.Unlock()
			armErr(w, 404, "DeploymentNotFound", "Deployment "+name+" could not be found.", "")
			return
		}
		if d.State == "Running" {
			d.polls++
			if d.polls > m.DeployPolls {
				if d.failCode != "" {
					m.finish(d, "Failed")
				} else {
					m.finish(d, "Succeeded")
					if m.OnDeploy != nil {
						c, f := *d, m.OnDeploy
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
		m.Mu.Unlock()
		if hook != nil {
			go hook()
		}
		writeJSON(w, 200, out)
		return
	case r.Method == http.MethodDelete:
		delete(m.Deployments, name)
		m.Mu.Unlock()
		w.WriteHeader(204)
		return
	}
	m.Mu.Unlock()
	armErr(w, 405, "MethodNotAllowed", "no", "")
}

// ---- resources and asynchronous deletes ----

func (m *Server) resource(w http.ResponseWriter, r *http.Request, lp, kind string, q url.Values, reqBody []byte) {
	m.Mu.Lock()
	op := r.Method + " " + kind
	m.Calls[op]++
	if f, ok := m.take(op); ok {
		m.Mu.Unlock()
		armErr(w, f.Status, f.Code, "injected "+f.Code, f.Detail)
		return
	}
	res, ok := m.Resources[lp]
	switch r.Method {
	case http.MethodGet:
		m.Mu.Unlock()
		if !ok {
			armErr(w, 404, "ResourceNotFound", "The Resource was not found.", "")
			return
		}
		switch kind {
		case "virtualmachines":
			osType := "Linux"
			if props, ok := res["properties"].(map[string]any); ok {
				if op, ok := props["osProfile"].(map[string]any); ok && op["windowsConfiguration"] != nil {
					osType = "Windows"
				}
			}
			writeJSON(w, 200, map[string]any{"name": res["name"], "properties": map[string]any{"provisioningState": "Succeeded",
				"storageProfile": map[string]any{"osDisk": map[string]any{"osType": osType}},
				"instanceView":   map[string]any{"statuses": []any{map[string]any{"code": "ProvisioningState/succeeded"}, map[string]any{"code": "PowerState/running"}}}}})
		case "publicipaddresses":
			name, _ := res["name"].(string)
			alloc := "Static"
			if props, ok := res["properties"].(map[string]any); ok {
				if a, ok := props["publicIPAllocationMethod"].(string); ok && a != "" {
					alloc = a
				}
			}
			writeJSON(w, 200, map[string]any{"name": res["name"], "properties": map[string]any{"ipAddress": m.PublicIP(name), "publicIPAllocationMethod": alloc}})
		case "networkinterfaces":
			writeJSON(w, 200, map[string]any{"name": res["name"], "properties": map[string]any{"ipConfigurations": []any{
				map[string]any{"properties": map[string]any{"privateIPAddress": "10.10.1.4"}}}}})
		default:
			writeJSON(w, 200, res)
		}
	case http.MethodPut:
		// Card D5: an existing network security group is written back
		// whole (its security rules change).
		if !ok || kind != "networksecuritygroups" {
			m.Mu.Unlock()
			armErr(w, 405, "MethodNotAllowed", "no", "")
			return
		}
		var body map[string]any
		if err := json.Unmarshal(reqBody, &body); err != nil {
			m.Mu.Unlock()
			armErr(w, 400, "InvalidRequestContent", "bad body", "")
			return
		}
		next := map[string]any{}
		for k, v := range res {
			next[k] = v
		}
		next["properties"] = body["properties"]
		m.Resources[lp] = next
		m.Mu.Unlock()
		writeJSON(w, 200, next)
	case http.MethodDelete:
		if !ok {
			m.Mu.Unlock()
			w.WriteHeader(204)
			return
		}
		m.Serial++
		id := fmt.Sprintf("op-%d", m.Serial)
		m.ops[id] = &operation{polls: m.OpPolls, done: func() {
			delete(m.Resources, lp)
			if kind == "virtualmachines" {
				// deleteOption Delete: the NIC and OS disk go with the VM.
				name := lp[strings.LastIndex(lp, "/")+1:]
				delete(m.Resources, m.ResPath("microsoft.network/networkinterfaces", name+"-nic"))
				delete(m.Resources, m.ResPath("microsoft.compute/disks", name+"-osdisk"))
			}
		}}
		m.Mu.Unlock()
		w.Header().Set("Azure-AsyncOperation", m.URL+"/arm/operations/"+id)
		w.Header().Set("Location", m.URL+"/arm/operations/"+id+"?location=1")
		w.WriteHeader(202)
	default:
		m.Mu.Unlock()
		armErr(w, 405, "MethodNotAllowed", "no", "")
	}
}

func (m *Server) operation(w http.ResponseWriter, id string) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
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

func (m *Server) prices(w http.ResponseWriter, r *http.Request) {
	m.Mu.Lock()
	m.Calls["prices"]++
	f, failed := m.take("prices")
	m.Mu.Unlock()
	if failed {
		writeJSON(w, f.Status, map[string]any{"Error": map[string]any{"Code": f.Code, "Message": "injected"}})
		return
	}
	if r.Header.Get("Authorization") != "" {
		m.errorf("retail prices request carried credentials")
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
		m.Mu.Lock()
		n := m.ManySKUs
		m.Mu.Unlock()
		chunk := 4
		if n > 0 {
			chunk = 100
			for j := range n {
				name := fmt.Sprintf("Standard_X%ds_v9", j+1)
				items = append(items, item(name, name, "Virtual Machines Xsv9 Series", name, "1 Hour", fmt.Sprintf("0.%03d", 10+j%900)),
					item(name, name+" Spot", "Virtual Machines Xsv9 Series", name+" Spot", "1 Hour", "0.001"))
				if j%2 == 0 {
					items = append(items, item(name, name, "Virtual Machines Xsv9 Series Windows", name, "1 Hour", fmt.Sprintf("1.%03d", 10+j%900)))
				}
			}
		}
		page := 1
		if s := r.URL.Query().Get("page"); s != "" {
			fmt.Sscan(s, &page)
		}
		m.Mu.Lock()
		m.PricePages++
		m.Mu.Unlock()
		start, end := (page-1)*chunk, min(page*chunk, len(items))
		out := map[string]any{"BillingCurrency": "USD", "Items": items[start:end]}
		if end < len(items) {
			q := r.URL.Query()
			q.Set("page", fmt.Sprint(page+1))
			out["NextPageLink"] = m.URL + "/prices/api/retail/prices?" + q.Encode()
		}
		writeJSON(w, 200, out)
		return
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
			item("", "S4 LRS", "Standard HDD Managed Disks", "S4 LRS Disk", "1/Month", "1.54"),
			item("", "S10 LRS", "Standard HDD Managed Disks", "S10 LRS Disk", "1/Month", "5.89"),
		}
	case "Virtual Network":
		items = []any{
			item("", "Standard", "IP Addresses", "Standard IPv4 Static Public IP", "1 Hour", "0.005"),
			item("", "Basic", "IP Addresses", "Basic IPv4 Dynamic Public IP", "1 Hour", "0.004"),
		}
	}
	writeJSON(w, 200, map[string]any{"BillingCurrency": "USD", "Items": items})
}

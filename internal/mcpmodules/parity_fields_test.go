package mcpmodules_test

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Field parity: a write route mapped to a tool in mcpRoutes is only covered
// when the tool can also set what the route's request document holds. For
// every such route, routeBodies names the request type; its JSON fields,
// nested ones included, must each be
//   - an input property of the tool at the same place (below the body's
//     "at" property when the tool nests the document),
//   - in renamed: another input property carries it, or
//   - in omitted: with the reason why the tool cannot or need not set it.
//
// A new API field therefore fails here until the tool offers it or someone
// writes down why not; entries that no longer apply fail as stale.

// body is a write route's request document and where the tool takes it.
type body struct {
	doc any    // nil: the route takes no document
	at  string // input property holding the document ("" = top level)
	via string // tool taking the fields when it is not the route's own
}

// Services are published from drafts, so the draft tool takes their fields.
const draftTool = "eridian_delivery_draft_save"

const fieldsAt = "fields"

func routeBodies() map[string]body {
	none := body{}
	b := map[string]body{
		// sites, groups, settings-bearing resources: the document is fields
		"POST /api/v1/sites":                          {doc: apiv1.SiteRequest{}, at: fieldsAt},
		"PUT /api/v1/sites/{id}":                      {doc: apiv1.SiteRequest{}, at: fieldsAt},
		"POST /api/v1/groups":                         {doc: apiv1.GroupRequest{}, at: fieldsAt},
		"PUT /api/v1/groups/{id}":                     {doc: apiv1.GroupRequest{}, at: fieldsAt},
		"POST /api/v1/link-policies":                  {doc: apiv1.LinkPolicyRequest{}, at: fieldsAt},
		"PUT /api/v1/link-policies/{id}":              {doc: apiv1.LinkPolicyRequest{}, at: fieldsAt},
		"POST /api/v1/certificates":                   {doc: apiv1.CertificateRequest{}, at: fieldsAt},
		"PUT /api/v1/certificates/{id}":               {doc: apiv1.CertificateRequest{}, at: fieldsAt},
		"POST /api/v1/certificates/{id}/renew":        none,
		"POST /api/v1/certificates/{id}/rollback":     none,
		"POST /api/v1/dns-providers":                  {doc: apiv1.DNSProviderRequest{}, at: fieldsAt},
		"PUT /api/v1/dns-providers/{id}":              {doc: apiv1.DNSProviderRequest{}, at: fieldsAt},
		"POST /api/v1/dns-providers/{id}/test":        none,
		"POST /api/v1/remote-enrollments":             {doc: apiv1.RemoteEnrollmentRequest{}, at: fieldsAt},
		"POST /api/v1/remote-enrollments/{id}/cancel": none,
		"POST /api/v1/remote-enrollments/{id}/retry":  none,
		"POST /api/v1/certificates/readiness":         {doc: apiv1.CertificateReadinessRequest{}},
		// stored credentials
		"POST /api/v1/credentials":                      {doc: apiv1.StoredCredentialRequest{}},
		"POST /api/v1/credentials/test":                 {doc: apiv1.StoredCredentialTest{}},
		"POST /api/v1/credentials/{id}/rotate":          {doc: apiv1.StoredCredentialRotation{}},
		"PATCH /api/v1/credentials/{id}/options":        {doc: apiv1.CredentialOptionsUpdate{}},
		"POST /api/v1/origin-credentials/import":        {doc: apiv1.OriginCredentialImport{}},
		"POST /api/v1/settings/file-credentials/import": {doc: apiv1.FileCredentialImport{}},
		// shares
		"POST /api/v1/shares":                           {doc: apiv1.ShareRequest{}},
		"PUT /api/v1/shares/{id}":                       {doc: apiv1.ShareRequest{}},
		"POST /api/v1/shares/{id}/assignments":          {doc: apiv1.ShareAssignment{}},
		"POST /api/v1/shares/{id}/actions":              {doc: apiv1.ShareActionRequest{}},
		"POST /api/v1/shares/{id}/pause":                {doc: apiv1.SharePause{}},
		"POST /api/v1/shares/{id}/members/{node}/pause": {doc: apiv1.SharePause{}},
		"PUT /api/v1/shares/{id}/members/{node}":        {doc: apiv1.ShareMemberRequest{}},
		"POST /api/v1/shares/{id}/placement/plan":       {doc: apiv1.PlacementPlanRequest{}},
		"POST /api/v1/shares/{id}/placement/whatif":     {doc: apiv1.PlacementWhatIfRequest{}},
		"PUT /api/v1/shares/{id}/files/{path...}":       none, // raw bytes
		// servers
		"POST /api/v1/invitations":             {doc: apiv1.InvitationRequest{}},
		"PUT /api/v1/nodes/{id}/name":          {doc: apiv1.NodeRename{}},
		"POST /api/v1/fleet/actions":           {doc: apiv1.FleetAction{}},
		"POST /api/v1/nodes/{id}/approve":      {doc: apiv1.NodeApproval{}},
		"POST /api/v1/nodes/{id}/revoke":       none,
		"POST /api/v1/nodes/{id}/decommission": none,
		"POST /api/v1/nodes/{id}/assignment":   {doc: apiv1.NodeAssignment{}},
		"POST /api/v1/nodes/{id}/delivery":     {doc: apiv1.NodeDelivery{}},
		"POST /api/v1/nodes/{id}/maintenance":  {doc: apiv1.NodeMaintenance{}},
		"POST /api/v1/config/retry-reachable":  {doc: apiv1.ConfigRetryRequest{}},
		"PUT /api/v1/nodes/{id}/reach":         {doc: apiv1.NodeReachRequest{}},
		"PUT /api/v1/groups/{id}/reach":        {doc: apiv1.NodeReachRequest{}},
		"POST /api/v1/reach/enrollments":       {doc: apiv1.ReachEnroll{}},
		// settings
		"POST /api/v1/settings/cluster/validate":           {doc: apiv1.SettingsDocument{}},
		"PUT /api/v1/settings/cluster":                     {doc: apiv1.SettingsDocument{}},
		"POST /api/v1/settings/cluster/rollback":           {doc: apiv1.SettingsRollback{}},
		"POST /api/v1/settings/node/validate":              {doc: apiv1.AgentSettings{}},
		"PUT /api/v1/settings/node":                        {doc: apiv1.AgentSettings{}},
		"POST /api/v1/settings/node/rollback":              {doc: apiv1.VersionRollback{}},
		"POST /api/v1/groups/{id}/agent-settings/validate": {doc: apiv1.AgentSettings{}},
		"PUT /api/v1/groups/{id}/agent-settings":           {doc: apiv1.AgentSettings{}},
		"POST /api/v1/groups/{id}/agent-settings/rollback": {doc: apiv1.VersionRollback{}},
		"POST /api/v1/nodes/{id}/agent-settings/validate":  {doc: apiv1.AgentSettings{}},
		"PUT /api/v1/nodes/{id}/agent-settings":            {doc: apiv1.AgentSettings{}},
		"POST /api/v1/nodes/{id}/agent-settings/rollback":  {doc: apiv1.VersionRollback{}},
		"POST /api/v1/transport/validate":                  {doc: apiv1.TransportSettings{}, at: "values"},
		"PUT /api/v1/transport":                            {doc: apiv1.TransportSettings{}, at: "values"},
		"POST /api/v1/transport/rollback":                  {doc: apiv1.TransportRollback{}},
		"PUT /api/v1/ops/settings":                         {doc: apiv1.OpsSettings{}, at: "values"},
		"POST /api/v1/ops/settings/rollback":               {doc: apiv1.VersionRollback{}},
		"POST /api/v1/settings/listen/validate":            {doc: apiv1.ListenChange{}},
		"POST /api/v1/settings/listen":                     {doc: apiv1.ListenChange{}},
		"POST /api/v1/settings/listen/confirm":             {doc: apiv1.ListenDecision{}},
		"POST /api/v1/settings/listen/revert":              {doc: apiv1.ListenDecision{}},
		"POST /api/v1/settings/listen/close-previous":      {doc: apiv1.ListenDecision{}},
		// operations
		"POST /api/v1/notifications/read":                {doc: apiv1.NotificationRead{}},
		"POST /api/v1/ops/test-email":                    none,
		"POST /api/v1/automation/rules":                  {doc: apiv1.AutomationRule{}, at: "rule"},
		"PUT /api/v1/automation/rules/{id}":              {doc: apiv1.AutomationRule{}, at: "rule"},
		"POST /api/v1/automation/dry-run":                {doc: apiv1.AutomationRule{}, at: "rule"},
		"POST /api/v1/automation/rules/{id}/dry-run":     none,
		"POST /api/v1/automation/approvals/{id}/approve": {doc: apiv1.ApprovalDecision{}},
		"POST /api/v1/automation/approvals/{id}/reject":  {doc: apiv1.ApprovalDecision{}},
		"POST /api/v1/alerts/{id}/acknowledge":           none,
		"POST /api/v1/jobs/{id}/cancel":                  none,
		"POST /api/v1/jobs/{id}/retry":                   none,
		// delivery
		"POST /api/v1/services":                       {doc: apiv1.ServiceRequest{}, via: draftTool},
		"PUT /api/v1/services/{id}":                   {doc: apiv1.ServiceRequest{}, via: draftTool},
		"POST /api/v1/services/{id}/rollout/{action}": none,
		"POST /api/v1/services/{id}/drift/reconcile":  none,
		"POST /api/v1/services/{id}/purges":           {doc: apiv1.CachePurgeRequest{}},
		"POST /api/v1/services/{id}/edge-check":       {doc: apiv1.EdgeCheckRequest{}},
		"POST /api/v1/services/{id}/signed-links":     {doc: apiv1.SignedLinkRequest{}},
		"POST /api/v1/drafts":                         {doc: apiv1.ServiceDraftRequest{}},
		"PUT /api/v1/drafts/{id}":                     {doc: apiv1.ServiceDraftRequest{}},
		"POST /api/v1/drafts/{id}/rollout":            {doc: apiv1.RolloutRequest{}},
		"POST /api/v1/drafts/{id}/rollout/preview":    {doc: apiv1.RolloutRequest{}},
		"POST /api/v1/zones":                          {doc: apiv1.ZoneRouteRequest{}},
		"PUT /api/v1/zones/{id}":                      {doc: apiv1.ZoneRouteRequest{}},
		"POST /api/v1/zones/{id}/test":                {doc: apiv1.RouteTestRequest{}},
		"POST /api/v1/zones/{id}/route-preview":       {doc: apiv1.RoutePreviewRequest{}},
		"POST /api/v1/zones/{id}/dns/sync":            none,
		"POST /api/v1/zones/{id}/dns/adopt":           {doc: apiv1.ZoneDNSAdopt{}},
		"POST /api/v1/geoip/refresh":                  {doc: apiv1.GeoIPRefresh{}},
		"POST /api/v1/customers":                      {doc: apiv1.CustomerRequest{}},
		"PUT /api/v1/customers/{id}":                  {doc: apiv1.CustomerRequest{}},
		"POST /api/v1/customers/{id}/suspension":      {doc: apiv1.CustomerSuspension{}},
		// cloud
		"PUT /api/v1/cloud-settings":                                {doc: apiv1.CloudSettings{}},
		"POST /api/v1/cloud-accounts":                               {doc: apiv1.CloudAccountRequest{}},
		"PUT /api/v1/cloud-accounts/{id}/settings":                  {doc: apiv1.CloudAccountSettings{}},
		"POST /api/v1/cloud-accounts/{id}/check":                    none,
		"POST /api/v1/cloud-accounts/{id}/disconnect":               none,
		"POST /api/v1/cloud-accounts/{id}/reconnect":                none,
		"POST /api/v1/cloud-provisions":                             {doc: apiv1.CloudProvisionRequest{}},
		"POST /api/v1/cloud-provisions/estimate":                    {doc: apiv1.CloudProvisionRequest{}},
		"POST /api/v1/cloud-provisions/{id}/cancel":                 none,
		"POST /api/v1/cloud-provisions/{id}/retry":                  none,
		"POST /api/v1/cloud-provisions/{id}/servers/{index}/remove": none,
		// DNS domains (contract v48, card D7)
		"POST /api/v1/dns/domains":                         {doc: apiv1.DNSDomainRequest{}, at: fieldsAt},
		"PUT /api/v1/dns/domains/{id}":                     {doc: apiv1.DNSDomainRequest{}, at: fieldsAt},
		"POST /api/v1/dns/domains/{id}/changes/preview":    {doc: apiv1.DNSChangeSet{}},
		"POST /api/v1/dns/domains/{id}/changes":            {doc: apiv1.DNSChangeSet{}},
		"POST /api/v1/dns/domains/{id}/history/{seq}/undo": none,
		"POST /api/v1/dns/domains/{id}/import":             {doc: apiv1.DNSImportRequest{}},
		"POST /api/v1/dns/domains/{id}/delegation/check":   none,
		"POST /api/v1/dns/domains/{id}/move-check":         none, // extra names travel as ?name= (input names)
		"POST /api/v1/dns/nameservers/{node_id}/take-over": none,
	}
	return b
}

// renamed: "METHOD route field" -> the input property carrying the field. A
// route ending in * covers every route with that prefix; a field ending in
// * covers every field with that prefix, and a target ending in * keeps
// the rest of its name. The longest matching field wins.
var renamed = map[string]string{
	"POST /api/v1/certificates private_key_pem":                 "private_key_pem", // SecretInputs, not in fields
	"PUT /api/v1/certificates/{id} private_key_pem":             "private_key_pem",
	"POST /api/v1/cloud-accounts credential_ref":                "auth_ref", // no input is named like a secret
	"PATCH /api/v1/credentials/{id}/options options":            "disk_sku", // with public_ip, ssh_public_key, locations, vm_sizes
	"PUT /api/v1/cloud-settings high_cost_threshold_usd_micros": "high_cost_threshold_usd",
	"POST /api/v1/credentials* data":                            "secret_data",
	"POST /api/v1/customers quota.*":                            "quota_*",
	"PUT /api/v1/customers/{id} quota.*":                        "quota_*",
	"POST /api/v1/nodes/{id}/delivery delivery":                 "action", // release, hold, drain
	"POST /api/v1/nodes/{id}/maintenance maintenance":           "action", // maintenance_on, maintenance_off
	"POST /api/v1/nodes/{id}/approve fingerprint":               "nodes[].fingerprint",
	"POST /api/v1/nodes/{id}/assignment group_ids[]":            "group_id", // add_group, remove_group: one at a time
	"POST /api/v1/invitations expires_in":                       "expires_in_seconds",
	"POST /api/v1/settings/cluster/validate scope":              "document",
	"PUT /api/v1/settings/cluster scope":                        "document",
	"POST /api/v1/shares/{id}/placement/plan placement.*":       "proposed.*",
	"PUT /api/v1/shares/{id} policy.*":                          "*",
	"PUT /api/v1/shares/{id} policy.exclusions[]":               "add_exclusions[]", // and remove_exclusions
	"POST /api/v1/zones/{id}/test client_location.*":            "client_*",
	"POST /api/v1/drafts/{id}/rollout* strategy.*":              "*",
}

// omitted: "METHOD route field" -> why the tool has no input for it.
var omitted = map[string]string{
	"POST /api/v1/cloud-provisions* idempotency_key":            "derived from the confirmation code, so a repeated confirmed call replays",
	"POST /api/v1/cloud-provisions* confirm_monthly_usd_micros": "the tool sends the estimate the user confirmed",
	"POST /api/v1/cloud-provisions* confirm_currency_rate":      "the tool sends the USD rate of the estimate the user confirmed (v49)",
	"POST /api/v1/drafts base_revision":                         "the controller takes the service's current revision",
	"POST /api/v1/automation/approvals/* rule_revision":         "the tool sends the revision of the rule its preview showed",
	"PUT /api/v1/drafts/{id} base_revision":                     "kept from the draft; expected_revision guards the edit",
	"POST /api/v1/dns/domains/{id}/changes* kind":               "eridian_dns_import applies imports with kind import; edits and undos leave it empty",
}

const (
	setByController = "stamped by the controller; ignored in a request (the revision travels in If-Match)"
	neverOverMCP    = "a person's password or MFA code never passes through MCP; the grant credentials.secret_write stands in for it"
	// siteUntilS4: site delivery (contract v51) has types only so far; the
	// controller refuses delivery mode site until its edge step is built.
	siteUntilS4 = "site delivery mode (contract v51): the MCP input comes with package S4; until the edge step is built the controller refuses site mode"
)

func init() {
	// Service specs, sent as they are or as a draft's spec.
	for route, p := range map[string]string{"POST /api/v1/services": "", "PUT /api/v1/services/{id}": "",
		"POST /api/v1/drafts": "spec.", "PUT /api/v1/drafts/{id}": "spec."} {
		for from, to := range map[string]string{
			"origin.kind": "origin_kind", "origin.path": "origin_path", "origin.share_id": "share_id",
			"origin.endpoints[].credential_ref": "endpoints[].auth_ref", "origin.*": "*", "targets.*": "*",
		} {
			renamed[route+" "+p+from] = to
		}
		// Contract v51: package S4 adds these inputs and removes both entries.
		omitted[route+" "+p+"delivery.*"] = siteUntilS4
		omitted[route+" "+p+"origin.endpoints[].host_from_client"] = siteUntilS4
		if p != "" {
			renamed[route+" "+p+"*"] = "*"
			omitted[route+" "+p+"schema"] = "a constant the tool adds"
		}
	}
	for _, r := range []string{"POST /api/v1/automation/rules", "PUT /api/v1/automation/rules/{id}", "POST /api/v1/automation/dry-run"} {
		for _, f := range []string{"id", "revision", "created_at", "updated_at", "updated_by"} {
			omitted[r+" "+f] = setByController
		}
	}
	for _, f := range []string{"revision", "updated_at", "updated_by"} {
		omitted["PUT /api/v1/cloud-settings "+f] = setByController
	}
	for _, r := range []string{"POST /api/v1/settings/cluster/validate", "PUT /api/v1/settings/cluster", "POST /api/v1/settings/cluster/rollback"} {
		omitted[r+" reauth.*"] = neverOverMCP
		if !strings.HasSuffix(r, "rollback") {
			for _, f := range []string{"revision", "updated_at", "updated_by"} {
				omitted[r+" "+f] = setByController
			}
		}
	}
	for _, doc := range []string{"settings/node", "groups/{id}/agent-settings", "nodes/{id}/agent-settings"} {
		for _, r := range []string{"PUT /api/v1/" + doc, "POST /api/v1/" + doc + "/validate"} {
			// One flat map: catalog keys of these typed knobs.
			for f, key := range map[string]string{"defaults_group_id": "defaults_group_id", "report_interval_seconds": apiv1.NodeKeyReportInterval,
				"scan_interval_minutes": apiv1.NodeKeyScanIntervalMins, "transfer_cap_mib_per_second": apiv1.NodeKeyTransferCap} {
				renamed[r+" "+f] = "values." + key
			}
			for _, f := range []string{"revision", "updated_at", "updated_by"} {
				omitted[r+" "+f] = setByController
			}
			omitted[r+" imported[]"] = "written by the controller when it imports a server's configuration file"
		}
	}
	for _, r := range []string{"POST /api/v1/credentials", "POST /api/v1/credentials/{id}/rotate", "POST /api/v1/origin-credentials/import",
		"POST /api/v1/settings/file-credentials/import"} {
		omitted[r+" password"], omitted[r+" code"] = neverOverMCP, neverOverMCP
	}
}

var timeType = reflect.TypeFor[time.Time]()

// apiFields lists the JSON fields of a request type: leaves by dotted path,
// lists of objects as path[].
func apiFields(t reflect.Type, prefix string, out map[string]bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	for _, f := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" || !f.IsExported() || (prefix == "" && name == "schema") {
			continue
		}
		ft := f.Type
		path := prefix + name
		for ft.Kind() == reflect.Pointer || (ft.Kind() == reflect.Slice && ft.Elem().Kind() != reflect.Uint8) {
			if ft.Kind() == reflect.Slice {
				path += "[]"
			}
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && ft != timeType {
			apiFields(ft, path+".", out)
			continue
		}
		out[path] = true
	}
}

type inputSchema struct {
	Properties           map[string]*inputSchema `json:"properties"`
	Items                *inputSchema            `json:"items"`
	AdditionalProperties json.RawMessage         `json:"additionalProperties"`
}

// free reports whether an object takes any property (a map).
func (s *inputSchema) free() bool {
	return len(s.Properties) == 0 && s.Items == nil && string(s.AdditionalProperties) != "false" && string(s.AdditionalProperties) != `{"not":{}}`
}

// has reports whether the schema takes a value at path.
func (s *inputSchema) has(path string) bool {
	for _, seg := range strings.Split(path, ".") {
		name := strings.TrimSuffix(seg, "[]")
		p := s.Properties[name]
		if p == nil {
			return s.free()
		}
		if s = p; name != seg && s.Items != nil {
			s = s.Items
		}
	}
	return true
}

// lookup finds the entry of m for a route's field (the one with the longest
// field) and marks it used.
func lookup(m map[string]string, used map[string]bool, route, field string) (string, bool) {
	best, bestF := "", ""
	for k := range m {
		i := strings.LastIndex(k, " ")
		r, f := k[:i], k[i+1:]
		rp, rok := strings.CutSuffix(r, "*")
		fp, fok := strings.CutSuffix(f, "*")
		if (r == route || (rok && strings.HasPrefix(route, rp))) && (f == field || (fok && strings.HasPrefix(field, fp))) &&
			(best == "" || len(f) > len(bestF)) {
			best, bestF = k, f
		}
	}
	if best == "" {
		return "", false
	}
	used[best] = true
	v := m[best]
	if p, ok := strings.CutSuffix(v, "*"); ok && strings.HasSuffix(bestF, "*") {
		v = p + strings.TrimPrefix(field, strings.TrimSuffix(bestF, "*"))
	}
	return v, true
}

// unset lists the fields of doc that at takes neither itself nor through a
// renamed or omitted entry.
func unset(route string, doc any, root, at *inputSchema, usedR, usedO map[string]bool) (missing, bad []string, n int) {
	api := map[string]bool{}
	apiFields(reflect.TypeOf(doc), "", api)
	for f := range api {
		if at.has(f) {
			continue
		}
		if why, ok := lookup(omitted, usedO, route, f); ok {
			if len(why) < 20 {
				bad = append(bad, "omitted "+route+" "+f+": give a reason")
			}
			continue
		}
		if to, ok := lookup(renamed, usedR, route, f); ok {
			if !root.has(to) {
				bad = append(bad, "renamed "+route+" "+f+": the tool has no input "+to)
			}
			continue
		}
		missing = append(missing, f)
	}
	sort.Strings(missing)
	return missing, bad, len(api)
}

func toolSchema(t *testing.T, tools map[string]mcpserver.ToolDoc, name string) *inputSchema {
	t.Helper()
	s := &inputSchema{}
	if err := json.Unmarshal(tools[name].InputSchema, s); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

// TestWriteFieldParity: see the comment at the top of the file.
func TestWriteFieldParity(t *testing.T) {
	tools := servedTools()
	bodies := routeBodies()
	usedR, usedO := map[string]bool{}, map[string]bool{}
	var problems []string
	checked, fields := 0, 0
	for route, tool := range mcpRoutes {
		if method, _, _ := strings.Cut(route, " "); method == "GET" || method == "DELETE" {
			continue
		}
		b, ok := bodies[route]
		if !ok {
			problems = append(problems, route+": name its request type in routeBodies (internal/mcpmodules/parity_fields_test.go)")
			continue
		}
		if b.doc == nil {
			continue
		}
		checked++
		if b.via != "" {
			tool = b.via
		}
		root := toolSchema(t, tools, tool)
		at := root
		if b.at != "" {
			if at = root.Properties[b.at]; at == nil {
				problems = append(problems, tool+" has no input property "+b.at)
				continue
			}
		}
		missing, bad, n := unset(route, b.doc, root, at, usedR, usedO)
		fields += n
		problems = append(problems, bad...)
		for _, f := range missing {
			problems = append(problems, tool+" cannot set "+f+" of "+route)
		}
	}
	for r := range bodies {
		if _, ok := mcpRoutes[r]; !ok {
			problems = append(problems, "routeBodies lists "+r+", which mcpRoutes does not (stale entry)")
		}
	}
	for k := range renamed {
		if !usedR[k] {
			problems = append(problems, "renamed entry "+k+" matches nothing the tool lacks (stale entry)")
		}
	}
	for k := range omitted {
		if !usedO[k] {
			problems = append(problems, "omitted entry "+k+" matches nothing the tool lacks (stale entry)")
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
	t.Logf("%d write routes with a document, %d fields, %d renamed, %d omitted", checked, fields, len(renamed), len(omitted))
}

// TestFieldParityCatchesGaps: the check notices the gaps it was written
// for, among them the share name eridian_share_update could not set before
// 1.1.13, also in nested documents and lists.
func TestFieldParityCatchesGaps(t *testing.T) {
	tools := servedTools()
	bodies := routeBodies()
	drop := func(s *inputSchema, path string) {
		segs := strings.Split(path, ".")
		for _, seg := range segs[:len(segs)-1] {
			name := strings.TrimSuffix(seg, "[]")
			if s = s.Properties[name]; name != seg {
				s = s.Items
			}
		}
		if s.Properties[segs[len(segs)-1]] == nil {
			t.Fatalf("no property %s to drop", path)
		}
		delete(s.Properties, segs[len(segs)-1])
	}
	for _, c := range []struct{ route, prop, field string }{
		{"PUT /api/v1/shares/{id}", "name", "name"},
		{"PUT /api/v1/zones/{id}", "site_id", "site_id"},
		{"PUT /api/v1/dns-providers/{id}", "fields.settings.server", "settings.server"},
		{"POST /api/v1/certificates", "fields.challenges[].dns_provider_id", "challenges[].dns_provider_id"},
		{"POST /api/v1/cloud-provisions", "shares[].role", "shares[].role"},
	} {
		tool, b := mcpRoutes[c.route], bodies[c.route]
		root := toolSchema(t, tools, tool)
		drop(root, c.prop)
		at := root
		if b.at != "" {
			at = root.Properties[b.at]
		}
		missing, _, _ := unset(c.route, b.doc, root, at, map[string]bool{}, map[string]bool{})
		if len(missing) != 1 || missing[0] != c.field {
			t.Errorf("%s without %s: missing %v, want %s", tool, c.prop, missing, c.field)
		}
	}
}

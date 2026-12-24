package mcpfleet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Settings-bearing resources (card ST4): link policies, certificates,
// remote enrollment targets and enrollments, stored credential metadata.
// Each gets a read tool (one item by ID, or a page) and a change tool
// (create, update, delete and the resource's operations) that always
// previews first and applies with the confirmation, conditional on the
// previewed revision. Request bodies are passed as "fields" (the API
// request document without its schema, which the tool adds); responses are
// redacted. Secret material is never returned.

// Change actions.
const (
	ActionCreate = "create"
	ActionUpdate = "update"
	ActionDelete = "delete"
)

// resource describes one API collection.
type resource struct {
	tool, title, noun string // tool prefix (eridian_<plural> / eridian_<tool>_change), display name
	plural            string // read tool suffix (default tool+"s")
	base              string // collection path
	idField, prefix   string
	readPerms         []string
	editPerms         []string
	reqSchema         string   // create/update request schema ("" none)
	actions           []string // create, update, delete and POST {id}/{op} operations
	ifMatch           map[string]bool
	filters           []string          // list query parameters
	extras            map[string]string // read output key → GET path (no id)
	describe          string
	consoleOnly       string // why some API operations are left to the console
	// merge, when set, makes update a partial edit: the request starts
	// from merge(current item) and fields overlay it (null removes one).
	merge func(cur map[string]any) map[string]any
	// settle, when set, adjusts a merged update to the fields given.
	settle func(body, fields map[string]any)
	// newReq returns the API's create/update request: the source of the
	// published fields schema and of the check a preview runs.
	newReq func() request
	// fieldDocs describe fields (dotted for nested ones), fieldEnums list
	// their values.
	fieldDocs  map[string]string
	fieldEnums map[string][]string
	// secret is a request field passed as its own argument
	// (mcpserver.ToolSpec.SecretInputs) instead of inside fields.
	secret string
}

func (r resource) readName() string {
	if r.plural != "" {
		return "eridian_" + r.plural
	}
	return "eridian_" + r.tool + "s"
}
func (r resource) changeName() string { return "eridian_" + r.tool + "_change" }

var (
	svcRead  = []string{"service.read"}
	svcWrite = []string{"service.read", "service.edit"}
)

// resources lists the collections (order = registration order).
func resources() []resource {
	return []resource{
		{tool: "link_policy", plural: "link_policies", title: "link policies", noun: "link policy", base: "/api/v1/link-policies", idField: "policy_id",
			prefix: apiv1.PrefixLinkPolicy, readPerms: readPerms, editPerms: writePerms, reqSchema: apiv1.SchemaLinkPolicyRequest,
			actions: []string{ActionCreate, ActionUpdate, ActionDelete}, ifMatch: map[string]bool{ActionUpdate: true, ActionDelete: true},
			filters:  []string{"node", "peer"},
			newReq:   func() request { return &apiv1.LinkPolicyRequest{} },
			describe: "Per-link replication policies between two servers (enabled, bandwidth cap per direction, slow threshold, attempts).",
			fieldDocs: map[string]string{
				"from_node_id":             "one server of the link (node_...); forward is data flowing from it",
				"to_node_id":               "the other server (node_...)",
				"enabled":                  "false stops replication over the link in both directions; omitted means false, so set it",
				"forward_bytes_per_second": "cap from -> to; 0 or omitted: none",
				"reverse_bytes_per_second": "cap to -> from; 0 or omitted: none",
				"slow_ms":                  "mean latency from which the link counts as degraded; 0: the fleet default",
				"max_attempts":             "attempts per chunk before another source is used; 0: the built-in 3",
				"note":                     "at most 256 characters"}},
		{tool: "certificate", title: "certificates", noun: "certificate", base: "/api/v1/certificates", idField: "certificate_id",
			prefix: apiv1.PrefixCertificate, readPerms: svcRead, editPerms: svcWrite, reqSchema: apiv1.SchemaCertificateRequest,
			actions: []string{ActionCreate, ActionUpdate, ActionDelete, "renew", "rollback"},
			ifMatch: map[string]bool{ActionUpdate: true, ActionDelete: true, "rollback": true},
			extras:  map[string]string{"acme": "/api/v1/certificates/acme", "dns_providers": "/api/v1/dns-providers"},
			newReq:  func() request { return &apiv1.CertificateRequest{} },
			merge:   certificateBase, settle: certificateSettle, secret: privateKeyField,
			fieldDocs: map[string]string{
				"name":            "display name, unique",
				"source":          "managed (ordered over ACME) or imported; fixed once created",
				"domains":         "managed: the host names to order; imported certificates take theirs from the PEM",
				"customer_id":     "owning customer (cust_...)",
				"certificate_pem": "imported: leaf first, then intermediates; the key goes in the private_key_pem argument, not here",
				"challenges":      "managed: ACME challenge per domain; domains not listed use http-01, wildcards need dns-01",
			},
			fieldEnums: map[string][]string{"source": {string(apiv1.CertificateManaged), string(apiv1.CertificateImported)},
				"challenges.type": {string(apiv1.ChallengeHTTP01), string(apiv1.ChallengeDNS01)}},
			describe: "TLS certificates for published services: managed (ACME) or imported. Imported key material is accepted as input " +
				"(private_key_pem of eridian_certificate_change) and never returned. The list includes whether ACME ordering is enabled (settings section acme) and the DNS providers. " +
				"Managed certificates choose the challenge per domain in challenges ([{domain, type: http-01|dns-01, dns_provider_id}]; " +
				"omitted domains use http-01, wildcards need dns-01). Check with eridian_certificate_readiness before creating."},
		{tool: "dns_provider", title: "DNS providers", noun: "DNS provider", base: "/api/v1/dns-providers", idField: "dns_provider_id",
			prefix: apiv1.PrefixDNSProvider, readPerms: svcRead, editPerms: writePerms, reqSchema: apiv1.SchemaDNSProviderRequest,
			actions: []string{ActionCreate, ActionUpdate, ActionDelete, "test"},
			ifMatch: map[string]bool{ActionUpdate: true, ActionDelete: true},
			extras:  map[string]string{"kinds": "/api/v1/dns-provider-kinds"},
			newReq:  func() request { return &apiv1.DNSProviderRequest{} },
			fieldDocs: map[string]string{
				"name":                     "display name, unique",
				"auth_ref":                 "stored credential (scred_...) of kind dns.<kind> holding the API secret; empty for kind eridian",
				"zones":                    "DNS zones the provider may change, e.g. example.com; kind eridian: names of hosted domains (eridian_dns_domains backend eridian)",
				"settings":                 "non-secret settings of the kind (none for eridian)",
				"settings.hosted_zone_id":  "route53, optional",
				"settings.subscription_id": "azure_dns, required",
				"settings.resource_group":  "azure_dns, required",
				"settings.project":         "google_dns, optional",
				"settings.server":          "rfc2136, required: host:port of the primary nameserver",
				"settings.tsig_key_name":   "rfc2136, required",
				"settings.tsig_algorithm":  "rfc2136 (default hmac-sha256)",
				"nameservers":              "host:port asked before the CA validates; default: the zone's own nameservers",
				"propagation_seconds":      "longest wait for the nameservers",
				"ttl":                      "TTL of the TXT records in seconds",
			},
			fieldEnums: map[string][]string{"kind": dnsKinds(), "settings.tsig_algorithm": apiv1.TSIGAlgorithms},
			describe: "DNS providers for ACME DNS-01 (card PD5) and managed zone records: kind (cloudflare, route53, azure_dns, google_dns, " +
				"rfc2136, eridian), zones, non-secret settings and auth_ref, the stored credential of kind dns.<kind> holding the API secret " +
				"(store it first with eridian_credential_change; the kinds list names each kind's fields). Kind eridian writes into domains " +
				"hosted on Eridian nameservers (eridian_dns_domains, backend eridian): no auth_ref, settings or nameservers; zones must be " +
				"hosted domain names. test signs in and finds every zone. Only outbound calls: provider APIs and the zone's nameservers."},
		{tool: "remote_enrollment", title: "remote enrollments", noun: "remote enrollment", base: "/api/v1/remote-enrollments",
			idField: "enrollment_id", prefix: apiv1.PrefixRemoteEnroll, readPerms: readPerms, editPerms: writePerms,
			reqSchema: apiv1.SchemaRemoteEnrollmentRequest, actions: []string{ActionCreate, "cancel", "retry"},
			ifMatch: map[string]bool{"cancel": true, "retry": true}, extras: map[string]string{"targets": "/api/v1/remote-targets"},
			newReq: func() request { return &apiv1.RemoteEnrollmentRequest{} },
			fieldDocs: map[string]string{
				"target":       "name of a configured target (eridian_remote_enrollments extra.targets)",
				"name":         "node name (default: the host name)",
				"max_attempts": "attempts before it fails (default 3, at most 10)"},
			describe: "Eridian-initiated enrollments over SSH, WinRM or to preinstalled agents, by configured target name; the list " +
				"includes the targets (cluster setting remote.targets, changed with eridian_settings_set)."},
		{tool: "credential", title: "stored credentials", noun: "stored credential", base: "/api/v1/credentials", idField: "credential_id",
			prefix: apiv1.PrefixStoredCredential, readPerms: readPerms, editPerms: writePerms,
			actions: credentialActions, filters: []string{"kind"}, // change tool: credentials.go
			extras: map[string]string{"kinds": "/api/v1/credential-kinds", "file_credentials": "/api/v1/settings/file-credentials",
				"origin_credentials": "/api/v1/origin-credentials/stored", "origin_credential_names": "/api/v1/origin-credentials"},
			describe: "Stored credential metadata (kind, name, created, rotated, users): secret data is never returned. The list includes " +
				"the credential kinds, deprecated configuration-file credentials awaiting import and stored origin credentials. " +
				"Create, rotate, test and import with eridian_credential_change (needs " + PermSecretWrite + "). " +
				"Cloud credential server options: eridian_cloud_account_options."},
		// Sites and groups (card W4): every node is in at most one site and
		// any number of groups (eridian_fleet_action set_site, add_group).
		{tool: "site", title: "sites", noun: "site", base: "/api/v1/sites", idField: "site_id", prefix: apiv1.PrefixSite,
			readPerms: readPerms, editPerms: writePerms, reqSchema: apiv1.SchemaSiteRequest,
			actions: []string{ActionCreate, ActionUpdate, ActionDelete}, ifMatch: map[string]bool{ActionUpdate: true, ActionDelete: true},
			merge: siteBase, newReq: func() request { return &apiv1.SiteRequest{} },
			fieldDocs: map[string]string{"exposure": "public, or internal: edges get only clients on private networks",
				"latitude": "with longitude", "longitude": "with latitude"},
			fieldEnums: map[string][]string{"exposure": {string(apiv1.ExposurePublic), string(apiv1.ExposureInternal)}},
			describe: "Sites: the locations servers belong to (routing and placement zones). Fields: name, description, city, latitude and " +
				"longitude (a map location overriding the built-in one for the name; set both coordinates or neither) and exposure " +
				"(public, or internal: its edges only get clients on private networks). Update is partial: give only the fields to change " +
				"(null clears one). Deleting is refused while servers are in the site."},
		{tool: "group", title: "groups", noun: "group", base: "/api/v1/groups", idField: "group_id", prefix: apiv1.PrefixGroup,
			readPerms: readPerms, editPerms: writePerms, reqSchema: apiv1.SchemaGroupRequest,
			actions: []string{ActionCreate, ActionUpdate, ActionDelete}, ifMatch: map[string]bool{ActionUpdate: true, ActionDelete: true},
			merge: groupBase, newReq: func() request { return &apiv1.GroupRequest{} },
			describe: "Groups: operator-defined sets of servers (service targets, placement filters, group node settings). Fields: name, " +
				"description. Update is partial: give only the fields to change (null clears one). Deleting is refused while servers are " +
				"in the group."},
	}
}

// siteBase is the request reproducing a site as stored: a built-in
// location is not an override.
func siteBase(cur map[string]any) map[string]any {
	keys := []string{"name", "description", "exposure"}
	if cur["location_source"] == "override" {
		keys = append(keys, "city", "latitude", "longitude")
	}
	return pick(cur, keys...)
}

func groupBase(cur map[string]any) map[string]any { return pick(cur, "name", "description") }

func pick(m map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// ResourceToolNames lists the tools resources registers.
func ResourceToolNames() []string {
	var out []string
	for _, r := range resources() {
		out = append(out, r.readName(), r.changeName())
	}
	return out
}

// ResourceReadInput selects one item or a page.
type ResourceReadInput struct {
	ID     string            `json:"id,omitempty" jsonschema:"one item by ID; empty: a page"`
	Filter map[string]string `json:"filter,omitempty" jsonschema:"list filters (see the tool description)"`
	Cursor string            `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page"`
	Limit  int               `json:"limit,omitempty" jsonschema:"page size (1-200, default 50)"`
}

// ResourceReadOutput is one item or a page (redacted).
type ResourceReadOutput struct {
	Item       map[string]any   `json:"item,omitempty"`
	Items      []map[string]any `json:"items,omitempty"`
	NextCursor string           `json:"next_cursor,omitempty"`
	Extra      map[string]any   `json:"extra,omitempty" jsonschema:"related state read with the page"`
	Note       string           `json:"note,omitempty"`
}

// ResourceChangeInput is a change to one item.
type ResourceChangeInput struct {
	Action           string         `json:"action"`
	ID               string         `json:"id,omitempty" jsonschema:"the item (every action but create)"`
	Fields           map[string]any `json:"fields,omitempty"`
	ExpectedRevision *uint64        `json:"expected_revision,omitempty" jsonschema:"the item's revision the change is based on; default: the current one"`
	Mode             string         `json:"mode,omitempty"`
	Confirmation     string         `json:"confirmation,omitempty"`
}

// ResourceImpact is what a change would do.
type ResourceImpact struct {
	Action   string         `json:"action"`
	ID       string         `json:"id,omitempty"`
	Revision uint64         `json:"revision,omitempty" jsonschema:"the item's revision the change applies to"`
	Current  map[string]any `json:"current,omitempty" jsonschema:"the item now (redacted)"`
	Proposed map[string]any `json:"proposed,omitempty" jsonschema:"the request that will be sent (redacted)"`
}

func (m *module) resources(r *mcpserver.Registry) {
	for _, res := range resources() {
		desc := res.describe
		if res.consoleOnly != "" {
			desc += " " + res.consoleOnly
		}
		filterText := ""
		if len(res.filters) > 0 {
			filterText = " Filters: " + strings.Join(res.filters, ", ") + "."
		}
		mcpserver.Register(r, mcpserver.ToolSpec{
			Name: res.readName(), Title: "Show " + res.title, Group: mcpserver.GroupFleet, Permissions: res.readPerms, ReadOnly: true,
			Description: desc + " id: one " + res.noun + "; no id: a page." + filterText,
			Schema: func(in *jsonschema.Schema) {
				maxLen(in, 64, "id")
				maxLen(in, 512, "cursor")
				lo, hi := 1.0, 200.0
				in.Properties["limit"].Minimum, in.Properties["limit"].Maximum = &lo, &hi
				n := len(res.filters)
				in.Properties["filter"].MaxProperties = &n
			},
		}, func(ctx context.Context, c *mcpserver.Call, in ResourceReadInput) (ResourceReadOutput, error) {
			return res.read(ctx, c, in)
		})
		if res.tool == "credential" {
			m.credentialChange(r, res) // secret input: its own input type
			continue
		}
		spec := mcpserver.ToolSpec{
			Name: res.changeName(), Title: "Change " + res.title, Group: mcpserver.GroupFleet, Permissions: res.editPerms,
			Destructive: slices.Contains(res.actions, ActionDelete),
			Description: "Change " + res.title + ": " + strings.Join(res.actions, ", ") + ". Preview first (default): nothing changes; show the " +
				"impact to the user, then apply with the confirmation. The write is conditional on the previewed revision." +
				map[bool]string{true: " " + res.consoleOnly, false: ""}[res.consoleOnly != ""],
			Schema: func(in *jsonschema.Schema) {
				enum(in, "action", res.actions...)
				maxLen(in, 64, "id")
				modeSchema(in)
				in.Properties["fields"] = res.fieldsSchema()
			},
		}
		if res.secret != "" {
			spec.SecretInputs = []string{res.secret}
			spec.Description += " An imported certificate's private key goes in " + res.secret + ", which is write-only: previews, results " +
				"and errors never contain it."
			spec.FieldHelp = map[string]string{"fields": "the private key goes in the " + res.secret + " argument, not in fields"}
			mcpserver.Register(r, spec, func(ctx context.Context, c *mcpserver.Call, in CertificateChangeInput) (ChangeResult[ResourceImpact, map[string]any], error) {
				return m.resourceChange(ctx, c, res, in.ResourceChangeInput, in.PrivateKeyPEM)
			})
			continue
		}
		mcpserver.Register(r, spec, func(ctx context.Context, c *mcpserver.Call, in ResourceChangeInput) (ChangeResult[ResourceImpact, map[string]any], error) {
			return m.resourceChange(ctx, c, res, in, "")
		})
	}
}

func redactMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var x map[string]any
	if json.Unmarshal(b, &x) != nil {
		return nil
	}
	if r, ok := redact(x).(map[string]any); ok {
		return r
	}
	return x
}

func (res resource) item(id string) string { return res.base + "/" + esc(id) }

func (res resource) read(ctx context.Context, c *mcpserver.Call, in ResourceReadInput) (ResourceReadOutput, error) {
	var out ResourceReadOutput
	if in.ID != "" {
		if err := checkID(in.ID, res.prefix, "id"); err != nil {
			return out, err
		}
		var v map[string]any
		if err := get(ctx, c, res.item(in.ID), nil, &v); err != nil {
			return out, err
		}
		out.Item = redactMap(v)
		return out, nil
	}
	q := url.Values{}
	for k, v := range in.Filter {
		if !slices.Contains(res.filters, k) {
			return out, apiv1.Errorf(apiv1.CodeInvalidArgument, "filter.%s is not a filter of %s (allowed: %s)", k, res.readName(),
				strings.Join(res.filters, ", ")).WithField("filter." + k)
		}
		setIf(q, k, v)
	}
	limit := in.Limit
	if limit == 0 {
		limit = 50
	}
	if err := pageQuery(q, "after", in.Cursor, limit); err != nil {
		return out, err
	}
	var page struct {
		Items      []map[string]any `json:"items"`
		NextCursor string           `json:"next_cursor"`
	}
	if err := get(ctx, c, res.base, q, &page); err != nil {
		return out, err
	}
	out.Items, out.NextCursor = []map[string]any{}, page.NextCursor
	for _, it := range page.Items {
		out.Items = append(out.Items, redactMap(it))
	}
	for k, p := range res.extras {
		var v any
		if err := get(ctx, c, p, nil, &v); err != nil {
			if out.Note != "" {
				out.Note += "; "
			}
			out.Note += k + " unavailable: " + codeOf(err)
			continue
		}
		if out.Extra == nil {
			out.Extra = map[string]any{}
		}
		out.Extra[k] = redact(v)
	}
	if res.consoleOnly != "" {
		out.Note = strings.TrimPrefix(out.Note+"; "+res.consoleOnly, "; ")
	}
	return out, nil
}

func revisionOf(v map[string]any) uint64 {
	if f, ok := v["revision"].(float64); ok && f > 0 {
		return uint64(f)
	}
	return 0
}

// resourceChange previews or applies a change; secret is the value of
// res.secret ("" when not given).
func (m *module) resourceChange(ctx context.Context, c *mcpserver.Call, res resource, in ResourceChangeInput, secret string) (ChangeResult[ResourceImpact, map[string]any], error) {
	type R = ChangeResult[ResourceImpact, map[string]any]
	tool := res.changeName()
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if !slices.Contains(res.actions, in.Action) {
		msg := "action must be one of " + strings.Join(res.actions, ", ")
		if res.consoleOnly != "" {
			msg += ". " + res.consoleOnly
		}
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, msg).WithField("action")
	}
	create := in.Action == ActionCreate
	switch {
	case create && in.ID != "":
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "create takes no id").WithField("id")
	case !create:
		if err := checkID(in.ID, res.prefix, "id"); err != nil {
			return R{}, err
		}
	}
	withBody := create || in.Action == ActionUpdate
	if !withBody && secret != "" {
		return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "%s takes no %s", in.Action, res.secret).WithField(res.secret)
	}
	if withBody && len(in.Fields) == 0 && secret == "" {
		return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "%s needs fields (the request document)", in.Action).WithField("fields")
	}
	if !withBody && len(in.Fields) > 0 {
		return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "%s takes no fields", in.Action).WithField("fields")
	}
	if res.secret == privateKeyField {
		if err := checkCertificatePEM(in.Fields); err != nil {
			return R{}, err
		}
	}
	key := struct {
		Action, ID, Secret string
		Fields             map[string]any
	}{in.Action, in.ID, secret, in.Fields}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	imp := ResourceImpact{Action: in.Action, ID: in.ID}
	var cur map[string]any
	if !create {
		if err := get(ctx, c, res.item(in.ID), nil, &cur); err != nil {
			return R{}, err
		}
		imp.Current, imp.Revision = redactMap(cur), revisionOf(cur)
		if in.ExpectedRevision != nil && *in.ExpectedRevision != imp.Revision {
			return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the %s is at revision %d, not %d: read it again", res.noun, imp.Revision,
				*in.ExpectedRevision).WithField("expected_revision")
		}
		if g != nil && g.revs[in.ID] != imp.Revision {
			return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the %s changed since the preview (now revision %d): preview again", res.noun, imp.Revision)
		}
	}
	var body map[string]any
	if withBody {
		body = map[string]any{}
		if in.Action == ActionUpdate && res.merge != nil {
			body = res.merge(cur) // partial edit: unspecified fields are kept
		}
		for k, v := range in.Fields {
			if v == nil && res.merge != nil {
				delete(body, k)
				continue
			}
			body[k] = v
		}
		if in.Action == ActionUpdate && res.settle != nil {
			res.settle(body, in.Fields)
		}
		if secret != "" {
			body[res.secret] = secret
		}
		body["schema"] = res.reqSchema
		if err := res.check(body); err != nil {
			return R{}, err
		}
		imp.Proposed = redactMap(body)
	}
	out := R{Mode: mode, Impact: imp, RequiresConfirmation: true, Disruptive: in.Action == ActionDelete}
	if out.Disruptive {
		out.DisruptiveReasons = []string{"deletes the " + res.noun}
	}
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{in.ID: imp.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if g == nil {
		return R{}, errNeedConfirmation(out.DisruptiveReasons)
	}
	var rev uint64
	if res.ifMatch[in.Action] {
		rev = imp.Revision
	}
	var result map[string]any
	switch in.Action {
	case ActionCreate:
		err = send(ctx, c, http.MethodPost, res.base, 0, body, &result)
	case ActionUpdate:
		err = send(ctx, c, http.MethodPut, res.item(in.ID), rev, body, &result)
	case ActionDelete:
		err = send(ctx, c, http.MethodDelete, res.item(in.ID), rev, nil, nil)
	default:
		err = send(ctx, c, http.MethodPost, res.item(in.ID)+"/"+in.Action, rev, nil, &result)
	}
	if err != nil {
		return R{}, res.fieldError(err)
	}
	out.Applied = true
	if result != nil {
		r := redactMap(result)
		out.Result = &r
	}
	return out, nil
}

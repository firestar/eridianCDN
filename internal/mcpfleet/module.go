// Package mcpfleet is Eridian's MCP fleet tool module (card MCP6):
// typed tools for the server inventory and enrollment, shares and
// memberships, replication transfers, replica placement, telemetry,
// alerts and jobs, each backed by the controller's own API routes; and
// read tools for the playground APIs (card MCP-PG-F: file versions and
// decisions, conflicts, placement what-if, catch-up).
//
// Reads need cluster.read (audit.read for events, team.read for the team). Writes need cluster.read and cluster.edit and
// run in two steps (see ChangeResult): a preview that changes nothing and
// reports the impact, then an apply that carries the preview's single-use
// confirmation. Disruptive changes (node trust and delivery, pausing or
// removing replication, placement and policy tightening, job cancel)
// cannot be applied without one. Every apply sends the revisions the
// preview read (If-Match or per-node revisions), so the controller refuses
// a change to anything modified in between; the controller also checks
// the credential's permissions on every request.
//
// Wiring: pass Tools to mcpserver.NewRegistry (stdio: mcpModules in
// internal/cli/mcp.go; the remote transport the same list).
package mcpfleet

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Permissions used by the tools.
const (
	permRead = "cluster.read"
	permEdit = "cluster.edit"
)

var (
	readPerms  = []string{permRead}
	writePerms = []string{permRead, permEdit}
)

const instructions = `Fleet tools (eridian_fleet_*, eridian_node_*, eridian_enrollment_*, eridian_share_*, eridian_transfer_*, eridian_telemetry, eridian_alert_*, eridian_job_*, eridian_automation_*, eridian_config_retry_reachable, eridian_events, eridian_team) read and change the controller's servers, shares and operations.
Write tools default to mode "preview": nothing changes, the result shows the impact and a single-use confirmation. Show disruptive previews (disruptive: true) to the user and apply (same arguments, mode "apply", the confirmation) only after they explicitly approve. confirm=<confirmation> alone, the delivery tools' spelling, does the same. A revision_mismatch means something changed since the preview: preview again. Approving nodes needs the key fingerprint the user confirmed on the node itself; never copy it from the preview without their confirmation.`

// Options configure Module.
type Options struct {
	// Now is a clock seam for tests (confirmation expiry).
	Now func() time.Time
}

// Tools is the module to pass to mcpserver.NewRegistry.
func Tools(r *mcpserver.Registry) { Module(Options{})(r) }

// Module returns the fleet module with options. Each module instance has
// its own confirmation store.
func Module(o Options) mcpserver.Module {
	return func(r *mcpserver.Registry) {
		m := &module{conf: newConfirmer(o.Now)}
		r.AddInstructions(instructions)
		m.inventory(r)
		m.shares(r)
		m.playground(r)
		m.transfers(r)
		m.operations(r)
		m.automation(r)
		m.health(r)
		events(r)
		m.fleetAction(r)
		m.settings(r)
		m.resources(r)            // card ST4 (+ sites and groups, card W4)
		m.listen(r)               // card ST5
		m.reach(r)                // card PD1
		m.siteExposure(r)         // card PD3
		m.certificateReadiness(r) // card PD5
		m.invitations(r)          // card W4
		m.nodeRename(r)           // card W4
		m.shareLifecycle(r)       // card W4
		m.notifications(r)        // card W4
		m.shareFiles(r)           // contract v45
		m.team(r)
	}
}

type module struct {
	conf *confirmer
}

// ToolNames lists the tools this module registers, in order.
var ToolNames = append([]string{
	"eridian_fleet_list", "eridian_node_get", "eridian_enrollment_status",
	"eridian_share_list", "eridian_share_get", "eridian_share_placement",
	"eridian_share_update", "eridian_share_pause", "eridian_share_member",
	"eridian_share_files", "eridian_share_conflicts", "eridian_share_placement_whatif",
	"eridian_share_catchup", "eridian_node_catchup",
	"eridian_transfer_list", "eridian_telemetry",
	"eridian_alert_list", "eridian_alert_get", "eridian_alert_acknowledge",
	"eridian_job_list", "eridian_job_get", "eridian_job_control",
	"eridian_automation_rules", "eridian_automation_rule_change", "eridian_automation_approvals", "eridian_automation_approval_change",
	"eridian_fleet_health", "eridian_node_actions", "eridian_config_retry_reachable", "eridian_events",
	"eridian_fleet_action",
	"eridian_settings_get", "eridian_settings_validate", "eridian_settings_set", "eridian_settings_history", "eridian_settings_rollback",
}, append(append(append(append(append(ResourceToolNames(), "eridian_listen", "eridian_listen_change"), ReachToolNames...), "eridian_certificate_readiness"),
	W4ToolNames...), append(slices.Clone(ShareFileToolNames), "eridian_team")...)...)

// W4ToolNames are the tools added by card W4 outside resources(), in
// registration order.
var W4ToolNames = []string{"eridian_invitations", "eridian_invitation_change", "eridian_node_rename",
	"eridian_share_change", "eridian_share_actions", "eridian_share_action",
	"eridian_notifications", "eridian_notifications_mark_read", "eridian_ops_test_email"}

// ---- shared helpers ----

func get(ctx context.Context, c *mcpserver.Call, path string, q url.Values, out any) error {
	return mcpserver.Get(ctx, c.Controller, path, q, out)
}

func send(ctx context.Context, c *mcpserver.Call, method, path string, rev uint64, body, out any) error {
	return sendQ(ctx, c, method, path, nil, rev, body, out)
}

// sendQ is send with a query.
func sendQ(ctx context.Context, c *mcpserver.Call, method, path string, q url.Values, rev uint64, body, out any) error {
	r := mcpserver.Request{Method: method, Path: path, Query: q, Body: body}
	if rev > 0 {
		r.IfMatch = apiv1.ETag(rev)
	}
	return c.Controller.Call(ctx, r, out)
}

// dnsConfirmNameserver is the controller's query parameter confirming that
// an assigned nameserver of a hosted DNS domain is taken out of service
// (dnshost.ConfirmNameserver, contract v48).
const dnsConfirmNameserver = "confirm_nameserver"

// nameserverQuery is the query confirming nameserver removal, or nil.
func nameserverQuery(confirm bool) url.Values {
	if !confirm {
		return nil
	}
	return url.Values{dnsConfirmNameserver: {"true"}}
}

func esc(s string) string { return mcpserver.PathEscape(s) }

// checkID validates an ID argument locally, so a bad one is an argument
// error naming the field rather than a controller 404.
func checkID(id, prefix, field string) error {
	if err := apiv1.ValidateID(id, prefix); err != nil {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s must be a %s_... ID", field, prefix).WithField(field)
	}
	return nil
}

func optID(id, prefix, field string) error {
	if id == "" {
		return nil
	}
	return checkID(id, prefix, field)
}

func setIf(q url.Values, k, v string) {
	if v != "" {
		q.Set(k, v)
	}
}

// pageQuery applies the MCP page bounds and the cursor.
func pageQuery(q url.Values, cursorParam, cursor string, limit int) error {
	n, err := mcpserver.PageLimit(limit)
	if err != nil {
		return err
	}
	if len(cursor) > 512 {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "cursor is not one this server returned").WithField("cursor")
	}
	q.Set("limit", strconv.Itoa(n))
	setIf(q, cursorParam, cursor)
	return nil
}

func enum(in *jsonschema.Schema, prop string, vals ...string) {
	p := in.Properties[prop]
	if p == nil {
		panic("mcpfleet: schema has no property " + prop)
	}
	p.Enum = make([]any, len(vals))
	for i, v := range vals {
		p.Enum[i] = v
	}
}

func modeSchema(in *jsonschema.Schema) {
	enum(in, "mode", ModePreview, ModeApply)
	in.Properties["mode"].Description = "preview (default): change nothing, report the impact and a confirmation; apply (default with a confirmation): perform the change."
	n := 64
	in.Properties["confirmation"].MaxLength = &n
	in.Properties["confirmation"].Description = "confirmation from the preview of exactly these arguments (required for disruptive changes)."
}

func maxLen(in *jsonschema.Schema, n int, props ...string) {
	for _, p := range props {
		v := n
		in.Properties[p].MaxLength = &v
	}
}

func notFound(err error) bool {
	return mcpserver.IsCode(err, apiv1.CodeNotFound) || mcpserver.IsCode(err, apiv1.CodeNotImplemented)
}

func codeOf(err error) string { return string(apiv1.CodeOf(err)) }

// ---- redaction ----

// secretKeys are object keys whose values are never returned, wherever
// they appear in free-form JSON (job payloads, results, event data).
var secretKeys = []string{"password", "passphrase", "secret", "token", "credential", "apikey", "api_key",
	"authorization", "bearer", "private_key", "privatekey", "cookie", "otp", "totp", "csrf"}

// tokenRe finds API credential secrets inside strings.
var tokenRe = regexp.MustCompile(regexp.QuoteMeta(apiv1.APICredentialTokenPrefix) + `[A-Za-z0-9_-]{8,}`)

// Redacted replaces withheld values.
const Redacted = "[redacted]"

func secretKey(k string) bool {
	k = strings.ToLower(k)
	for _, s := range secretKeys {
		if len(s) <= 4 {
			if k == s || strings.HasPrefix(k, s+"_") || strings.HasSuffix(k, "_"+s) {
				return true
			}
			continue
		}
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// redact returns v (decoded JSON) with secret-named values and
// credential-shaped strings replaced.
func redact(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			if secretKey(k) && x != nil && x != "" {
				out[k] = Redacted
				continue
			}
			out[k] = redact(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = redact(x)
		}
		return out
	case string:
		return redactText(t)
	}
	return v
}

func redactText(s string) string { return tokenRe.ReplaceAllString(s, Redacted) }

// redactRaw decodes and redacts free-form JSON; nil when empty.
func redactRaw(b json.RawMessage) any {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return Redacted
	}
	return redact(v)
}

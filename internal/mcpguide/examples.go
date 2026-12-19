package mcpguide

import (
	"encoding/json"
	"fmt"
)

// ToolExample is one documented call of a tool. Arguments are exactly what
// a client sends; IDs are placeholders (take real ones from the list
// tools). The module tests validate every example against the tool's input
// schema.
type ToolExample struct {
	Title     string         `json:"title"`
	Arguments map[string]any `json:"arguments"`
}

// toolNotes are the hand-written parts of a tool page.
type toolNotes struct {
	related  []string // guide topics or configuration keys
	examples []ToolExample
}

func ex(title, args string) ToolExample {
	var m map[string]any
	if err := json.Unmarshal([]byte(args), &m); err != nil {
		panic(fmt.Sprintf("mcpguide: example %q: %v", title, err))
	}
	return ToolExample{Title: title, Arguments: m}
}

func notes(related []string, examples ...ToolExample) toolNotes {
	return toolNotes{related: related, examples: examples}
}

var (
	relMCP      = []string{"mcp-stdio-setup", "mcp-remote-setup", "mcp-tools"}
	relGuide    = []string{"mcp-tools", "config-file", "config-precedence"}
	relFleet    = []string{"workflow-enroll-node", "troubleshoot-enrollment", "architecture"}
	relShares   = []string{"shares-replication", "troubleshoot-replication"}
	relOps      = []string{"alerts-email", "troubleshoot-replication"}
	relDelivery = []string{"publishing", "troubleshoot-delivery", "proxy-origins"}
	relZones    = []string{"zones-routing", "troubleshoot-routing", "workflow-sfo-site"}
	relCustomer = []string{"accounts-access", "publishing"}
	relCloud    = []string{"cloud-provisioning", "workflow-enroll-node"}
)

// toolCatalog documents every tool the transports serve
// (internal/mcpmodules). The mcpmodules tests fail when a served tool has
// no entry or an entry names no served tool.
var toolCatalog = map[string]toolNotes{
	// core (internal/mcpserver/core.go)
	"eridian_identity": notes(relMCP, ex("Who am I and what may I do", `{}`)),
	"eridian_status":   notes(relMCP, ex("Check the controller, TLS and the credential", `{}`)),
	"eridian_discover": notes(relMCP,
		ex("Every tool this credential may use now", `{"available_only":true}`),
		ex("Delivery tools, 20 per page", `{"group":"delivery","limit":20}`)),

	// guide (this package)
	"eridian_help": notes(relGuide,
		ex("Guide index and tool groups", `{}`),
		ex("Search topics, tools and settings", `{"query":"purge edge cache"}`),
		ex("Explain one setting", `{"key":"agent.transfer.concurrency"}`),
		ex("Current cluster value of a setting", `{"key":"transport.concurrency"}`),
		ex("One server's effective agent setting", `{"key":"agent_settings.scan_interval_minutes","node_id":"node_2kq9w4x7"}`),
		ex("A tool's arguments and examples", `{"tool":"eridian_fleet_action"}`),
		ex("Troubleshooting topics only", `{"category":"troubleshooting"}`)),
	"eridian_config_check": notes(relGuide,
		ex("Explain an agent's configuration file", `{"document":{"schema":"eridian.config/v1","roles":["agent"],"data_dir":"/var/lib/eridian","controller_url":"https://eridian.example.net:7404","agent":{"listen":":7401"}},"only_set":true}`),
		ex("Check a file as if run with --role edge", `{"document":{"schema":"eridian.config/v1","roles":["agent"],"data_dir":"/var/lib/eridian"},"roles":["edge"]}`)),

	// fleet (internal/mcpfleet)
	"eridian_fleet_list": notes(relFleet,
		ex("Offline servers", `{"connectivity":"offline"}`),
		ex("Servers waiting for approval", `{"membership":"pending","limit":100}`),
		ex("Edges of one site", `{"site_id":"site_sfo","role":"edge"}`)),
	"eridian_node_get":          notes(relFleet, ex("One server's detail", `{"node_id":"node_2kq9w4x7"}`)),
	"eridian_enrollment_status": notes(append([]string{"remote-enrollment"}, relFleet...), ex("Pending servers and remote enrollments", `{"limit":20}`)),
	"eridian_fleet_action": notes(relFleet,
		ex("Preview approving a server", `{"action":"approve","nodes":[{"id":"node_2kq9w4x7","fingerprint":"SHA256:9f2c..."}]}`),
		ex("Apply after the user approved the preview", `{"action":"approve","nodes":[{"id":"node_2kq9w4x7","fingerprint":"SHA256:9f2c..."}],"mode":"apply","confirmation":"mcf1_0123abcd"}`),
		ex("Release held servers to serve traffic", `{"action":"release","nodes":[{"id":"node_2kq9w4x7","revision":4}],"mode":"apply"}`)),
	"eridian_share_list": notes(relShares, ex("First page of shares", `{"limit":50}`)),
	"eridian_share_get":  notes(relShares, ex("A share with its members", `{"share_id":"share_media","members_limit":100}`)),
	"eridian_share_placement": notes(append([]string{"storage-layout"}, relShares...),
		ex("Current placement", `{"share_id":"share_media"}`),
		ex("Plan two copies per site (changes nothing)", `{"share_id":"share_media","proposed":{"copies":2}}`)),
	"eridian_share_update": notes(relShares,
		ex("Preview a replication window", `{"share_id":"share_media","revision":7,"schedule":{"mode":"windows","windows":[{"days":["mon","tue","wed","thu","fri"],"start":"22:00","end":"06:00"}]}}`),
		ex("Apply a per-transfer bandwidth cap", `{"share_id":"share_media","revision":7,"bandwidth":{"per_transfer_bytes_per_second":52428800},"mode":"apply"}`)),
	"eridian_share_pause": notes(relShares,
		ex("Preview pausing one server's membership", `{"share_id":"share_media","node_id":"node_2kq9w4x7","paused":true,"reason":"disk replacement"}`),
		ex("Resume the whole share", `{"share_id":"share_media","paused":false,"revision":8,"mode":"apply"}`)),
	"eridian_share_member": notes(relShares,
		ex("Preview adding a receive-only member", `{"share_id":"share_media","node_id":"node_2kq9w4x7","action":"set","role":"receive_only","path":"/srv/media"}`),
		ex("Preview removing a member", `{"share_id":"share_media","node_id":"node_2kq9w4x7","action":"remove"}`)),
	"eridian_transfer_list": notes(relShares,
		ex("Failing replication links", `{"state":"failing"}`),
		ex("Links of one share", `{"share_id":"share_media"}`)),
	"eridian_telemetry": notes(append([]string{"transport-settings"}, relShares...),
		ex("Fleet totals for the last hour", `{"scope":"fleet"}`),
		ex("One link over 24 hours with points", `{"scope":"link","from":"node_2kq9w4x7","to":"node_5mz1p8r3","range":"24h","include_points":true}`)),
	"eridian_alert_list":        notes(relOps, ex("Open alerts", `{"state":"open"}`)),
	"eridian_alert_get":         notes(relOps, ex("One alert", `{"alert_id":"alrt_4hd8s2"}`)),
	"eridian_alert_acknowledge": notes(relOps, ex("Acknowledge an alert", `{"alert_id":"alrt_4hd8s2"}`)),
	"eridian_job_list":          notes(relOps, ex("Failed jobs", `{"state":"failed"}`), ex("Ops jobs by type prefix", `{"type":"ops."}`)),
	"eridian_job_get":           notes(relOps, ex("One job with its timeline", `{"job_id":"job_9q2w8e"}`)),
	"eridian_job_control": notes(relOps,
		ex("Preview retrying a failed job", `{"job_id":"job_9q2w8e","action":"retry"}`),
		ex("Cancel after the user approved", `{"job_id":"job_9q2w8e","action":"cancel","mode":"apply","confirmation":"mcf1_0123abcd"}`)),

	// delivery (internal/mcpdelivery)
	"eridian_delivery_services": notes(relDelivery, ex("First page of services", `{}`)),
	"eridian_delivery_service":  notes(relDelivery, ex("A service with per-node drift", `{"service_id":"svc_web","drift":true}`)),
	"eridian_delivery_drafts":   notes(relDelivery, ex("Drafts of one service", `{"service_id":"svc_web"}`)),
	"eridian_delivery_draft_preview": notes(relDelivery,
		ex("What publishing a draft would change", `{"draft_id":"sdr_3n8v1k"}`)),
	"eridian_delivery_draft_save": notes(relDelivery,
		ex("Draft a new share-backed service", `{"name":"web","domains":["www.example.com"],"path_prefix":"/","listeners":["https"],"share_id":"share_media","site_ids":["site_sfo"]}`),
		ex("Edit a draft's domains", `{"draft_id":"sdr_3n8v1k","expected_revision":2,"domains":["www.example.com","static.example.com"]}`)),
	"eridian_delivery_draft_delete": notes(relDelivery, ex("Delete a draft", `{"draft_id":"sdr_3n8v1k","expected_revision":2}`)),
	"eridian_delivery_publish": notes(relDelivery,
		ex("Preview a staged rollout", `{"draft_id":"sdr_3n8v1k","stages":[{"percent":10},{"percent":100}],"bake_seconds":300}`),
		ex("Publish after the user approved the preview", `{"draft_id":"sdr_3n8v1k","stages":[{"percent":10},{"percent":100}],"bake_seconds":300,"confirm":"mcf1.AbC123"}`)),
	"eridian_delivery_rollout_action": notes(relDelivery,
		ex("Preview pausing a rollout", `{"service_id":"svc_web","action":"pause"}`),
		ex("Roll back after approval", `{"service_id":"svc_web","action":"rollback","confirm":"mcf1.AbC123"}`)),
	"eridian_delivery_unpublish": notes(relDelivery, ex("Preview unpublishing", `{"service_id":"svc_web"}`)),
	"eridian_delivery_purge": notes(relDelivery,
		ex("Preview purging one path", `{"service_id":"svc_web","paths":["/img/logo.png"]}`),
		ex("Purge a prefix after approval", `{"service_id":"svc_web","prefixes":["/img/"],"confirm":"mcf1.AbC123"}`)),
	"eridian_zones": notes(relZones, ex("Routes of one service", `{"service_id":"svc_web"}`)),
	"eridian_zone":  notes(relZones, ex("One zone route", `{"zone_id":"zone_sfo_web"}`)),
	"eridian_zone_save": notes(relZones,
		ex("Preview a new zone route", `{"service_id":"svc_web","site_id":"site_sfo","hostname":"sfo.cdn.example.com","edge_domain":"edge.example.com","lookup_node_ids":["node_2kq9w4x7","node_5mz1p8r3"],"strategy":"least_utilization"}`),
		ex("Change the strategy of a route", `{"zone_id":"zone_sfo_web","strategy":"consistent_hash","expected_revision":3}`)),
	"eridian_zone_delete": notes(relZones, ex("Preview deleting a route", `{"zone_id":"zone_sfo_web"}`)),
	"eridian_zone_test": notes(relZones,
		ex("Trace a request end to end", `{"zone_id":"zone_sfo_web","path":"/img/logo.png"}`),
		ex("Simulate an edge outage", `{"zone_id":"zone_sfo_web","path":"/","simulate":"edge_offline","trace_only":true}`)),
	"eridian_customers": notes(relCustomer, ex("First page of customers", `{}`)),
	"eridian_customer":  notes(relCustomer, ex("A customer's usage for a month", `{"customer_id":"cust_acme","period":"2026-11"}`)),
	"eridian_customer_create": notes(relCustomer,
		ex("Create a customer with a quota", `{"name":"Acme","email":"ops@acme.example","domains":["acme.example"],"quota_bytes":1099511627776,"quota_action":"advisory"}`)),
	"eridian_customer_update": notes(relCustomer,
		ex("Preview raising a quota", `{"customer_id":"cust_acme","quota_requests":50000000,"expected_revision":4}`)),
	"eridian_customer_suspension": notes(relCustomer,
		ex("Preview suspending a customer", `{"customer_id":"cust_acme","suspended":true,"reason":"unpaid invoice"}`)),
	"eridian_customer_delete": notes(relCustomer, ex("Preview deleting a customer", `{"customer_id":"cust_acme"}`)),
	"eridian_cloud_accounts":  notes(relCloud, ex("Providers and connected accounts", `{}`)),
	"eridian_cloud_account": notes(relCloud,
		ex("An account with its catalog and prices", `{"account_id":"cacct_aws1","catalog":true}`)),
	"eridian_cloud_account_action": notes(relCloud,
		ex("Re-check an account's access (preview)", `{"account_id":"cacct_aws1","action":"check"}`)),
	"eridian_cloud_provision": notes(relCloud,
		ex("Preview two edge servers (shows the monthly cost)", `{"account_id":"cacct_aws1","region":"us-west-1","image":"debian-12","size":"t3.small","network":"default","disk_gib":40,"quantity":2,"roles":["edge"],"placement":{"site_id":"site_sfo"}}`)),
	"eridian_cloud_provisions":       notes(relCloud, ex("Provisions of one account", `{"account_id":"cacct_aws1"}`)),
	"eridian_cloud_provision_status": notes(relCloud, ex("One provision's progress", `{"provision_id":"cprv_7x2m"}`)),
	"eridian_cloud_provision_action": notes(relCloud,
		ex("Preview cancelling a provision", `{"provision_id":"cprv_7x2m","action":"cancel"}`),
		ex("Preview removing the second server", `{"provision_id":"cprv_7x2m","action":"remove_server","server_index":2}`)),
}

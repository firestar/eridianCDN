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
	"eridian_share_files": notes(relShares,
		ex("Contested and recently changed files", `{"share_id":"share_media","limit":20}`),
		ex("Every server's copy of one file and the decision behind it", `{"share_id":"share_media","path":"docs/report.txt"}`)),
	"eridian_share_conflicts": notes(relShares,
		ex("Open conflicts with their decisions", `{"share_id":"share_media"}`),
		ex("One file's conflicts and retained versions on one server", `{"share_id":"share_media","node_id":"node_2kq9w4x7","path":"docs/report.txt","include_versions":true}`)),
	"eridian_share_placement_whatif": notes(append([]string{"storage-layout"}, relShares...),
		ex("Two more servers in a site, copies 1-3 compared (changes nothing)", `{"share_id":"share_media","extra_servers":[{"site_id":"site_sfo","count":2}],"compare_copies":[1,2,3]}`),
		ex("Full replication vs two copies (changes nothing)", `{"share_id":"share_media","full_replication":true,"compare_copies":[0,2]}`)),
	"eridian_share_catchup": notes(relShares,
		ex("Members most behind first", `{"share_id":"share_media","limit":20}`),
		ex("One server's catch-up with every remaining file", `{"share_id":"share_media","node_id":"node_2kq9w4x7"}`)),
	"eridian_node_catchup": notes(relShares, ex("A server's catch-up in each of its shares", `{"node_id":"node_2kq9w4x7"}`)),
	"eridian_transfer_list": notes(relShares,
		ex("Failing replication links", `{"state":"failing"}`),
		ex("Links of one share", `{"share_id":"share_media"}`)),
	"eridian_telemetry": notes(append([]string{"transport-settings"}, relShares...),
		ex("Fleet totals for the last hour", `{"scope":"fleet"}`),
		ex("One link over 24 hours with points", `{"scope":"link","from":"node_2kq9w4x7","to":"node_5mz1p8r3","range":"24h","include_points":true}`)),
	"eridian_fleet_health":           notes(relFleet, ex("Offline nodes", `{"connectivity":"offline","limit":20}`)),
	"eridian_node_actions":           notes(relOps, ex("Agent actions for a node", `{"node_id":"node_2kq9w4x7"}`)),
	"eridian_config_retry_reachable": notes(relFleet, ex("Preview a configuration retry", `{"node_ids":["node_2kq9w4x7"],"mode":"preview"}`)),
	"eridian_events":                 notes([]string{"accounts-access", "alerts-email"}, ex("Recent automation events", `{"type":"automation.","order":"desc","limit":20}`)),
	"eridian_automation_rules": notes(relOps,
		ex("List rules", `{"action":"list"}`),
		ex("Simulate an existing rule", `{"action":"dry_run","rule_id":"arule_4hd8s2"}`),
		ex("Try an unsaved rule", `{"action":"dry_run_draft","rule":{"name":"Failing links","enabled":true,"condition":"link_failing","action":"alert","scope":{}}}`)),
	"eridian_automation_rule_change": notes(relOps,
		ex("Preview a new rule", `{"action":"create","rule":{"name":"Failing links","enabled":true,"condition":"link_failing","action":"alert","scope":{}}}`),
		ex("Preview removing a rule", `{"action":"delete","rule_id":"arule_4hd8s2"}`)),
	"eridian_automation_approvals": notes(relOps, ex("Pending approvals", `{"state":"pending"}`)),
	"eridian_automation_approval_change": notes(relOps,
		ex("Review the action before approval", `{"action":"approve","approval_id":"appr_9q2w8e"}`),
		ex("Preview a rejection", `{"action":"reject","approval_id":"appr_9q2w8e","note":"Planned maintenance"}`)),
	"eridian_alert_list":        notes(relOps, ex("Open alerts", `{"state":"open"}`)),
	"eridian_alert_get":         notes(relOps, ex("One alert", `{"alert_id":"alrt_4hd8s2"}`)),
	"eridian_alert_acknowledge": notes(relOps, ex("Acknowledge an alert", `{"alert_id":"alrt_4hd8s2"}`)),
	"eridian_job_list":          notes(relOps, ex("Failed jobs", `{"state":"failed"}`), ex("Ops jobs by type prefix", `{"type":"ops."}`)),
	"eridian_job_get":           notes(relOps, ex("One job with its timeline", `{"job_id":"job_9q2w8e"}`)),
	"eridian_job_control": notes(relOps,
		ex("Preview retrying a failed job", `{"job_id":"job_9q2w8e","action":"retry"}`),
		ex("Cancel after the user approved", `{"job_id":"job_9q2w8e","action":"cancel","mode":"apply","confirmation":"mcf1_0123abcd"}`)),
	// settings (internal/mcpfleet/settings.go, cards ST1 + ST4)
	"eridian_settings_get": notes([]string{"runtime-settings", "settings.origins.allow_networks", "transport-settings", "agent-settings"},
		ex("Effective values, sources and shadowed file seeds", `{}`),
		ex("With delivery per server and history", `{"include_nodes":true,"include_history":true}`),
		ex("Peer transport settings and their built-in values", `{"document":"transport"}`),
		ex("One server's node settings, sources and apply state", `{"document":"server","node_id":"node_2kq9w4x7"}`),
		ex("Alert and automation limits", `{"document":"ops"}`)),
	"eridian_settings_validate": notes([]string{"runtime-settings"},
		ex("Check a private origin network (changes nothing)", `{"values":{"origins.allow_networks":["10.20.0.0/16"]}}`),
		ex("Check a group's transfer cap (changes nothing)", `{"document":"group","group_id":"grp_3n8v1k","values":{"agent.transfer_cap_mib_per_second":40}}`)),
	"eridian_settings_set": notes([]string{"runtime-settings", "transport-settings", "agent-settings"},
		ex("Preview allowing a private origin network", `{"values":{"origins.allow_networks":["10.20.0.0/16"]},"note":"lab origin"}`),
		ex("Apply after the user approved the preview", `{"values":{"origins.allow_networks":["10.20.0.0/16"]},"note":"lab origin","mode":"apply","confirmation":"mcf1_0123abcd"}`),
		ex("Preview resetting a key to its default", `{"values":{"origins.allow_networks":null}}`),
		ex("Preview SMTP host and port", `{"values":{"smtp.host":"mail.example.com","smtp.port":587}}`),
		ex("Preview eight transfers at once fleet-wide", `{"document":"transport","values":{"concurrency":8},"note":"faster catch-up"}`),
		ex("Preview debug logging on one server", `{"document":"server","node_id":"node_2kq9w4x7","values":{"log.level":"debug"}}`),
		ex("Preview a longer heartbeat alert delay", `{"document":"ops","values":{"heartbeat.overdue_seconds":120}}`)),
	"eridian_settings_history": notes([]string{"runtime-settings", "transport-settings"},
		ex("Earlier cluster settings versions", `{}`),
		ex("Earlier versions of a group's node settings", `{"document":"group","group_id":"grp_3n8v1k"}`)),
	"eridian_settings_rollback": notes([]string{"runtime-settings", "transport-settings"},
		ex("Preview restoring cluster settings revision 3", `{"revision":3,"note":"undo SMTP change"}`),
		ex("Preview restoring the built-in transport settings", `{"document":"transport","revision":0}`),
		ex("Preview restoring revision 2 of one server's node settings", `{"document":"server","node_id":"node_2kq9w4x7","revision":2,"note":"undo debug logging"}`),
		ex("Preview restoring the built-in ops settings", `{"document":"ops","revision":0}`)),

	// settings-bearing resources (internal/mcpfleet/resources.go, card ST4)
	"eridian_link_policies": notes(relShares,
		ex("Policies of one server", `{"filter":{"node":"node_2kq9w4x7"}}`),
		ex("One policy", `{"id":"lnk_4hd8s2"}`)),
	"eridian_link_policy_change": notes(relShares,
		ex("Preview a 50 MB/s cap between two servers", `{"action":"create","fields":{"from_node_id":"node_2kq9w4x7","to_node_id":"node_5mz1p8r3","enabled":true,"forward_bytes_per_second":52428800}}`),
		ex("Preview deleting a policy", `{"action":"delete","id":"lnk_4hd8s2"}`)),
	"eridian_certificates": notes(relDelivery,
		ex("Certificates and whether ACME is on", `{}`),
		ex("One certificate", `{"id":"crt_7x2m"}`)),
	"eridian_certificate_change": notes(relDelivery,
		ex("Preview a managed certificate", `{"action":"create","fields":{"name":"web","source":"managed","domains":["www.example.com"]}}`),
		ex("Preview a wildcard certificate validated over DNS-01 (card PD5)", `{"action":"create","fields":{"name":"wild","source":"managed","domains":["example.com","*.example.com"],"challenges":[{"domain":"example.com","type":"dns-01","dns_provider_id":"dnsp_5k2j"},{"domain":"*.example.com","type":"dns-01","dns_provider_id":"dnsp_5k2j"}]}}`),
		ex("Preview renewing now", `{"action":"renew","id":"crt_7x2m"}`),
		ex("Preview restoring the previous version", `{"action":"rollback","id":"crt_7x2m"}`)),
	"eridian_certificate_readiness": notes(relDelivery,
		ex("Can every managed certificate be validated?", `{}`),
		ex("Check domains before creating a certificate", `{"domains":["www.example.com","*.example.com"],"challenges":[{"domain":"*.example.com","type":"dns-01","dns_provider_id":"dnsp_5k2j"}]}`)),
	"eridian_dns_providers": notes(relDelivery,
		ex("DNS providers and the fields each kind's credential needs", `{}`),
		ex("One provider with its last test", `{"id":"dnsp_5k2j"}`)),
	"eridian_dns_provider_change": notes(relDelivery,
		ex("Preview a Cloudflare provider (credential stored first with eridian_credential_change kind dns.cloudflare)", `{"action":"create","fields":{"name":"cf","kind":"cloudflare","auth_ref":"scred_4hd8s2","zones":["example.com"]}}`),
		ex("Preview an RFC 2136 provider", `{"action":"create","fields":{"name":"bind","kind":"rfc2136","auth_ref":"scred_9q2w8e","zones":["example.net"],"settings":{"server":"ns1.example.net:53","tsig_key_name":"acme-update"}}}`),
		ex("Preview testing a provider", `{"action":"test","id":"dnsp_5k2j"}`)),
	"eridian_remote_enrollments": notes(append([]string{"remote-enrollment"}, relFleet...),
		ex("Enrollments and configured targets", `{}`)),
	"eridian_remote_enrollment_change": notes(append([]string{"remote-enrollment"}, relFleet...),
		ex("Preview enrolling a configured target", `{"action":"create","fields":{"target":"edge-pre-1"}}`),
		ex("Preview retrying a failed enrollment", `{"action":"retry","id":"renr_9q2w8e"}`)),
	"eridian_credentials": notes([]string{"runtime-settings"},
		ex("Stored credential metadata, kinds and file credentials to import", `{}`),
		ex("Cloud credentials only", `{"filter":{"kind":"cloud.aws"}}`)),
	"eridian_credential_change": notes([]string{"runtime-settings"},
		ex("Preview storing an SMTP password the user typed (needs credentials.secret_write; never echoed)",
			`{"action":"create","kind":"smtp.password","name":"relay","secret_data":{"password":"<the password the user gave>"}}`),
		ex("Preview rotating a stored credential", `{"action":"rotate","id":"scred_4hd8s2","secret_data":{"password":"<the new password>"}}`),
		ex("Preview importing a deprecated file credential", `{"action":"import_file","source":"smtp","name":"smtp"}`),
		ex("Preview deleting an unused credential", `{"action":"delete","id":"scred_4hd8s2"}`)),
	// controller listen addresses (internal/mcpfleet/listen.go, card ST5)
	"eridian_listen": notes([]string{"runtime-settings"},
		ex("Listen addresses, pending trial and node listener trials", `{}`)),
	"eridian_listen_change": notes([]string{"runtime-settings"},
		ex("Preview moving the node listener to port 7405", `{"action":"apply","values":{"listen":"127.0.0.1:7400","node_listen":":7405","public_url":"https://eridian.example.com"},"timeout_seconds":180}`),
		ex("Preview keeping a pending trial", `{"action":"confirm","trial_id":"lt_4f9a1c2b3d4e5f60"}`),
		ex("Preview reverting a pending trial", `{"action":"revert","trial_id":"lt_4f9a1c2b3d4e5f60"}`)),
	// node reachability (internal/mcpfleet/reach.go, card PD1)
	"eridian_reach": notes(relFleet,
		ex("Servers the controller dials", `{"reach_mode":"controller_dials"}`),
		ex("One server's reachability and last connections", `{"node_id":"node_2kq9w4x7"}`)),
	"eridian_reach_change": notes(relFleet,
		ex("Preview: the controller dials a cloud server", `{"scope":"node","id":"node_2kq9w4x7","reach_mode":"controller_dials","addresses":[{"role":"control","public":"203.0.113.9:7405"},{"role":"peer","public":"203.0.113.9:7401"}]}`),
		ex("Preview: LAN servers in a group use the internal controller URL", `{"scope":"group","id":"grp_lan","controller_urls":["https://eridian.lan:7404"]}`)),
	"eridian_reach_enrollments": notes(relFleet, ex("Controller-dialed enrollments", `{}`)),
	"eridian_reach_enrollment_change": notes(relFleet,
		ex("Preview dialing a preinstalled server to enroll it", `{"action":"start","address":"203.0.113.9:7405","host_key":"sha256:<from eridian identity>","name":"cloud-edge-1"}`),
		ex("Preview cancelling", `{"action":"cancel","id":"rch_4m2k9q"}`)),
	// card PD3: internal or public sites (edge exposure)
	"eridian_site_exposure": notes(relFleet,
		ex("Preview marking a LAN site internal", `{"site_id":"site_4k2m9q","exposure":"internal"}`)),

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
	"eridian_delivery_rollout_preview": notes(relDelivery,
		ex("Which servers land in each stage", `{"draft_id":"sdr_3n8v1k","stages":[{"percent":10},{"percent":50},{"percent":100}],"bake_seconds":300}`),
		ex("Two canaries first, manual stages", `{"draft_id":"sdr_3n8v1k","stages":[{"percent":0,"node_ids":["node_2kq9w4x7","node_5mz1p8r3"]},{"percent":100}],"manual":true,"max_failed_nodes":1}`)),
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
		ex("Simulate an edge outage", `{"zone_id":"zone_sfo_web","path":"/","simulate":"edge_offline","trace_only":true}`),
		ex("Combined outage: fallback site down and one edge stale", `{"zone_id":"zone_sfo_web","path":"/img/logo.png","simulate":"combined","down_site_ids":["site_lax"],"stale_edge_ids":["node_5mz1p8r3"],"trace_only":true}`)),
	"eridian_zone_route_preview": notes(relZones,
		ex("Where a hot-file burst of 20 requests goes", `{"zone_id":"zone_sfo_web","paths":["/img/logo.png"],"count":20}`),
		ex("Compare every strategy with one edge drained", `{"zone_id":"zone_sfo_web","paths":["/img/logo.png","/img/hero.jpg"],"count":40,"compare_all":true,"drained_node_ids":["node_5mz1p8r3"]}`)),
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
		ex("An account with every region it sees", `{"account_id":"cacct_aws1","regions":true}`)),
	"eridian_cloud_catalog": notes(relCloud,
		ex("Every region of an account", `{"account_id":"cacct_aws1"}`),
		ex("Cheapest arm64 sizes with at least 8 GiB in one region", `{"account_id":"cacct_aws1","region":"eu-central-1","list":"sizes","arch":"arm64","memory_min_gib":8,"limit":20}`),
		ex("GPU sizes under $2,000 a month", `{"account_id":"cacct_aws1","region":"us-east-1","list":"sizes","gpu":true,"price_max_usd":2000}`),
		ex("Debian 12 images", `{"account_id":"cacct_aws1","region":"eu-central-1","list":"images","family":"debian-12"}`),
		ex("Validate a specific image", `{"account_id":"cacct_aws1","region":"eu-central-1","image_ref":"ami-0abc1234def567890"}`)),
	"eridian_cloud_settings": notes(relCloud,
		ex("Show the cloud settings", `{}`),
		ex("Preview raising the high-cost threshold to $2,500", `{"high_cost_threshold_usd":2500,"expected_revision":1}`)),
	"eridian_cloud_account_settings": notes(relCloud,
		ex("Preview limiting an account to EU regions and t3/m7g sizes", `{"account_id":"cacct_aws1","allowed_regions":["eu-*"],"allowed_sizes":["t3.*","m7g.*"]}`),
		ex("Preview removing every limit", `{"account_id":"cacct_aws1","allowed_regions":[],"allowed_sizes":[]}`)),
	"eridian_origin_credentials": notes(relDelivery, ex("Stored origin credentials, edge file names and imports", `{}`)),
	"eridian_cloud_account_options": notes(relCloud,
		ex("Show an Azure account's server options", `{"account_id":"cacct_az1"}`),
		ex("Preview Standard SSD without public IPv4", `{"account_id":"cacct_az1","disk_sku":"StandardSSD_LRS","public_ip":false}`)),
	"eridian_cloud_account_action": notes(relCloud,
		ex("Re-check an account's access (preview)", `{"account_id":"cacct_aws1","action":"check"}`)),
	"eridian_cloud_provision": notes(relCloud,
		ex("Preview two edge servers (shows the monthly cost and the inbound firewall: tcp 7403 open to the internet)", `{"account_id":"cacct_aws1","region":"us-west-1","image":"debian-12","size":"t3.small","network":"default","disk_gib":40,"quantity":2,"roles":["edge"],"placement":{"site_id":"site_sfo"}}`)),
	"eridian_cloud_provisions":       notes(relCloud, ex("Provisions of one account", `{"account_id":"cacct_aws1"}`)),
	"eridian_cloud_provision_status": notes(relCloud, ex("One provision's progress and its recorded inbound firewall", `{"provision_id":"cprv_7x2m"}`)),
	"eridian_cloud_provision_action": notes(relCloud,
		ex("Preview cancelling a provision", `{"provision_id":"cprv_7x2m","action":"cancel"}`),
		ex("Preview removing the second server", `{"provision_id":"cprv_7x2m","action":"remove_server","server_index":2}`)),
}

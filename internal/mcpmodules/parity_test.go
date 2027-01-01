package mcpmodules_test

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpguide"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpserver"
)

// MCP parity: every controller API route (METHOD + path, as registered;
// discovery in routescan_test.go) is in exactly one of
//   - mcpRoutes:   an MCP tool covers it (the tool must be served);
//   - consoleOnly: deliberately not over MCP (human identity, secrets the
//     user types, the browser setup wizard, OAuth consent);
//   - public:      unauthenticated (must equal auth.publicRoutes);
//   - knownGaps:   TEMPORARY, no tool yet. Remove an entry when its tool
//     exists, and add the route to mcpRoutes.
// A table entry no route registers fails as stale. The settings checks
// (card ST4) follow: every settings catalog key has a document the
// eridian_settings_* tools edit, and no configuration-file key is
// file-only.

// mcpRoutes maps a route to the MCP tool covering it.
var mcpRoutes = map[string]string{
	// IP geolocation database of global zones (contract v44)
	// DNS domains and nameservers (contract v48, card D7: internal/mcpdns)
	"GET /api/v1/dns/domains":                          "eridian_dns_domains",
	"GET /api/v1/dns/domains/{id}":                     "eridian_dns_domains",
	"GET /api/v1/dns/domains/{id}/status":              "eridian_dns_domains",
	"POST /api/v1/dns/domains":                         "eridian_dns_domain_change",
	"PUT /api/v1/dns/domains/{id}":                     "eridian_dns_domain_change",
	"DELETE /api/v1/dns/domains/{id}":                  "eridian_dns_domain_change",
	"GET /api/v1/dns/domains/{id}/records":             "eridian_dns_records",
	"GET /api/v1/dns/domains/{id}/answers":             "eridian_dns_records", // action answers (card D6 follow-up)
	"POST /api/v1/dns/domains/{id}/changes/preview":    "eridian_dns_changes",
	"POST /api/v1/dns/domains/{id}/changes":            "eridian_dns_changes",
	"GET /api/v1/dns/domains/{id}/history":             "eridian_dns_history",
	"POST /api/v1/dns/domains/{id}/history/{seq}/undo": "eridian_dns_history",
	"POST /api/v1/dns/domains/{id}/import":             "eridian_dns_import",
	"GET /api/v1/dns/domains/{id}/zonefile":            "eridian_dns_zonefile",
	"GET /api/v1/dns/domains/{id}/delegation":          "eridian_dns_delegation",
	"POST /api/v1/dns/domains/{id}/delegation/check":   "eridian_dns_delegation_check",
	"POST /api/v1/dns/domains/{id}/move-check":         "eridian_dns_delegation_check", // action move_check
	"GET /api/v1/dns/nameservers":                      "eridian_dns_nameservers",
	"POST /api/v1/dns/nameservers/{node_id}/take-over": "eridian_dns_nameserver_change", // action take_over_records
	"GET /api/v1/geoip":                                "eridian_geoip",
	"POST /api/v1/geoip/refresh":                       "eridian_geoip_refresh",
	// managed zone DNS records (v41, 1.1.4 W1)
	"GET /api/v1/zones/{id}/dns":        "eridian_zone_dns",
	"POST /api/v1/zones/{id}/dns/sync":  "eridian_zone_dns_change",
	"POST /api/v1/zones/{id}/dns/adopt": "eridian_zone_dns_change",
	"GET /api/v1/telemetry/site-links":  "eridian_transfer_list", // sites: true
	// sites, groups, shares, invitations, rename, notifications, telemetry, delivery (1.1.4 W4)
	"GET /api/v1/sites":                          "eridian_sites",
	"GET /api/v1/sites/{id}":                     "eridian_sites",
	"POST /api/v1/sites":                         "eridian_site_change",
	"PUT /api/v1/sites/{id}":                     "eridian_site_change",
	"DELETE /api/v1/sites/{id}":                  "eridian_site_change",
	"GET /api/v1/groups":                         "eridian_groups",
	"GET /api/v1/groups/{id}":                    "eridian_groups",
	"POST /api/v1/groups":                        "eridian_group_change",
	"PUT /api/v1/groups/{id}":                    "eridian_group_change",
	"DELETE /api/v1/groups/{id}":                 "eridian_group_change",
	"POST /api/v1/shares":                        "eridian_share_change",
	"DELETE /api/v1/shares/{id}":                 "eridian_share_change",
	"POST /api/v1/shares/{id}/assignments":       "eridian_share_change",
	"GET /api/v1/shares/{id}/actions":            "eridian_share_actions",
	"GET /api/v1/shares/{id}/actions/{action}":   "eridian_share_actions",
	"POST /api/v1/shares/{id}/actions":           "eridian_share_action",
	"GET /api/v1/invitations":                    "eridian_invitations",
	"POST /api/v1/invitations":                   "eridian_invitation_change",
	"DELETE /api/v1/invitations/{id}":            "eridian_invitation_change",
	"PUT /api/v1/nodes/{id}/name":                "eridian_node_rename",
	"GET /api/v1/zones/{id}/files":               "eridian_zone_files",
	"POST /api/v1/services/{id}/drift/reconcile": "eridian_delivery_drift_reconcile",
	"GET /api/v1/services/{id}/purges":           "eridian_delivery_service",
	"GET /api/v1/telemetry/services":             "eridian_telemetry",
	"GET /api/v1/telemetry/shares":               "eridian_telemetry",
	"GET /api/v1/telemetry/events":               "eridian_telemetry",
	"GET /api/v1/notifications":                  "eridian_notifications",
	"POST /api/v1/notifications/read":            "eridian_notifications_mark_read",
	"POST /api/v1/ops/test-email":                "eridian_ops_test_email",
	// automation, fleet health, audit log (1.1.4 W5)
	"GET /api/v1/automation/rules":                   "eridian_automation_rules",
	"GET /api/v1/automation/rules/{id}":              "eridian_automation_rules",
	"POST /api/v1/automation/rules":                  "eridian_automation_rule_change",
	"PUT /api/v1/automation/rules/{id}":              "eridian_automation_rule_change",
	"DELETE /api/v1/automation/rules/{id}":           "eridian_automation_rule_change",
	"POST /api/v1/automation/rules/{id}/dry-run":     "eridian_automation_rules",
	"POST /api/v1/automation/dry-run":                "eridian_automation_rules",
	"GET /api/v1/automation/approvals":               "eridian_automation_approvals",
	"POST /api/v1/automation/approvals/{id}/approve": "eridian_automation_approval_change",
	"POST /api/v1/automation/approvals/{id}/reject":  "eridian_automation_approval_change",
	"GET /api/v1/node-health":                        "eridian_fleet_health",
	"GET /api/v1/nodes/{id}/actions":                 "eridian_node_actions",
	"POST /api/v1/config/retry-reachable":            "eridian_config_retry_reachable",
	"GET /api/v1/events":                             "eridian_events",
	// cluster runtime settings (internal/clustersettings)
	"GET /api/v1/settings/catalog":                  "eridian_settings_get",
	"GET /api/v1/settings/cluster":                  "eridian_settings_get",
	"POST /api/v1/settings/cluster/validate":        "eridian_settings_validate",
	"PUT /api/v1/settings/cluster":                  "eridian_settings_set",
	"POST /api/v1/settings/cluster/rollback":        "eridian_settings_rollback",
	"GET /api/v1/settings/file-credentials":         "eridian_credentials",
	"POST /api/v1/settings/file-credentials/import": "eridian_credential_change", // import_file
	// controller listen addresses (internal/listenctl, card ST5)
	"GET /api/v1/settings/listen":                 "eridian_listen",
	"POST /api/v1/settings/listen/validate":       "eridian_listen_change", // preview
	"POST /api/v1/settings/listen":                "eridian_listen_change",
	"POST /api/v1/settings/listen/confirm":        "eridian_listen_change",
	"POST /api/v1/settings/listen/revert":         "eridian_listen_change",
	"POST /api/v1/settings/listen/close-previous": "eridian_listen_change", // ST5 follow-up
	// node reachability (internal/reach, card PD1)
	"GET /api/v1/reach":                     "eridian_reach",
	"GET /api/v1/nodes/{id}/reach":          "eridian_reach",
	"GET /api/v1/groups/{id}/reach":         "eridian_reach",
	"PUT /api/v1/nodes/{id}/reach":          "eridian_reach_change",
	"DELETE /api/v1/nodes/{id}/reach":       "eridian_reach_change",
	"PUT /api/v1/groups/{id}/reach":         "eridian_reach_change",
	"DELETE /api/v1/groups/{id}/reach":      "eridian_reach_change",
	"GET /api/v1/reach/enrollments":         "eridian_reach_enrollments",
	"GET /api/v1/reach/enrollments/{id}":    "eridian_reach_enrollments",
	"POST /api/v1/reach/enrollments":        "eridian_reach_enrollment_change",
	"DELETE /api/v1/reach/enrollments/{id}": "eridian_reach_enrollment_change",
	// node settings (internal/agentsettings, cards 42b + ST3)
	"GET /api/v1/agent-settings":                       "eridian_settings_get",
	"GET /api/v1/groups/{id}/agent-settings":           "eridian_settings_get",
	"POST /api/v1/groups/{id}/agent-settings/validate": "eridian_settings_validate",
	"PUT /api/v1/groups/{id}/agent-settings":           "eridian_settings_set",
	"GET /api/v1/nodes/{id}/agent-settings":            "eridian_settings_get",
	"POST /api/v1/nodes/{id}/agent-settings/validate":  "eridian_settings_validate",
	"PUT /api/v1/nodes/{id}/agent-settings":            "eridian_settings_set",
	"GET /api/v1/settings/node":                        "eridian_settings_get",
	"POST /api/v1/settings/node/validate":              "eridian_settings_validate",
	"PUT /api/v1/settings/node":                        "eridian_settings_set",
	"GET /api/v1/settings/node/history":                "eridian_settings_history",
	"POST /api/v1/settings/node/rollback":              "eridian_settings_rollback",
	"GET /api/v1/groups/{id}/agent-settings/history":   "eridian_settings_history",
	"POST /api/v1/groups/{id}/agent-settings/rollback": "eridian_settings_rollback",
	"GET /api/v1/nodes/{id}/agent-settings/history":    "eridian_settings_history",
	"POST /api/v1/nodes/{id}/agent-settings/rollback":  "eridian_settings_rollback",
	// transport (internal/transport, card 36)
	"GET /api/v1/transport":           "eridian_settings_get",
	"POST /api/v1/transport/validate": "eridian_settings_validate",
	"PUT /api/v1/transport":           "eridian_settings_set",
	"POST /api/v1/transport/rollback": "eridian_settings_rollback",
	// ops settings (internal/ops, card 37)
	"GET /api/v1/ops/settings":           "eridian_settings_get",
	"PUT /api/v1/ops/settings":           "eridian_settings_set",
	"GET /api/v1/ops/settings/history":   "eridian_settings_history",
	"POST /api/v1/ops/settings/rollback": "eridian_settings_rollback",
	// link policies (internal/linkpolicy, card 42c)
	"GET /api/v1/link-policies":         "eridian_link_policies",
	"GET /api/v1/link-policies/{id}":    "eridian_link_policies",
	"POST /api/v1/link-policies":        "eridian_link_policy_change",
	"PUT /api/v1/link-policies/{id}":    "eridian_link_policy_change",
	"DELETE /api/v1/link-policies/{id}": "eridian_link_policy_change",
	// certificates (internal/certs, card 27)
	"GET /api/v1/certificates":                "eridian_certificates",
	"GET /api/v1/certificates/acme":           "eridian_certificates",
	"GET /api/v1/certificates/{id}":           "eridian_certificates",
	"POST /api/v1/certificates":               "eridian_certificate_change",
	"PUT /api/v1/certificates/{id}":           "eridian_certificate_change",
	"DELETE /api/v1/certificates/{id}":        "eridian_certificate_change",
	"POST /api/v1/certificates/{id}/renew":    "eridian_certificate_change",
	"POST /api/v1/certificates/{id}/rollback": "eridian_certificate_change",
	// ACME challenge readiness and DNS-01 providers (card PD5)
	"GET /api/v1/certificates/readiness":   "eridian_certificate_readiness",
	"POST /api/v1/certificates/readiness":  "eridian_certificate_readiness",
	"GET /api/v1/dns-provider-kinds":       "eridian_dns_providers",
	"GET /api/v1/dns-providers":            "eridian_dns_providers",
	"GET /api/v1/dns-providers/{id}":       "eridian_dns_providers",
	"POST /api/v1/dns-providers":           "eridian_dns_provider_change",
	"PUT /api/v1/dns-providers/{id}":       "eridian_dns_provider_change",
	"DELETE /api/v1/dns-providers/{id}":    "eridian_dns_provider_change",
	"POST /api/v1/dns-providers/{id}/test": "eridian_dns_provider_change",
	// remote enrollment (internal/enroll/remote, card 22)
	"GET /api/v1/remote-targets":                  "eridian_remote_enrollments",
	"POST /api/v1/remote-enrollments":             "eridian_remote_enrollment_change",
	"GET /api/v1/remote-enrollments":              "eridian_remote_enrollments",
	"GET /api/v1/remote-enrollments/{id}":         "eridian_remote_enrollments",
	"POST /api/v1/remote-enrollments/{id}/cancel": "eridian_remote_enrollment_change",
	"POST /api/v1/remote-enrollments/{id}/retry":  "eridian_remote_enrollment_change",
	// stored credentials (internal/secrets, v25)
	"GET /api/v1/credential-kinds":           "eridian_credentials",
	"GET /api/v1/credentials":                "eridian_credentials",
	"GET /api/v1/credentials/{id}":           "eridian_credentials",
	"POST /api/v1/credentials/test":          "eridian_credential_change", // test (secret_data)
	"POST /api/v1/credentials":               "eridian_credential_change", // create (secret_data)
	"POST /api/v1/credentials/{id}/rotate":   "eridian_credential_change", // rotate (secret_data)
	"DELETE /api/v1/credentials/{id}":        "eridian_credential_change",
	"GET /api/v1/credentials/{id}/options":   "eridian_cloud_account_options",
	"PATCH /api/v1/credentials/{id}/options": "eridian_cloud_account_options",
	// stored origin credentials (internal/origincreds, card ST3)
	"GET /api/v1/origin-credentials":         "eridian_credentials",
	"GET /api/v1/origin-credentials/stored":  "eridian_credentials",
	"POST /api/v1/origin-credentials/import": "eridian_credential_change", // import_origin
	// cloud (internal/cloud, cards 30 + CS6)
	"GET /api/v1/cloud-settings":                                     "eridian_cloud_accounts",
	"PUT /api/v1/cloud-settings":                                     "eridian_cloud_settings",
	"PUT /api/v1/cloud-accounts/{id}/settings":                       "eridian_cloud_account_settings",
	"GET /api/v1/cloud-providers":                                    "eridian_cloud_accounts",
	"GET /api/v1/cloud-accounts":                                     "eridian_cloud_accounts",
	"POST /api/v1/cloud-accounts":                                    "eridian_cloud_account_connect",
	"GET /api/v1/cloud-accounts/{id}":                                "eridian_cloud_account",
	"GET /api/v1/cloud-accounts/{id}/catalog":                        "eridian_cloud_account",
	"GET /api/v1/cloud-accounts/{id}/catalog/regions":                "eridian_cloud_account",
	"GET /api/v1/cloud-accounts/{id}/dependents":                     "eridian_cloud_account",
	"GET /api/v1/cloud-accounts/{id}/catalog/regions/{region}":       "eridian_cloud_catalog",
	"GET /api/v1/cloud-accounts/{id}/catalog/regions/{region}/image": "eridian_cloud_catalog",
	"DELETE /api/v1/cloud-accounts/{id}":                             "eridian_cloud_account_action",
	"POST /api/v1/cloud-accounts/{id}/check":                         "eridian_cloud_account_action",
	"POST /api/v1/cloud-accounts/{id}/disconnect":                    "eridian_cloud_account_action",
	"POST /api/v1/cloud-accounts/{id}/reconnect":                     "eridian_cloud_account_action",
	"POST /api/v1/cloud-provisions/estimate":                         "eridian_cloud_provision", // the preview
	"POST /api/v1/cloud-provisions":                                  "eridian_cloud_provision",
	"GET /api/v1/cloud-provisions":                                   "eridian_cloud_provisions",
	"GET /api/v1/cloud-provisions/{id}":                              "eridian_cloud_provision_status",
	"POST /api/v1/cloud-provisions/{id}/cancel":                      "eridian_cloud_provision_action",
	"POST /api/v1/cloud-provisions/{id}/retry":                       "eridian_cloud_provision_action",
	"POST /api/v1/cloud-provisions/{id}/servers/{index}/remove":      "eridian_cloud_provision_action",
	// identity
	"GET /api/v1/credential": "eridian_identity",
	// the team, read-only (internal/auth/team_http.go); writes stay with a
	// signed-in owner (consoleOnly)
	"GET /api/v1/users":                  "eridian_team",
	"GET /api/v1/users/{id}":             "eridian_team",
	"GET /api/v1/users/{id}/permissions": "eridian_team",
	"GET /api/v1/team/invitations":       "eridian_team",
	// servers (internal/enroll, control, fleet, shares, publish, telemetry)
	"GET /api/v1/fleet":                            "eridian_fleet_list",
	"GET /api/v1/nodes":                            "eridian_fleet_list", // same nodes, richer rows via /api/v1/fleet
	"GET /api/v1/nodes/{id}":                       "eridian_node_get",
	"GET /api/v1/nodes/{id}/health":                "eridian_node_get",
	"GET /api/v1/nodes/{id}/shares":                "eridian_node_get",
	"GET /api/v1/nodes/{id}/services":              "eridian_node_get",
	"GET /api/v1/nodes/{id}/catchup":               "eridian_node_catchup",
	"GET /api/v1/nodes/{id}/telemetry":             "eridian_telemetry",
	"POST /api/v1/fleet/actions":                   "eridian_fleet_action",
	"POST /api/v1/nodes/{id}/approve":              "eridian_fleet_action",
	"POST /api/v1/nodes/{id}/revoke":               "eridian_fleet_action",
	"POST /api/v1/nodes/{id}/assignment":           "eridian_fleet_action", // set_site, add_group, remove_group
	"POST /api/v1/nodes/{id}/delivery":             "eridian_fleet_action", // release, hold, drain
	"POST /api/v1/nodes/{id}/maintenance":          "eridian_fleet_action",
	"POST /api/v1/nodes/{id}/decommission":         "eridian_fleet_action",
	"GET /api/v1/telemetry":                        "eridian_telemetry",
	"GET /api/v1/telemetry/links":                  "eridian_transfer_list",
	"GET /api/v1/telemetry/links/{from}/{to}":      "eridian_telemetry",
	"GET /api/v1/telemetry/site-links/{from}/{to}": "eridian_telemetry",
	// shares (internal/shares)
	"GET /api/v1/shares":                            "eridian_share_list",
	"GET /api/v1/shares/{id}":                       "eridian_share_get",
	"GET /api/v1/shares/{id}/members":               "eridian_share_get",
	"PUT /api/v1/shares/{id}":                       "eridian_share_update",
	"GET /api/v1/shares/{id}/placement":             "eridian_share_placement",
	"POST /api/v1/shares/{id}/placement/plan":       "eridian_share_placement",
	"POST /api/v1/shares/{id}/placement/whatif":     "eridian_share_placement_whatif",
	"POST /api/v1/shares/{id}/pause":                "eridian_share_pause",
	"POST /api/v1/shares/{id}/members/{node}/pause": "eridian_share_pause",
	"GET /api/v1/shares/{id}/members/{node}":        "eridian_share_member",
	"PUT /api/v1/shares/{id}/members/{node}":        "eridian_share_member",
	"DELETE /api/v1/shares/{id}/members/{node}":     "eridian_share_member",
	"GET /api/v1/shares/{id}/files":                 "eridian_share_files",
	"GET /api/v1/shares/{id}/conflicts":             "eridian_share_conflicts",
	"GET /api/v1/shares/{id}/versions":              "eridian_share_conflicts",
	"GET /api/v1/shares/{id}/catchup":               "eridian_share_catchup",
	// contract v45: MCP uploads small files (base64, 8 MiB); the route
	// takes up to shares.upload_max_bytes.
	"PUT /api/v1/shares/{id}/files/{path...}": "eridian_share_file_upload",
	// contract v46: MCP reads files up to 1 MiB; the route streams any size.
	"GET /api/v1/shares/{id}/file-list":          "eridian_share_file_list",
	"GET /api/v1/shares/{id}/files/{path...}":    "eridian_share_file_read",
	"DELETE /api/v1/shares/{id}/files/{path...}": "eridian_share_file_delete",
	// delivery (internal/publish, routing, tenancy)
	"GET /api/v1/services":                        "eridian_delivery_services",
	"GET /api/v1/services/{id}":                   "eridian_delivery_service",
	"GET /api/v1/services/{id}/targets":           "eridian_delivery_service",
	"GET /api/v1/services/{id}/rollout":           "eridian_delivery_service",
	"GET /api/v1/services/{id}/drift":             "eridian_delivery_service",
	"POST /api/v1/services":                       "eridian_delivery_publish", // MCP creates services through a draft and its rollout
	"PUT /api/v1/services/{id}":                   "eridian_delivery_publish", // MCP changes services through a draft and its rollout
	"DELETE /api/v1/services/{id}":                "eridian_delivery_unpublish",
	"POST /api/v1/services/{id}/rollout/{action}": "eridian_delivery_rollout_action",
	"POST /api/v1/services/{id}/purges":           "eridian_delivery_purge",
	"GET /api/v1/drafts":                          "eridian_delivery_drafts",
	"GET /api/v1/drafts/{id}":                     "eridian_delivery_draft_preview",
	"GET /api/v1/drafts/{id}/preview":             "eridian_delivery_draft_preview",
	"POST /api/v1/drafts":                         "eridian_delivery_draft_save",
	"PUT /api/v1/drafts/{id}":                     "eridian_delivery_draft_save",
	"DELETE /api/v1/drafts/{id}":                  "eridian_delivery_draft_delete",
	"POST /api/v1/drafts/{id}/rollout":            "eridian_delivery_publish",
	"POST /api/v1/drafts/{id}/rollout/preview":    "eridian_delivery_rollout_preview",
	"GET /api/v1/zones":                           "eridian_zones",
	"GET /api/v1/zones/{id}":                      "eridian_zone",
	"POST /api/v1/zones":                          "eridian_zone_save",
	"PUT /api/v1/zones/{id}":                      "eridian_zone_save",
	"DELETE /api/v1/zones/{id}":                   "eridian_zone_delete",
	"POST /api/v1/zones/{id}/test":                "eridian_zone_test",
	"POST /api/v1/zones/{id}/route-preview":       "eridian_zone_route_preview",
	"GET /api/v1/customers":                       "eridian_customers",
	"GET /api/v1/customers/{id}":                  "eridian_customer",
	"GET /api/v1/customers/{id}/usage":            "eridian_customer",
	"POST /api/v1/customers":                      "eridian_customer_create",
	"PUT /api/v1/customers/{id}":                  "eridian_customer_update",
	"POST /api/v1/customers/{id}/suspension":      "eridian_customer_suspension",
	"DELETE /api/v1/customers/{id}":               "eridian_customer_delete",
	// edge features (contract v47)
	"POST /api/v1/services/{id}/signed-links":      "eridian_delivery_signed_link",
	"POST /api/v1/services/{id}/edge-check":        "eridian_delivery_edge_check",
	"GET /api/v1/services/{id}/access-log":         "eridian_delivery_access_log",
	"GET /api/v1/services/{id}/access-log/content": "eridian_delivery_access_log", // the newest 200 lines; the route also gives whole files
	// site delivery (contract v51): managed DNS of a site service's domains
	"GET /api/v1/services/{id}/dns":        "eridian_delivery_site_dns",
	"POST /api/v1/services/{id}/dns/adopt": "eridian_delivery_site_dns_change",
	// ops (internal/ops)
	"GET /api/v1/alerts":                   "eridian_alert_list",
	"GET /api/v1/alerts/{id}":              "eridian_alert_get",
	"POST /api/v1/alerts/{id}/acknowledge": "eridian_alert_acknowledge",
	"GET /api/v1/jobs":                     "eridian_job_list",
	"GET /api/v1/jobs/{id}":                "eridian_job_get",
	"POST /api/v1/jobs/{id}/cancel":        "eridian_job_control",
	"POST /api/v1/jobs/{id}/retry":         "eridian_job_control",
}

// consoleOnly: routes deliberately not offered over MCP, with the reason.
var consoleOnly = map[string]string{
	// Browser session and the signed-in user (human identity).
	"GET /api/v1/session":                         "browser session state",
	"DELETE /api/v1/session":                      "browser sign-out",
	"GET /api/v1/me":                              "signed-in user (human identity)",
	"GET /api/v1/me/activity":                     "signed-in user's own activity",
	"GET /api/v1/me/permissions":                  "signed-in user's own permissions",
	"PUT /api/v1/me/profile":                      "own profile (human identity)",
	"PUT /api/v1/me/password":                     "own password (secret)",
	"GET /api/v1/me/sessions":                     "own browser sessions",
	"DELETE /api/v1/me/sessions":                  "own browser sessions",
	"DELETE /api/v1/me/sessions/{id}":             "own browser sessions",
	"GET /api/v1/me/alert-preferences":            "own email preferences (human identity)",
	"PUT /api/v1/me/alert-preferences":            "own email preferences (human identity)",
	"GET /api/v1/me/mfa":                          "MFA enrollment (secret)",
	"POST /api/v1/me/mfa/setup":                   "MFA enrollment (secret)",
	"POST /api/v1/me/mfa/enable":                  "MFA enrollment (secret)",
	"POST /api/v1/me/mfa/disable":                 "MFA enrollment (secret)",
	"POST /api/v1/me/mfa/recovery-codes":          "MFA recovery codes (secret)",
	"GET /api/v1/me/api-credentials":              "API credentials are minted by a human, never by an agent",
	"POST /api/v1/me/api-credentials":             "API credentials are minted by a human, never by an agent (secret)",
	"POST /api/v1/me/api-credentials/{id}/rotate": "API credential secret",
	"DELETE /api/v1/me/api-credentials/{id}":      "API credentials are managed by a human",
	"GET /api/v1/me/mcp-grants":                   "OAuth grants an MCP client holds: the human manages them",
	"DELETE /api/v1/me/mcp-grants/{id}":           "OAuth grants an MCP client holds: the human manages them",
	// Team: users, invitations, their MFA and credentials (human identity).
	"PUT /api/v1/users/{id}":          "team members (human identity)",
	"DELETE /api/v1/users/{id}":       "team members (human identity)",
	"GET /api/v1/users/{id}/activity": "team member activity (human identity)",

	"POST /api/v1/users/{id}/permissions/preview":     "team member permissions (human identity)",
	"GET /api/v1/users/{id}/sessions":                 "team member sessions (human identity)",
	"DELETE /api/v1/users/{id}/sessions":              "team member sessions (human identity)",
	"DELETE /api/v1/users/{id}/mfa":                   "team member MFA reset (human identity)",
	"GET /api/v1/users/{id}/api-credentials":          "team member API credentials",
	"DELETE /api/v1/users/{id}/api-credentials/{cid}": "team member API credentials",

	"POST /api/v1/team/invitations":         "team invitations carry a secret token for a person",
	"POST /api/v1/team/invitations/preview": "team invitations (human identity)",
	"DELETE /api/v1/team/invitations/{id}":  "team invitations (human identity)",
	// Setup wizard (internal/setup): first-run flow in the browser.
	"GET /api/v1/setup/wizard":    "browser setup wizard",
	"PUT /api/v1/setup/cluster":   "browser setup wizard",
	"POST /api/v1/setup/join":     "browser setup wizard",
	"POST /api/v1/setup/share":    "browser setup wizard",
	"POST /api/v1/setup/complete": "browser setup wizard",
	// OAuth consent for remote MCP clients (internal/mcpremote/consent.go).
	"GET /api/v1/oauth/mcp-status":           "consent page: the human approves the MCP client",
	"POST /api/v1/oauth/authorization":       "consent page: the human approves the MCP client",
	"POST /api/v1/oauth/authorization/check": "consent page: the human approves the MCP client",
}

// public: unauthenticated routes (internal/auth/http.go publicRoutes).
var public = map[string]string{
	"GET /api/v1/version":                  "version probe (eridian_status reads it anonymously)",
	"HEAD /api/v1/version":                 "version probe",
	"GET /api/v1/setup":                    "setup status before an owner exists",
	"HEAD /api/v1/setup":                   "setup status before an owner exists",
	"POST /api/v1/setup/owner":             "first owner, with the bootstrap token",
	"POST /api/v1/session":                 "browser sign-in",
	"POST /api/v1/team/invitations/lookup": "invitee opens the invitation link",
	"POST /api/v1/team/invitations/accept": "invitee accepts the invitation",
}

// knownGaps: routes with no MCP tool yet. Keep it empty: a new route needs
// a tool (mcpRoutes) or a reason not to have one (consoleOnly, public).
// untilS3: routes of contract v51 that package S3 registers. The MCP tool
// exists already (S4); until S3 is merged the entries are not stale. Remove
// this set once both are on one branch.
var untilS3 = map[string]bool{"GET /api/v1/services/{id}/dns": true, "POST /api/v1/services/{id}/dns/adopt": true}
var knownGaps = map[string]string{}

func servedTools() map[string]mcpserver.ToolDoc {
	out := map[string]mcpserver.ToolDoc{}
	for _, d := range mcpserver.NewRegistry(mcpmodules.All()...).ToolDocs() {
		out[d.Name] = d
	}
	return out
}

// TestRouteParity: every controller API route is in exactly one table,
// every table entry is registered and every mapped tool is served.
func TestRouteParity(t *testing.T) {
	tools := servedTools()
	found := registeredRoutes(t)
	if len(found) < 200 {
		t.Fatalf("found only %d API routes: is the source scan broken?", len(found))
	}
	tables := []struct {
		name string
		m    map[string]string
	}{{"mcpRoutes", mcpRoutes}, {"consoleOnly", consoleOnly}, {"public", public}, {"knownGaps", knownGaps}}
	in := map[string][]string{}
	for _, tb := range tables {
		for r, v := range tb.m {
			in[r] = append(in[r], tb.name)
			if _, ok := found[r]; !ok && !untilS3[r] {
				t.Errorf("%s lists %s, which no route registers (stale entry)", tb.name, r)
			}
			if !routeLit.MatchString(r) {
				t.Errorf("%s key %q is not \"METHOD /api/v1/...\"", tb.name, r)
			}
			if tb.name == "mcpRoutes" {
				if tools[v].Name == "" {
					t.Errorf("%s maps to %s, which no transport serves", r, v)
				}
			} else if len(v) < 10 {
				t.Errorf("%s %s: give a reason", tb.name, r)
			}
		}
	}
	var missing []string
	for r, file := range found {
		switch n := len(in[r]); {
		case n == 0:
			missing = append(missing, r+" ("+file+")")
		case n > 1:
			t.Errorf("%s is in %s: keep it in exactly one table", r, strings.Join(in[r], " and "))
		}
	}
	sort.Strings(missing)
	for _, m := range missing {
		t.Errorf("API route %s is in no table: add an MCP tool and map it in mcpRoutes (or, with a reason, consoleOnly/public) "+
			"in internal/mcpmodules/parity_test.go", m)
	}
	// public must be exactly what the auth layer lets through anonymously.
	pub := authPublicRoutes(t)
	for r := range pub {
		if _, ok := public[r]; !ok {
			t.Errorf("auth.publicRoutes has %s; list it in public", r)
		}
	}
	for r := range public {
		if !pub[r] {
			t.Errorf("public lists %s, which auth.publicRoutes does not let through anonymously", r)
		}
	}
	t.Logf("%d routes: %d MCP, %d console-only, %d public, %d known gaps", len(found), len(mcpRoutes), len(consoleOnly), len(public),
		len(knownGaps))
}

// TestSettingsKeyParity: every settings catalog key is editable through
// eridian_settings_set, and the tool's documents cover every typed
// settings document.
func TestSettingsKeyParity(t *testing.T) {
	tools := servedTools()
	for _, name := range []string{"eridian_settings_get", "eridian_settings_validate", "eridian_settings_set",
		"eridian_settings_history", "eridian_settings_rollback"} {
		if tools[name].Name == "" {
			t.Fatalf("%s is not served", name)
		}
	}
	reg := mcpserver.NewRegistry(mcpmodules.All()...)
	accepts := func(doc string, values map[string]any) bool {
		b, _ := json.Marshal(map[string]any{"document": doc, "values": values})
		return reg.ValidateArguments("eridian_settings_set", b) == nil
	}
	for _, doc := range mcpfleet.SettingsDocuments {
		if !accepts(doc, map[string]any{"k": 1}) {
			t.Errorf("eridian_settings_set does not accept document %s", doc)
		}
	}
	nodeKeys := apiv1.KeyIndex(apiv1.NodeSettingKeys())
	for _, k := range apiv1.ClusterSettingKeys() {
		if k.Scope != "" && k.Scope != apiv1.SettingsScopeCluster {
			if _, ok := nodeKeys[k.Key]; !ok {
				t.Errorf("cluster catalog key %s has scope %s, which no settings document holds", k.Key, k.Scope)
			}
		}
	}
	if len(nodeKeys) == 0 {
		t.Error("no node settings keys: node_defaults/group/server documents are empty")
	}
	// Guide: every cluster-scope key documented (node keys: mcpguide
	// coverage tests).
	guideKeys := map[string]mcpguide.ConfigKey{}
	for _, k := range mcpguide.Default().ConfigKeys("") {
		guideKeys[k.Key] = k
	}
	for _, k := range apiv1.ClusterSettingKeys() {
		if _, node := nodeKeys[k.Key]; node {
			continue
		}
		if _, ok := guideKeys["settings."+k.Key]; !ok {
			t.Errorf("cluster settings key %s has no guide entry settings.%s (internal/mcpguide)", k.Key, k.Key)
		}
	}
}

// bootstrapKeys may stay in the configuration file: the process needs
// them before it can reach the controller or open its store, or they are
// per-host identity/paths (see the "No file-only configuration" rule).
var bootstrapKeys = map[string]string{
	"schema": "format id", "roles": "which roles this process runs", "data_dir": "where the store lives",
	"controller_url": "how a node reaches the controller", "log": "object", "controller": "object",
	// Card ST5: controller.listen, controller.public_url and
	// controller.node_listen are first-run seeds managed by
	// eridian_listen_change (fileManaged); node listeners are node settings
	// listen.* seeded from agent.listen, edge.listen, ... (FileKey).
	// Preinstalled agents waiting for remote enrollment have no controller
	// connection yet.
	"accept_enrollment.listen": "pre-enrollment listener", "accept_enrollment.controller_ca": "controller CA a pre-enrollment trusts",
	// Card PD1: the node control listener must exist before the controller
	// can reach the node; its reach mode and addresses are API-managed
	// (eridian_reach_change).
	"control_listener.listen": "node control listener the controller dials", "control_listener.controller_ca": "controller CA a not yet enrolled node trusts",
	// Cards PD4/PD2: retired; still parsed so old files load, then ignored.
	"controller.remote_enroll.callback_url": "retired, ignored",
	"controller.cloud.callback_url":         "retired, ignored",
}

// TestNoFileOnlySettings: every configuration-file key is bootstrap, the
// seed of a settings key (imported once, then API-managed) or managed by
// an API with an MCP tool.
func TestNoFileOnlySettings(t *testing.T) {
	seeds := map[string]string{}
	for _, k := range append(apiv1.ClusterSettingKeys(), apiv1.NodeSettingKeys()...) {
		if k.FileKey != "" {
			seeds[k.FileKey] = k.Key
		}
	}
	covered := func(key string) bool {
		if _, ok := bootstrapKeys[key]; ok {
			return true
		}
		if _, ok := fileManaged[key]; ok {
			return true
		}
		for fk := range seeds {
			if key == fk || strings.HasPrefix(key, fk+".") || strings.HasPrefix(key, fk+"[]") {
				return true
			}
		}
		// An object is covered when all its children are.
		return false
	}
	tools := servedTools()
	for key, why := range fileManaged {
		tool := why
		if i := strings.Index(why, " "); i > 0 {
			tool = why[:i]
		}
		if strings.HasPrefix(tool, "eridian_") && tools[tool].Name == "" {
			t.Errorf("fileManaged %s names %s, which no transport serves", key, tool)
		}
	}
	var fileOnly []string
	keys := mcpguide.Default().ConfigKeys(mcpguide.ScopeFile)
	children := map[string]bool{}
	for _, k := range keys {
		if i := strings.LastIndexAny(strings.TrimSuffix(k.Key, "[]"), ".["); i > 0 {
			children[k.Key[:i]] = true
		}
	}
	for _, k := range keys {
		if k.Type == "object" && children[k.Key] {
			continue // judged by its children
		}
		if !covered(k.Key) {
			fileOnly = append(fileOnly, k.Key)
		}
	}
	sort.Strings(fileOnly)
	for _, k := range fileOnly {
		t.Errorf("configuration key %s is file-only: make it a settings key (FileKey seed), manage it through an API with an MCP tool, "+
			"or (true bootstrap only) list it in bootstrapKeys", k)
	}
	if slices.Contains(fileOnly, "") {
		t.Error("empty key")
	}
}

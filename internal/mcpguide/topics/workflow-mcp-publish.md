---
id: workflow-mcp-publish
title: "Publish a site end to end over MCP"
category: workflow
summary: The full tool sequence from an empty cluster to a tested HTTPS URL: invitation, approval, release, share, files, certificate, draft, publish, zone, DNS and test.
keywords: publish over mcp, end to end, agent workflow, tutorial, walkthrough, tool order, invitation, approve, release, draft, publish, zone, dns, certificate, test, first site
related: workflow-enroll-node, share-files, publishing, zones-routing, certificates, troubleshoot-delivery, troubleshoot-routing, mcp-stdio-setup
sources: internal/mcpfleet/invitations.go, internal/mcpfleet/fleet_action.go, internal/mcpfleet/share_change.go, internal/mcpfleet/acme.go, internal/mcpdelivery/services.go, internal/mcpdelivery/zones.go, internal/mcpdelivery/confirm.go, docs/operator-guide.md
---
## Before you start

- `eridian_status` and `eridian_identity`: is the controller reachable, and what
  may you do? This workflow needs `cluster.read`, `cluster.edit`,
  `service.read` and `service.edit`. Storing a DNS secret (step 6) also needs
  `credentials.secret_write`.
- **Confirming changes.** The first call is a preview. Call again with the same
  arguments and the code it returned. Every tool accepts both spellings:
  `confirm`, or `mode: "apply"` with `confirmation`. Codes work once and for 10
  minutes. Show the preview to the user and wait for a yes.
- Ask the user for: the public hostname, the servers, and who manages DNS.

## Steps

1. **Add a server.** `eridian_invitation_change` (`action: "create"`, `label`).
   The token is shown once. Give it to the user, who installs Eridian on the
   server with `controller_url` set and runs `eridian enroll --token-file FILE`
   (`workflow-enroll-node`). If the server cannot reach the controller, use
   `reachability` instead. For a new cloud server, use
   `eridian_cloud_provision` (it costs money; connect an account first with
   `eridian_cloud_account_connect`).
2. **Approve it.** `eridian_enrollment_status` lists waiting servers. Ask the
   user to compare the fingerprint with `eridian node status` on the server.
   Then `eridian_fleet_action` with `action: "approve"`, the node ID and that
   fingerprint. Never approve with a fingerprint you only read from Eridian.
3. **Put it in a site.** `eridian_sites`, or `eridian_site_change` to create
   one. Then `eridian_fleet_action` with `action: "set_site"`.
4. **Release it.** `eridian_fleet_action` with `action: "release"`. An approved
   server copies files but serves nobody until it is released.
5. **Create a share and add files.** `eridian_share_change` with
   `action: "create"`, then with `action: "assign"` and
   `assign: [{node_id, role: "read_write", path: "/srv/eridian/web"}]`.
   Check `eridian_share_get`: the member must be `active`. Add files with
   `eridian_share_file_upload`; `eridian_share_file_list` shows what is there
   (`share-files`).
6. **Get a certificate.** ACME must be on: `eridian_certificates` shows it;
   set `acme.directory_url` and `acme.accept_terms` with `eridian_settings_set`
   after the user accepts the CA's terms. Prefer **DNS-01**: it needs no open
   port, and one wildcard covers all edge names. HTTP-01 also works for a zone
   hostname when its servers have both the lookup and edge roles and public port
   80 reaches them (`certificates`).
   - Store the DNS provider's secret: `eridian_credential_change`, kind
     `dns.<kind>`. Add the provider: `eridian_dns_provider_change`.
   - Check: `eridian_certificate_readiness`. Order:
     `eridian_certificate_change` with `action: "create"`.
   - Cover the public hostname **and** the edge names, for example
     `www.example.com` and `*.edge.example.com`.
   - Wait until `eridian_certificates` says `active`.
   - No DNS provider? Import a certificate with `eridian_certificate_change`,
     or ask the user to do it in the console.
7. **Draft the service.** `eridian_delivery_draft_save` with `name`, `domains`,
   `path_prefix: "/"`, `listeners: ["http", "https"]`, `share_id`, `site_ids`,
   `index_document` and `tls: {certificate_id}`. It returns problems and
   warnings; fix the problems with the `draft_id`.
8. **Publish.** `eridian_delivery_publish` with the `draft_id`: preview, ask,
   confirm. Then `eridian_delivery_service` until every target is serving.
9. **Create the zone.** `eridian_zone_save` with `service_id`, `site_id`,
   `hostname` (the public name), `edge_domain` and `lookup_node_ids`. For the
   nearest of several sites, see `global-zones`. One server can be both lookup
   and edge: ports 80 and 443 then work for the zone hostname and the edge name.
10. **DNS.** With `dns: {provider_id}` on the zone, Eridian writes the
    records; check `eridian_zone_dns` until they are `in_sync`. Without it, tell
    the user which A/AAAA records to create: the zone hostname to the lookups,
    and `<server name>.<edge_domain>` to each edge.
11. **Test.** `eridian_zone_files` finds a real path. `eridian_zone_test` with
    that `path` must return `served`. Then ask the user to open the URL.

## If a step fails

- Server not listed: `troubleshoot-enrollment`.
- Certificate not active: `troubleshoot-certificates`.
- Edge answers 404, 421 or 503: `troubleshoot-delivery`.
- Lookup answers 404 or 503: `troubleshoot-routing`.
- Undo: `eridian_delivery_rollout_action` with `action: "rollback"`, or
  `eridian_delivery_unpublish`.

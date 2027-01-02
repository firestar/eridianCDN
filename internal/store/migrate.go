package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"time"

	apiv1 "eridian/api/v1"
)

// migration is one forward-only schema step. Versions are contiguous from 1.
// Never edit or reorder an applied migration: append a new one.
type migration struct {
	version int
	name    string
	sql     string
}

func (m migration) checksum() string {
	h := sha256.Sum256([]byte(m.sql))
	return hex.EncodeToString(h[:])
}

// migrations is the built-in schema history.
var migrations = []migration{
	{1, "initial", schemaV1},
	{2, "auth", schemaV2Auth},
	{3, "enroll", schemaV3Enroll},
	{4, "control", schemaV4Control},
	{5, "tenancy", schemaV5Tenancy},
	{6, "team", schemaV6Team},
	{7, "ops", schemaV7Ops},
	{8, "ops_peer_actions", schemaV8OpsPeer},
	{9, "control_peer_sets", schemaV9PeerSets},
	{10, "api_credentials", schemaV10APICredentials},
	{11, "mcp_oauth", schemaV11MCPOAuth},
	{12, "control_origin_imports", schemaV12OriginImports},
	{13, "dns_managed_records", schemaV13DNSManagedRecords},
	{14, "control_node_edge", schemaV14NodeEdge},
	{15, "dns_hosted", schemaV15DNS},
	{16, "dns_nameserver_names", schemaV16NameserverNames},
	{17, "dns_nameserver_adopted", schemaV17NameserverAdopted},
	{18, "dns_nameserver_pending", schemaV18NameserverPending},
	{19, "site_delivery", schemaV19SiteDelivery},
	{20, "site_dns_records", schemaV20SiteDNSRecords},
}

// schemaV20SiteDNSRecords (contract v51 section 5.2, package S3) lets a
// hosted domain hold the address sets of site service domains (owner
// service, owner_ref the service ID; DNS providers of kind eridian):
// dns_records.owner accepts 'service'. SQLite cannot change a CHECK, so
// the table is rebuilt with the same columns, key and index.
const schemaV20SiteDNSRecords = `
CREATE TABLE dns_records_v20 (
	domain_id     TEXT    NOT NULL,
	name          TEXT    NOT NULL,
	type          TEXT    NOT NULL,
	ttl           INTEGER NOT NULL DEFAULT 0 CHECK (ttl >= 0),
	record_values TEXT    NOT NULL DEFAULT '[]',
	owner         TEXT    NOT NULL DEFAULT 'user' CHECK (owner IN ('user', 'zone', 'acme', 'service')),
	owner_ref     TEXT    NOT NULL DEFAULT '',
	version       TEXT    NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (domain_id, name, type)
) WITHOUT ROWID;
INSERT INTO dns_records_v20 (domain_id, name, type, ttl, record_values, owner, owner_ref, version, updated_at)
	SELECT domain_id, name, type, ttl, record_values, owner, owner_ref, version, updated_at FROM dns_records;
DROP TABLE dns_records;
ALTER TABLE dns_records_v20 RENAME TO dns_records;
CREATE INDEX dns_records_owner ON dns_records (owner, owner_ref);
`

// schemaV19SiteDelivery (contract v51, docs/site-mode-contract.md section
// 5.2) lets dns_managed_records hold the address records of site service
// domains next to those of zones: owner_kind is "zone" (zone_id is a zone,
// zone_...) or "service" (zone_id is a service, svc_...). It also keeps
// controllers before v51 away from this database (store.migrate refuses a
// newer schema): they do not know delivery mode site and would deliver a
// site service to edges as files.
const schemaV19SiteDelivery = `
ALTER TABLE dns_managed_records ADD COLUMN owner_kind TEXT NOT NULL DEFAULT 'zone';
`

// schemaV18NameserverPending adds the write under way of a nameserver
// name's set at a DNS provider: pending_values is a JSON array of the
// addresses, stored before the provider is asked and emptied with the
// outcome. A controller that stops in between finds its own record by it
// and does not take it for one that was there before (adopted).
const schemaV18NameserverPending = `
ALTER TABLE dns_nameserver_records ADD COLUMN pending_values TEXT NOT NULL DEFAULT '[]';
`

// schemaV17NameserverAdopted remembers which address sets of nameserver
// names existed before Eridian and were adopted because they already had the
// wanted values. They are not Eridian's to delete: when the name is not
// needed any more they stay and only the ownership goes.
//   - dns_nameserver_records.adopted: such a set at a DNS provider.
//   - dns_nameserver_adopted: such a set of a hosted domain. The derived
//     set takes its place while the name is needed, then record (the JSON
//     apiv1.DNSRecordSet with the values last published) is stored again.
//     name is relative.
const schemaV17NameserverAdopted = `
ALTER TABLE dns_nameserver_records ADD COLUMN adopted INTEGER NOT NULL DEFAULT 0;

CREATE TABLE dns_nameserver_adopted (
	domain_id  TEXT    NOT NULL,
	name       TEXT    NOT NULL,
	type       TEXT    NOT NULL CHECK (type IN ('A', 'AAAA')),
	record     TEXT    NOT NULL,
	adopted_at INTEGER NOT NULL,
	PRIMARY KEY (domain_id, name, type)
) WITHOUT ROWID;
`

// schemaV16NameserverNames holds the automatic nameserver names (contract
// v50, docs/dns-contract.md "Automatic nameserver names"):
//   - dns_nameserver_numbers: the number N of each server named ns<N> in
//     the domain of setting dns.nameserver_domain. A number never moves
//     between servers by itself.
//   - dns_nameserver_records: the A/AAAA sets the controller keeps for
//     those names at DNS providers. managed = 1: Eridian wrote or adopted
//     the set (owner nameserver, node_id the server); only those are ever
//     changed or deleted. record_values is what it last wrote. A row with
//     managed = 0 only carries the last state (clash, error). name is
//     absolute. Names in hosted domains are derived, not stored.
const schemaV16NameserverNames = `
CREATE TABLE dns_nameserver_numbers (
	node_id     TEXT    PRIMARY KEY,
	number      INTEGER NOT NULL UNIQUE CHECK (number >= 1),
	assigned_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE dns_nameserver_records (
	provider_id   TEXT    NOT NULL,
	domain_id     TEXT    NOT NULL,
	domain        TEXT    NOT NULL,
	name          TEXT    NOT NULL,
	type          TEXT    NOT NULL CHECK (type IN ('A', 'AAAA')),
	node_id       TEXT    NOT NULL,
	record_values TEXT    NOT NULL DEFAULT '[]',
	managed       INTEGER NOT NULL DEFAULT 0,
	state         TEXT    NOT NULL DEFAULT '',
	reason        TEXT    NOT NULL DEFAULT '',
	found         TEXT    NOT NULL DEFAULT '[]',
	created_at    INTEGER NOT NULL,
	changed_at    INTEGER NOT NULL DEFAULT 0,
	checked_at    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (provider_id, name, type)
) WITHOUT ROWID;
`

// schemaV15DNS holds the DNS editor and nameservers (contract v48,
// docs/dns-contract.md section 9). Domains themselves are revisioned
// resources (kind dns_domain, ID dnsd_...) in resources; this migration
// adds what they need beside that:
//   - resources_dns_domain_name: one live domain per name.
//   - dns_records: the record sets of hosted domains (backend eridian;
//     provider domains keep theirs at the provider). name is relative
//     ("@" for the apex), record_values a JSON array of canonical values,
//     owner user|zone|acme with owner_ref the zone or certificate, version
//     apiv1.HostedVersion of the set. The apex SOA and NS are derived,
//     never stored.
//   - dns_history: one row per change of a hosted domain (seq from 1 per
//     domain); items is the JSON []apiv1.DNSChangeItem with before and
//     after.
//   - dns_zone_content: the current apiv1.NameserverZone bytes per hosted
//     domain, so its digest stays the same until the content changes;
//     nameservers fetch exactly these bytes.
//   - dns_node_reports: each server's last nameserver report (features
//     JSON array, report the apiv1.NameserverReport JSON), so a restarted
//     controller never takes a server without the nameserver for one
//     that has it.
//   - dns_delegation_checks: the last delegation check per domain
//     (result the apiv1.DNSDelegationCheck JSON).
//
// Like migration 14, it also keeps builds before v48 from opening the
// database (newer schema), so a downgrade cannot drop hosted domains.
const schemaV15DNS = `
CREATE UNIQUE INDEX resources_dns_domain_name ON resources (json_extract(data, '$.name'))
	WHERE kind = 'dns_domain' AND deleted = 0;

CREATE TABLE dns_records (
	domain_id     TEXT    NOT NULL,
	name          TEXT    NOT NULL,
	type          TEXT    NOT NULL,
	ttl           INTEGER NOT NULL DEFAULT 0 CHECK (ttl >= 0),
	record_values TEXT    NOT NULL DEFAULT '[]',
	owner         TEXT    NOT NULL DEFAULT 'user' CHECK (owner IN ('user', 'zone', 'acme')),
	owner_ref     TEXT    NOT NULL DEFAULT '',
	version       TEXT    NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (domain_id, name, type)
) WITHOUT ROWID;
CREATE INDEX dns_records_owner ON dns_records (owner, owner_ref);

CREATE TABLE dns_history (
	domain_id  TEXT    NOT NULL,
	seq        INTEGER NOT NULL CHECK (seq >= 1),
	at         INTEGER NOT NULL,
	actor_kind TEXT    NOT NULL,
	actor_id   TEXT    NOT NULL,
	kind       TEXT    NOT NULL,
	comment    TEXT    NOT NULL DEFAULT '',
	revision   INTEGER NOT NULL,
	serial     INTEGER NOT NULL,
	undo_of    INTEGER NOT NULL DEFAULT 0,
	items      TEXT    NOT NULL DEFAULT '[]',
	PRIMARY KEY (domain_id, seq)
) WITHOUT ROWID;

CREATE TABLE dns_zone_content (
	domain_id    TEXT    PRIMARY KEY,
	serial       INTEGER NOT NULL,
	sha256       TEXT    NOT NULL,
	content      BLOB    NOT NULL,
	generated_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE dns_node_reports (
	node_id     TEXT    PRIMARY KEY,
	features    TEXT    NOT NULL DEFAULT '[]',
	report      TEXT    NOT NULL DEFAULT '{}',
	reported_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE dns_delegation_checks (
	domain_id  TEXT    PRIMARY KEY,
	state      TEXT    NOT NULL,
	result     TEXT    NOT NULL DEFAULT '{}',
	checked_at INTEGER NOT NULL
) WITHOUT ROWID;
`

// schemaV14NodeEdge holds internal/control's last edge feature report per
// node (contract v47): features is a JSON array of names. It also marks the
// database as one that may hold services with protection: a build before
// v47 would drop those settings and serve the content openly, so it must
// not open this database.
const schemaV14NodeEdge = `
CREATE TABLE control_node_edge (
	node_id      TEXT    PRIMARY KEY,
	features     TEXT    NOT NULL DEFAULT '[]',
	geoip_sha256 TEXT    NOT NULL DEFAULT '',
	log_dropped  INTEGER NOT NULL DEFAULT 0,
	reported_at  INTEGER NOT NULL
) WITHOUT ROWID;
`

// schemaV13DNSManagedRecords holds internal/dnsrecords' managed zone DNS
// records (v41): one row per zone, name and type the controller created
// or adopted (managed = 1) or that an operator marked for adoption
// (adopt = 1), with the last reconcile state so GET
// /api/v1/zones/{id}/dns answers after a restart. wanted and found are
// JSON string arrays.
const schemaV13DNSManagedRecords = `
CREATE TABLE dns_managed_records (
	zone_id     TEXT    NOT NULL,
	name        TEXT    NOT NULL,
	type        TEXT    NOT NULL,
	provider_id TEXT    NOT NULL DEFAULT '',
	role        TEXT    NOT NULL DEFAULT '',
	wanted      TEXT    NOT NULL DEFAULT '[]',
	found       TEXT    NOT NULL DEFAULT '[]',
	managed     INTEGER NOT NULL DEFAULT 0,
	adopt       INTEGER NOT NULL DEFAULT 0,
	state       TEXT    NOT NULL DEFAULT '',
	reason      TEXT    NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	changed_at  INTEGER NOT NULL DEFAULT 0,
	checked_at  INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (zone_id, name, type)
) WITHOUT ROWID;
`

// schemaV12OriginImports persists internal/control's origin credential
// import requests (card ST3 follow-up) so a pending import survives a
// controller restart: the edge is asked again with its next snapshot.
// Rows hold metadata only (never key material): the requester (actor is
// the JSON apiv1.Actor, factor the re-authentication factor) for the
// stored credential's audit, and the outcome.
const schemaV12OriginImports = `
CREATE TABLE control_origin_imports (
	node_id       TEXT    NOT NULL,
	name          TEXT    NOT NULL,
	state         TEXT    NOT NULL,
	error         TEXT    NOT NULL DEFAULT '',
	credential_id TEXT    NOT NULL DEFAULT '',
	requested_by  TEXT    NOT NULL DEFAULT '',
	requested_at  INTEGER NOT NULL,
	actor         TEXT    NOT NULL DEFAULT '{}',
	factor        TEXT    NOT NULL DEFAULT '',
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (node_id, name)
) WITHOUT ROWID;
`

// schemaV11MCPOAuth holds the remote MCP endpoint's OAuth state
// (internal/mcpremote, card MCP5):
//   - mcp_oauth_keys: the access-token signing key (ES256, PKCS#8 DER,
//     base64). The newest row signs; older rows still verify.
//   - mcp_oauth_clients: dynamically registered public clients (RFC 7591);
//     redirect_uris is a JSON array. Pre-registered clients live in the
//     config file.
//   - mcp_oauth_grants: one row per approved client authorization. Only
//     the SHA-256 of the current and the previous refresh token is stored
//     (prev_refresh_hash detects reuse of a rotated token, which revokes
//     the grant). scopes is a JSON array of permission names; requests
//     intersect it with the user's current permissions. Authorization
//     codes are short-lived and kept in memory only.
const schemaV11MCPOAuth = `
CREATE TABLE mcp_oauth_keys (
	kid         TEXT    PRIMARY KEY,
	private_key TEXT    NOT NULL,
	created_at  INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE mcp_oauth_clients (
	id            TEXT    PRIMARY KEY,
	name          TEXT    NOT NULL,
	redirect_uris TEXT    NOT NULL DEFAULT '[]',
	created_at    INTEGER NOT NULL,
	client_ip     TEXT    NOT NULL DEFAULT '',
	last_used_at  INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;

CREATE TABLE mcp_oauth_grants (
	id                TEXT    PRIMARY KEY,
	user_id           TEXT    NOT NULL,
	client_id         TEXT    NOT NULL,
	client_name       TEXT    NOT NULL,
	client_kind       TEXT    NOT NULL,
	redirect_host     TEXT    NOT NULL DEFAULT '',
	scopes            TEXT    NOT NULL DEFAULT '[]',
	resource          TEXT    NOT NULL,
	refresh_hash      TEXT    NOT NULL UNIQUE,
	prev_refresh_hash TEXT    NOT NULL DEFAULT '',
	created_at        INTEGER NOT NULL,
	expires_at        INTEGER NOT NULL,
	refreshed_at      INTEGER NOT NULL DEFAULT 0,
	last_used_at      INTEGER NOT NULL DEFAULT 0,
	last_used_ip      TEXT    NOT NULL DEFAULT '',
	revoked_at        INTEGER NOT NULL DEFAULT 0,
	revoke_reason     TEXT    NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE INDEX mcp_oauth_grants_user ON mcp_oauth_grants (user_id, created_at);
CREATE INDEX mcp_oauth_grants_prev ON mcp_oauth_grants (prev_refresh_hash) WHERE prev_refresh_hash != '';
`

// schemaV10APICredentials holds internal/auth API credentials (card MCP1).
// Only the SHA-256 of each secret is stored; hint is its last 4
// characters for recognition. permissions is the JSON array of grants;
// requests intersect it with the owner's current permissions.
// last_used_* are refreshed at most once a minute. Rows are kept for
// audit lookups for a while after expiry or revocation, then pruned.
const schemaV10APICredentials = `
CREATE TABLE auth_api_credentials (
	id            TEXT    PRIMARY KEY,
	token_hash    TEXT    NOT NULL UNIQUE,
	user_id       TEXT    NOT NULL,
	name          TEXT    NOT NULL,
	permissions   TEXT    NOT NULL DEFAULT '[]',
	hint          TEXT    NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	expires_at    INTEGER NOT NULL,
	rotated_at    INTEGER NOT NULL DEFAULT 0,
	last_used_at  INTEGER NOT NULL DEFAULT 0,
	last_used_ip  TEXT    NOT NULL DEFAULT '',
	revoked_at    INTEGER NOT NULL DEFAULT 0,
	revoke_reason TEXT    NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE INDEX auth_api_credentials_user ON auth_api_credentials (user_id, created_at);
`

// schemaV9PeerSets (card 40 follow-up 2) persists internal/control's
// share peer sets so their epoch, revision and recent change log survive
// controller restarts, including unclean ones: rows are written in the
// rebuild's transaction before any agent is sent the revision, so an
// agent's acknowledged revision is always one the restarted controller
// can serve a delta from. fingerprints is a JSON object of member node
// ID -> entry fingerprint (the content is rebuilt from cluster state);
// change_log is a JSON array of [revision, node ID], ascending; floor is
// the oldest revision the log covers.
const schemaV9PeerSets = `
CREATE TABLE control_peer_sets (
	share_id     TEXT    PRIMARY KEY,
	epoch        TEXT    NOT NULL,
	revision     INTEGER NOT NULL,
	hash         TEXT    NOT NULL,
	floor        INTEGER NOT NULL DEFAULT 0,
	fingerprints TEXT    NOT NULL DEFAULT '{}',
	change_log   TEXT    NOT NULL DEFAULT '[]',
	updated_at   INTEGER NOT NULL
) WITHOUT ROWID;
`

// schemaV8OpsPeer (card 37b): approvals of link actions (redial,
// alternate_path, throttle) name the link's sending peer; at most one is
// pending per rule, node, action and peer.
const schemaV8OpsPeer = `
ALTER TABLE ops_approvals ADD COLUMN peer_node_id TEXT NOT NULL DEFAULT '';
DROP INDEX ops_approvals_pending;
CREATE UNIQUE INDEX ops_approvals_pending ON ops_approvals (rule_id, node_id, action, peer_node_id) WHERE state = 'pending';
`

// schemaV7Ops holds internal/ops state (card 37). Automation rules and
// settings are resources; these rows change too often (every evaluation)
// to be versioned.
//   - ops_alerts: one row per alert; at most one open alert per key
//     (deduplication), occurrences counts repeated detections.
//   - ops_approvals: automated actions waiting for an operator; at most
//     one pending per rule, node and action.
//   - ops_notifications: the shared in-app inbox; seq orders it.
//   - ops_notification_reads / ops_inbox: per-user read marks, read-all
//     watermark and alert preferences (email opt-in, min severity).
const schemaV7Ops = `
CREATE TABLE ops_alerts (
	id           TEXT    PRIMARY KEY,
	key          TEXT    NOT NULL,
	source       TEXT    NOT NULL,
	rule_id      TEXT    NOT NULL DEFAULT '',
	condition    TEXT    NOT NULL,
	severity     TEXT    NOT NULL,
	state        TEXT    NOT NULL CHECK (state IN ('open', 'resolved')),
	subject_kind TEXT    NOT NULL,
	subject_id   TEXT    NOT NULL,
	from_node    TEXT    NOT NULL DEFAULT '',
	to_node      TEXT    NOT NULL DEFAULT '',
	message      TEXT    NOT NULL DEFAULT '',
	dry_run      INTEGER NOT NULL DEFAULT 0,
	opened_at    INTEGER NOT NULL,
	last_seen_at INTEGER NOT NULL,
	resolved_at  INTEGER NOT NULL DEFAULT 0,
	occurrences  INTEGER NOT NULL DEFAULT 1,
	actions      INTEGER NOT NULL DEFAULT 0,
	acked_at     INTEGER NOT NULL DEFAULT 0,
	acked_by     TEXT    NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE UNIQUE INDEX ops_alerts_open ON ops_alerts (key) WHERE state = 'open';
CREATE INDEX ops_alerts_opened ON ops_alerts (opened_at, id);

CREATE TABLE ops_approvals (
	id           TEXT    PRIMARY KEY,
	rule_id      TEXT    NOT NULL,
	alert_id     TEXT    NOT NULL DEFAULT '',
	action       TEXT    NOT NULL,
	node_id      TEXT    NOT NULL,
	reason       TEXT    NOT NULL DEFAULT '',
	state        TEXT    NOT NULL CHECK (state IN ('pending', 'approved', 'rejected', 'expired')),
	requested_at INTEGER NOT NULL,
	expires_at   INTEGER NOT NULL,
	decided_at   INTEGER NOT NULL DEFAULT 0,
	decided_by   TEXT    NOT NULL DEFAULT '',
	note         TEXT    NOT NULL DEFAULT '',
	job_id       TEXT    NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE UNIQUE INDEX ops_approvals_pending ON ops_approvals (rule_id, node_id, action) WHERE state = 'pending';
CREATE INDEX ops_approvals_requested ON ops_approvals (requested_at, id);

CREATE TABLE ops_notifications (
	seq          INTEGER PRIMARY KEY AUTOINCREMENT,
	id           TEXT    NOT NULL UNIQUE,
	kind         TEXT    NOT NULL,
	severity     TEXT    NOT NULL,
	title        TEXT    NOT NULL,
	body         TEXT    NOT NULL DEFAULT '',
	alert_id     TEXT    NOT NULL DEFAULT '',
	subject_kind TEXT    NOT NULL DEFAULT '',
	subject_id   TEXT    NOT NULL DEFAULT '',
	email         TEXT    NOT NULL DEFAULT 'none',
	email_pending INTEGER NOT NULL DEFAULT 0,
	email_failed  INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL
);
CREATE INDEX ops_notifications_created ON ops_notifications (created_at);

CREATE TABLE ops_notification_reads (
	user_id TEXT    NOT NULL,
	seq     INTEGER NOT NULL,
	read_at INTEGER NOT NULL,
	PRIMARY KEY (user_id, seq)
) WITHOUT ROWID;

CREATE TABLE ops_inbox (
	user_id      TEXT    PRIMARY KEY,
	read_through INTEGER NOT NULL DEFAULT 0,
	email        INTEGER NOT NULL DEFAULT 0,
	min_severity TEXT    NOT NULL DEFAULT 'warning',
	updated_at   INTEGER NOT NULL
) WITHOUT ROWID;
`

// schemaV6Team holds internal/auth team access state (card 20). Secrets
// are hashed except the TOTP seed, which the server must read to verify
// codes.
//   - team_invitations: member invitations (token hashes only); grant is
//     the JSON {role, scope, customer_ids} the account gets on acceptance.
//   - team_invitations: member invitations (token hashes only); access is
//     unconfirmed. last_step rejects replay of an accepted code.
//   - auth_recovery_codes: hashes of single-use MFA recovery codes.
const schemaV6Team = `
CREATE TABLE team_invitations (
	id           TEXT    PRIMARY KEY,
	token_hash   TEXT    NOT NULL UNIQUE,
	email        TEXT    NOT NULL,
	display_name TEXT    NOT NULL DEFAULT '',
	access       TEXT    NOT NULL,
	created_by   TEXT    NOT NULL,
	created_at   INTEGER NOT NULL,
	expires_at   INTEGER NOT NULL,
	accepted_at  INTEGER NOT NULL DEFAULT 0,
	user_id      TEXT    NOT NULL DEFAULT '',
	revoked_at   INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX team_invitations_email ON team_invitations (email, created_at);
CREATE INDEX team_invitations_created ON team_invitations (created_at);

CREATE TABLE auth_mfa (
	user_id    TEXT    PRIMARY KEY,
	secret     TEXT    NOT NULL,
	enabled_at INTEGER NOT NULL DEFAULT 0,
	last_step  INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE auth_recovery_codes (
	user_id    TEXT    NOT NULL,
	code_hash  TEXT    NOT NULL,
	created_at INTEGER NOT NULL,
	used_at    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (user_id, code_hash)
) WITHOUT ROWID;
`

// schemaV5Tenancy holds internal/tenancy metering and quota state (card
// 19). Customers are resources of kind "customer".
//   - tenancy_counters: last cumulative usage counters each edge reported
//     per service and agent boot, so repeated or retried heartbeats are
//     counted once and a restored database re-counts what it lost.
//   - tenancy_usage: monthly (UTC, "YYYY-MM") totals per customer and
//     service (” customer: unowned service).
//   - tenancy_quota: the customer's quota overage in the current period;
//     enforced = 1 suspends its services (action "suspend").
const schemaV5Tenancy = `
CREATE TABLE tenancy_counters (
	node_id    TEXT    NOT NULL,
	service_id TEXT    NOT NULL,
	boot_id    TEXT    NOT NULL,
	requests   INTEGER NOT NULL,
	bytes      INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (node_id, service_id)
) WITHOUT ROWID;

CREATE TABLE tenancy_usage (
	period      TEXT    NOT NULL,
	customer_id TEXT    NOT NULL,
	service_id  TEXT    NOT NULL,
	requests    INTEGER NOT NULL DEFAULT 0,
	bytes       INTEGER NOT NULL DEFAULT 0,
	updated_at  INTEGER NOT NULL,
	PRIMARY KEY (period, customer_id, service_id)
) WITHOUT ROWID;
CREATE INDEX tenancy_usage_customer ON tenancy_usage (customer_id, period);

CREATE TABLE tenancy_quota (
	customer_id TEXT    PRIMARY KEY,
	period      TEXT    NOT NULL,
	exceeded_at INTEGER NOT NULL,
	enforced    INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
`

// schemaV4Control holds internal/control state per node: the desired
// cluster snapshot revision and content hash (so revisions survive
// controller restarts and only move when content changes) and the last
// heartbeat, acknowledgment and self-reported health. Rows are kept for
// the node's lifetime; node IDs are never reused.
const schemaV4Control = `
CREATE TABLE control_nodes (
	node_id           TEXT    PRIMARY KEY,
	desired_revision  INTEGER NOT NULL DEFAULT 0,
	snapshot_hash     TEXT    NOT NULL DEFAULT '',
	applied_revision  INTEGER NOT NULL DEFAULT 0,
	apply_error       TEXT    NOT NULL DEFAULT '',
	boot_id           TEXT    NOT NULL DEFAULT '',
	agent_started_at  INTEGER NOT NULL DEFAULT 0,
	version           TEXT    NOT NULL DEFAULT '',
	status            TEXT    NOT NULL DEFAULT '',
	checks            TEXT    NOT NULL DEFAULT '[]',
	in_flight         INTEGER NOT NULL DEFAULT 0,
	last_heartbeat_at INTEGER NOT NULL DEFAULT 0,
	connectivity      TEXT    NOT NULL DEFAULT 'unknown',
	updated_at        INTEGER NOT NULL
) WITHOUT ROWID;
`

// schemaV3Enroll holds internal/enroll state: invitations (token hashes
// only), every key fingerprint ever bound to a node (so a key can never be
// enrolled twice, even after revocation) and issued node certificates for
// revocation and rotation checks. Nodes themselves are resources of kind
// "node".
const schemaV3Enroll = `
CREATE TABLE enroll_invitations (
	id         TEXT    PRIMARY KEY,
	token_hash TEXT    NOT NULL UNIQUE,
	label      TEXT    NOT NULL DEFAULT '',
	created_by TEXT    NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	used_at    INTEGER NOT NULL DEFAULT 0,
	node_id    TEXT    NOT NULL DEFAULT '',
	revoked_at INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX enroll_invitations_created ON enroll_invitations (created_at);

CREATE TABLE enroll_keys (
	fingerprint   TEXT    PRIMARY KEY,
	node_id       TEXT    NOT NULL,
	invitation_id TEXT    NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	retired_at    INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX enroll_keys_node ON enroll_keys (node_id);

CREATE TABLE enroll_certs (
	serial        TEXT    PRIMARY KEY,
	node_id       TEXT    NOT NULL,
	fingerprint   TEXT    NOT NULL,
	not_before    INTEGER NOT NULL,
	not_after     INTEGER NOT NULL,
	issued_at     INTEGER NOT NULL,
	superseded_at INTEGER NOT NULL DEFAULT 0,
	revoked_at    INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE INDEX enroll_certs_node ON enroll_certs (node_id);
`

// schemaV2Auth holds first-boot bootstrap state, password credentials and
// sessions for internal/auth. Secrets are stored only as hashes. Users
// themselves are versioned resources of kind "user".
const schemaV2Auth = `
CREATE TABLE auth_bootstrap (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	token_hash TEXT    NOT NULL,
	issued_at  INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	used_at    INTEGER NOT NULL DEFAULT 0,
	owner_id   TEXT    NOT NULL DEFAULT ''
);

CREATE TABLE auth_credentials (
	user_id       TEXT    PRIMARY KEY,
	login         TEXT    NOT NULL UNIQUE,
	password_hash TEXT    NOT NULL,
	updated_at    INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE auth_sessions (
	id            TEXT    PRIMARY KEY,
	token_hash    TEXT    NOT NULL UNIQUE,
	user_id       TEXT    NOT NULL,
	created_at    INTEGER NOT NULL,
	last_seen_at  INTEGER NOT NULL,
	expires_at    INTEGER NOT NULL,
	revoked_at    INTEGER NOT NULL DEFAULT 0,
	revoke_reason TEXT    NOT NULL DEFAULT '',
	client_ip     TEXT    NOT NULL DEFAULT '',
	user_agent    TEXT    NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE INDEX auth_sessions_user ON auth_sessions (user_id, created_at);
CREATE INDEX auth_sessions_expiry ON auth_sessions (expires_at);
`

const schemaV1 = `
CREATE TABLE resources (
	kind       TEXT    NOT NULL,
	id         TEXT    NOT NULL,
	revision   INTEGER NOT NULL CHECK (revision >= 1),
	data       TEXT    NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	deleted    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (kind, id)
) WITHOUT ROWID;

CREATE TABLE revisions (
	kind        TEXT    NOT NULL,
	resource_id TEXT    NOT NULL,
	number      INTEGER NOT NULL CHECK (number >= 1),
	op          TEXT    NOT NULL CHECK (op IN ('create', 'update', 'delete')),
	created_at  INTEGER NOT NULL,
	actor_kind  TEXT    NOT NULL,
	actor_id    TEXT    NOT NULL,
	summary     TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (kind, resource_id, number),
	FOREIGN KEY (kind, resource_id) REFERENCES resources (kind, id)
) WITHOUT ROWID;

CREATE TABLE events (
	seq          INTEGER PRIMARY KEY AUTOINCREMENT,
	id           TEXT    NOT NULL UNIQUE,
	time         INTEGER NOT NULL,
	type         TEXT    NOT NULL,
	source_role  TEXT    NOT NULL,
	source_node  TEXT    NOT NULL DEFAULT '',
	actor_kind   TEXT    NOT NULL,
	actor_id     TEXT    NOT NULL,
	subject_kind TEXT    NOT NULL,
	subject_id   TEXT    NOT NULL,
	revision     INTEGER NOT NULL DEFAULT 0,
	data         TEXT,
	redacted     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX events_subject ON events (subject_kind, subject_id, seq);
CREATE INDEX events_time ON events (time);

CREATE TABLE jobs (
	id            TEXT    PRIMARY KEY,
	type          TEXT    NOT NULL,
	state         TEXT    NOT NULL CHECK (state IN ('queued', 'running', 'succeeded', 'failed', 'canceled')),
	payload       TEXT    NOT NULL DEFAULT 'null',
	dedupe_key    TEXT,
	attempts      INTEGER NOT NULL DEFAULT 0,
	max_attempts  INTEGER NOT NULL CHECK (max_attempts >= 1),
	run_after     INTEGER NOT NULL,
	lease_owner   TEXT    NOT NULL DEFAULT '',
	lease_expires INTEGER NOT NULL DEFAULT 0,
	last_error    TEXT    NOT NULL DEFAULT '',
	result        TEXT    NOT NULL DEFAULT 'null',
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX jobs_ready ON jobs (state, run_after, created_at);
CREATE UNIQUE INDEX jobs_dedupe ON jobs (dedupe_key)
	WHERE dedupe_key IS NOT NULL AND state IN ('queued', 'running');
`

// migrate brings db up to the last migration in ms and returns the resulting
// version. Each migration runs in its own transaction together with its
// bookkeeping row, so a failure leaves the database at the previous version.
// before (optional) runs once the applied migrations checked out and some
// are pending on a database that already has a schema.
func migrate(ctx context.Context, db *sql.DB, ms []migration, now func() time.Time, log *slog.Logger, before func(from, to int) error) (int, error) {
	for i, m := range ms {
		if m.version != i+1 {
			return 0, apiv1.Errorf(apiv1.CodeInternal, "migration list is not contiguous at index %d (version %d)", i, m.version)
		}
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		name       TEXT    NOT NULL,
		checksum   TEXT    NOT NULL,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return 0, dbErr(ctx, err, "create schema_migrations")
	}

	rows, err := db.QueryContext(ctx, "SELECT version, checksum FROM schema_migrations ORDER BY version")
	if err != nil {
		return 0, dbErr(ctx, err, "read schema_migrations")
	}
	applied := map[int]string{}
	current := 0
	for rows.Next() {
		var v int
		var sum string
		if err := rows.Scan(&v, &sum); err != nil {
			rows.Close()
			return 0, dbErr(ctx, err, "read schema_migrations")
		}
		applied[v] = sum
		current = max(current, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, dbErr(ctx, err, "read schema_migrations")
	}

	if current > len(ms) {
		return 0, apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"controller database schema version %d is newer than this build supports (%d); upgrade eridian or restore a backup", current, len(ms)).
			WithDetail("schema_version", fmt.Sprint(current)).WithDetail("supported_version", fmt.Sprint(len(ms)))
	}
	for v := 1; v <= current; v++ {
		sum, ok := applied[v]
		if !ok {
			return 0, apiv1.Errorf(apiv1.CodeFailedPrecondition, "controller database is missing migration %d", v)
		}
		if sum != ms[v-1].checksum() {
			return 0, apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"controller database migration %d (%s) does not match this build", v, ms[v-1].name)
		}
	}
	if before != nil && current > 0 && current < len(ms) {
		if err := before(current, len(ms)); err != nil {
			return current, apiv1.Wrap(apiv1.CodeFailedPrecondition, err,
				fmt.Sprintf("pre-upgrade backup failed; controller database left at schema version %d", current))
		}
	}

	for _, m := range ms[current:] {
		if err := applyMigration(ctx, db, m, now); err != nil {
			return current, err
		}
		current = m.version
		log.Info("applied store migration", "version", m.version, "name", m.name)
	}
	return current, nil
}

func applyMigration(ctx context.Context, db *sql.DB, m migration, now func() time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return dbErr(ctx, err, "begin migration")
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, fmt.Sprintf("controller database migration %d (%s) failed; schema left at version %d", m.version, m.name, m.version-1))
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version, name, checksum, applied_at) VALUES (?, ?, ?, ?)",
		m.version, m.name, m.checksum(), nanos(now())); err != nil {
		return dbErr(ctx, err, "record migration")
	}
	if err := tx.Commit(); err != nil {
		return dbErr(ctx, err, "commit migration")
	}
	return nil
}

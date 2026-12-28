// DNS editor and nameservers (contract v48, docs/dns-contract.md; card D6).
// Wire types mirror api/v1/dns.go, dns_move.go and dns_answers.go.

export type DnsBackend = "eridian" | "provider";
export type RecordType = "A" | "AAAA" | "CNAME" | "MX" | "TXT" | "NS" | "SRV" | "CAA" | "ALIAS" | (string & {});
/** nameserver (v50): an address record Eridian keeps for a nameserver's name at a DNS provider. */
export type RecordOwner = "user" | "zone" | "acme" | "system" | "nameserver" | "";
export type DelegationState = "unchecked" | "ok" | "not_delegated" | "mismatch" | "lame" | "stale_serial" | "error";

/** Editable record types (api/v1 RecordTypes), select order. */
export const RECORD_TYPES = ["A", "AAAA", "CNAME", "MX", "TXT", "NS", "SRV", "CAA", "ALIAS"] as const;
/** CAA tags (api/v1 CAATags). */
export const CAA_TAGS = ["issue", "issuewild", "iodef", "issuemail", "issuevmc", "contactemail", "contactphone"] as const;
export const MIN_TTL = 30;
export const MAX_TTL = 604800;
export const MAX_CHANGES = 1000;
export const MAX_NAMESERVERS = 13;
export const MAX_ZONE_FILE = 4 << 20;

export interface DnsSoa {
  primary_ns?: string;
  contact?: string;
  refresh?: number;
  retry?: number;
  expire?: number;
  negative_ttl?: number;
}

export interface DnsDomain {
  schema: string;
  id: string;
  name: string;
  display_name?: string;
  backend: DnsBackend;
  provider_id?: string;
  provider_zone_id?: string;
  nameserver_node_ids?: string[];
  default_ttl?: number;
  soa: DnsSoa;
  serial?: number;
  sha256?: string;
  record_sets: number;
  delegation?: DelegationState;
  created_at: string;
  created_by?: string;
  updated_at?: string;
  revision: number;
}

export interface DnsDomainRequest {
  name: string;
  backend: DnsBackend;
  provider_id?: string;
  nameserver_node_ids?: string[];
  default_ttl?: number;
  soa: DnsSoa;
}

export interface DnsRecordSet {
  name: string;
  type: RecordType;
  ttl?: number;
  values: string[];
  owner?: RecordOwner;
  owner_ref?: string;
  proxied?: boolean;
  version?: string;
  read_only?: boolean;
  read_only_reason?: string;
  updated_at?: string;
}

export interface DnsWarning {
  code: string;
  name?: string;
  type?: RecordType;
  message: string;
}

export interface DnsRecordList {
  schema: string;
  domain_id: string;
  domain: string;
  backend: DnsBackend;
  revision: number;
  serial?: number;
  items: DnsRecordSet[];
  read_at?: string;
  warnings?: DnsWarning[];
}

export interface DnsChange {
  op: "upsert" | "delete";
  name: string;
  type: RecordType;
  ttl?: number;
  values?: string[];
  proxied?: boolean;
  version?: string;
}

export interface DnsChangeSet {
  schema: string;
  expected_revision?: number;
  changes: DnsChange[];
  comment?: string;
  undo_of?: number;
  kind?: "" | "import";
}

export type DnsChangeAction = "create" | "update" | "delete" | "unchanged";

export interface WireError {
  code: string;
  message: string;
  field?: string;
  details?: Record<string, string>;
}

export interface DnsChangeItem {
  name: string;
  type: RecordType;
  action: DnsChangeAction;
  before?: DnsRecordSet;
  after?: DnsRecordSet;
  warnings?: DnsWarning[];
  error?: WireError;
}

export interface DnsProblem {
  field?: string;
  code: string;
  message: string;
  details?: Record<string, string>;
}

export interface DnsChangePreview {
  schema: string;
  domain_id: string;
  domain: string;
  revision: number;
  serial?: number;
  items: DnsChangeItem[];
  problems?: DnsProblem[];
  warnings?: DnsWarning[];
  skipped?: DnsWarning[];
  change_set?: DnsChangeSet;
}

export interface DnsChangeResult {
  schema: string;
  domain_id: string;
  revision: number;
  serial?: number;
  history_seq?: number;
  items: DnsChangeItem[];
}

export type DnsHistoryKind = "change" | "import" | "undo" | "zone" | "acme" | "settings";

export interface DnsHistoryEntry {
  schema: string;
  domain_id: string;
  seq: number;
  at: string;
  actor: { kind?: string; id?: string } | string;
  actor_name?: string;
  kind: DnsHistoryKind;
  comment?: string;
  revision: number;
  serial: number;
  undo_of?: number;
  items: DnsChangeItem[];
}

export interface Page<T> {
  items: T[];
  next_cursor?: string;
}

export interface DnsImportRequest {
  source: "zonefile" | "provider";
  content?: string;
  provider_id?: string;
  mode?: "merge" | "replace";
}

export interface DnsNameserverTarget {
  node_id: string;
  node_name: string;
  name: string;
  addresses?: string[];
  glue?: boolean;
  problems?: string[];
}

export interface DnsServerCheck {
  name: string;
  address: string;
  authoritative: boolean;
  serial?: number;
  error?: string;
}

export interface DnsDelegationCheck {
  checked_at: string;
  state: DelegationState;
  message?: string;
  parent_ns: string[];
  missing?: string[];
  extra?: string[];
  glue_ok: boolean;
  ds_at_parent?: boolean;
  servers: DnsServerCheck[];
}

export interface DnsDelegation {
  schema: string;
  domain_id: string;
  domain: string;
  nameservers: DnsNameserverTarget[];
  instructions: string[];
  check?: DnsDelegationCheck;
}

export type NameserverDomainState = "serving" | "loading" | "stale" | "expired" | "error" | "not_serving" | "offline" | "unsupported";

export interface DnsDomainServer {
  node_id: string;
  node_name: string;
  name?: string;
  state: NameserverDomainState;
  serial?: number;
  error?: string;
  reported_at?: string;
}

export interface DnsDomainStatus {
  schema: string;
  domain_id: string;
  serial: number;
  sha256: string;
  servers: DnsDomainServer[];
}

export interface NameserverReport {
  features?: string[];
  listening: boolean;
  listen?: string;
  boot_id?: string;
  domains?: { id: string; serial: number; sha256?: string; state: NameserverDomainState; error?: string; loaded_at?: string }[];
  counters?: Record<string, number>;
  last_error?: string;
}

/** Where a nameserver's public name comes from (v50): typed on the server, or ns<number>.<nameserver domain>. */
export type NameserverNameSource = "manual" | "auto";
/** State of the address records Eridian keeps for a nameserver's name (v50). */
export type NameserverRecordState = "in_sync" | "pending" | "clash" | "error";

/** A record set found at a nameserver's name that Eridian does not own (v50, with record_state clash). */
export interface NameserverFoundRecord {
  type: RecordType;
  values: string[];
  owner?: RecordOwner;
  owner_ref?: string;
  read_only?: boolean;
  proxied?: boolean;
}

export interface DnsNameserver {
  node_id: string;
  node_name: string;
  version?: string;
  supported: boolean;
  enabled: boolean;
  /** The effective name: typed on the server, else the automatic one. */
  public_name?: string;
  public_name_source?: NameserverNameSource;
  /** Number of the automatic name (ns<number>); kept while the server has a name of its own. */
  number?: number;
  record_state?: NameserverRecordState;
  record_error?: string;
  record_found?: NameserverFoundRecord[];
  can_take_over?: boolean;
  listen?: string;
  addresses?: string[];
  domain_ids?: string[];
  problems?: string[];
  /** Own firewall recorded by the cloud install (1.4.1): "eridian-nftables" = no provider firewall, port 53 follows the switch in nftables. */
  host_firewall?: string;
  report?: NameserverReport;
  reported_at?: string;
}

export interface DnsNameserverList {
  schema: string;
  /** The domain automatic nameserver names are in (v50); absent while off. */
  nameserver_domain_id?: string;
  nameserver_domain_name?: string;
  items: DnsNameserver[];
}

export type DnsMoveState = "same" | "different" | "only_current" | "only_eridian" | "error";

export interface DnsMoveRecord {
  name: string;
  type: RecordType;
  state: DnsMoveState;
  current?: string[];
  eridian?: string[];
  error?: string;
}

export interface DnsMoveCheck {
  schema: string;
  domain_id: string;
  domain: string;
  checked_at: string;
  current_ns: string[];
  eridian_ns?: string;
  records: DnsMoveRecord[];
  same: number;
  differing: number;
  ready: boolean;
  message?: string;
}

export type DnsAnswerState = "match" | "different" | "missing" | "absent" | "answered" | "not_authoritative" | "refused" | "unreachable";

export interface DnsServerAnswer {
  name: string;
  node_id?: string;
  node_name?: string;
  address?: string;
  state: DnsAnswerState;
  values?: string[];
  error?: string;
  millis?: number;
}

export interface DnsAnswerCheck {
  schema: string;
  domain_id: string;
  domain: string;
  name: string;
  type: RecordType;
  checked_at: string;
  expected?: string[];
  servers: DnsServerAnswer[];
  message?: string;
}

export const DnsSchemas = {
  domain: "eridian.dns_domain/v1",
  domainRequest: "eridian.dns_domain_request/v1",
  recordList: "eridian.dns_record_list/v1",
  changeSet: "eridian.dns_change_set/v1",
  preview: "eridian.dns_change_preview/v1",
  result: "eridian.dns_change_result/v1",
  history: "eridian.dns_history_entry/v1",
  importRequest: "eridian.dns_import_request/v1",
  delegation: "eridian.dns_delegation/v1",
  status: "eridian.dns_domain_status/v1",
  nameservers: "eridian.dns_nameserver_list/v1",
  moveCheck: "eridian.dns_move_check/v1",
  answers: "eridian.dns_answer_check/v1",
} as const;

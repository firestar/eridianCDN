package v1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// Runtime settings (card ST1, contract v31): the rule "no file-only
// configuration" means every setting is managed through the console, the
// API and MCP. The controller keeps one versioned document per scope
// (resource "settings", ID = scope; today SettingsScopeCluster) holding
// the values operators set by key, with a bounded history. Keys are
// described by a catalog (ClusterSettingKeys): type, bounds, default, the
// configuration-file key that seeds it and who consumes it. Values absent
// from the document use the built-in default. Per-server and per-group
// node keys use the agent settings resolver (agent_settings.go: server
// override → group → file seed) and are listed in the same catalog with
// Scope SettingsScopeNode.
//
// The document does not exist until the first write (an operator change
// or the one-time import of file values), so cluster snapshots and their
// hashes stay unchanged on upgrade. Secrets are never stored in it: keys
// of type secret_ref hold stored-credential IDs (scred_...).

// Settings document schemas.
const (
	SchemaSettingsDocument   = "eridian.settings_document/v1"   // PUT /api/v1/settings/{scope}, history entries
	SchemaSettings           = "eridian.settings/v1"            // GET /api/v1/settings/{scope}
	SchemaSettingsValidation = "eridian.settings_validation/v1" // POST /api/v1/settings/{scope}/validate
	SchemaSettingsRollback   = "eridian.settings_rollback/v1"   // POST /api/v1/settings/{scope}/rollback
	SchemaSettingsCatalog    = "eridian.settings_catalog/v1"    // GET /api/v1/settings/catalog
)

// ResourceSettings holds one document per scope (ID = scope).
const ResourceSettings ResourceKind = "settings"

// Scopes. Only SettingsScopeCluster has a document; node keys are
// resolved per server by the agent settings resolver.
const (
	SettingsScopeCluster = "cluster"
	SettingsScopeNode    = "node"
)

// MaxSettingsHistory bounds the earlier versions kept for rollback.
const MaxSettingsHistory = 20

// SettingsImportActor is the system actor of the one-time file import
// (UpdatedBy "system:import").
const (
	SettingsImportActor   = "import"
	SettingsImportUpdater = "system:import"
)

// Setting value types.
type SettingType string

const (
	SettingInt       SettingType = "int"
	SettingBool      SettingType = "bool"
	SettingString    SettingType = "string"
	SettingEnum      SettingType = "enum"
	SettingURL       SettingType = "url"
	SettingCIDRList  SettingType = "cidr_list"
	SettingSecretRef SettingType = "secret_ref"
	// ST2 (contract v32):
	// SettingDuration is a Go duration string ("30m", "1h"); Min/Max are
	// seconds. Canonical form is the shortest whole unit ("90m" → "90m").
	SettingDuration SettingType = "duration"
	// SettingText is multi-line text (PEM bundles); MaxLen default 64 KiB.
	// Format "pem" requires one or more CERTIFICATE blocks.
	SettingText SettingType = "text"
	// SettingStringList is a list of strings (MaxItems; MaxLen per item).
	SettingStringList SettingType = "string_list"
	// SettingObjectList is a list of objects described by Fields.
	SettingObjectList SettingType = "object_list"
)

// SettingField describes one field of an object_list item. Types are
// string, int, bool, enum, string_list and secret_ref (no nesting).
type SettingField struct {
	Name     string      `json:"name"`
	Title    string      `json:"title"`
	Help     string      `json:"help,omitempty"`
	Type     SettingType `json:"type"`
	Required bool        `json:"required,omitempty"`
	Options  []string    `json:"options,omitempty"`
	Min      *int64      `json:"min,omitempty"`
	Max      *int64      `json:"max,omitempty"`
	MaxLen   int         `json:"max_len,omitempty"`
	MaxItems int         `json:"max_items,omitempty"`
	// SecretKinds are the stored-credential kinds a secret_ref field (or a
	// string field that may also hold a scred_ ID) accepts.
	SecretKinds []string `json:"secret_kinds,omitempty"`
}

// Who reads a key.
const (
	SettingsAppliesController = "controller" // read live by controller services
	SettingsAppliesNodes      = "nodes"      // delivered to approved nodes in ClusterSnapshot.settings
)

// Value sources in a settings view.
const (
	SettingSourceDefault = "default" // built-in value
	SettingSourceFile    = "file"    // configuration file seed (not imported yet)
	SettingSourceCluster = "cluster" // the cluster document
	SettingSourceGroup   = "group"   // node keys: a group's record
	SettingSourceServer  = "server"  // node keys: the server's own record
)

// Credential kinds secret_ref keys may name (registered by
// internal/clustersettings with internal/secrets).
const (
	CredentialKindSMTPPassword     = "smtp.password"
	CredentialKindRemoteSSHKey     = "remote.ssh_key"
	CredentialKindRemoteSSHPass    = "remote.ssh_password"
	CredentialKindRemoteWinRMBasic = "remote.winrm_basic"
	CredentialKindOriginS3         = "origin.s3"
)

// SettingsCredentialKinds lists the kinds above.
var SettingsCredentialKinds = []string{CredentialKindSMTPPassword, CredentialKindRemoteSSHKey,
	CredentialKindRemoteSSHPass, CredentialKindRemoteWinRMBasic, CredentialKindOriginS3}

// SettingSection groups keys in the console.
type SettingSection struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
}

// SettingKey describes one key.
type SettingKey struct {
	Key     string      `json:"key"`     // dotted, e.g. "origins.allow_networks"
	Section string      `json:"section"` // SettingSection.ID
	Scope   string      `json:"scope"`   // SettingsScopeCluster or SettingsScopeNode
	Title   string      `json:"title"`
	Help    string      `json:"help,omitempty"`
	Type    SettingType `json:"type"`
	// Default is the built-in value (JSON).
	Default json.RawMessage `json:"default"`
	Min     *int64          `json:"min,omitempty"`
	Max     *int64          `json:"max,omitempty"`
	// Options are the values of an enum key.
	Options []string `json:"options,omitempty"`
	// MaxItems bounds list keys; MaxLen string keys (default 256).
	MaxItems int `json:"max_items,omitempty"`
	MaxLen   int `json:"max_len,omitempty"`
	// SecretKind is the stored-credential kind a secret_ref key names.
	SecretKind string `json:"secret_kind,omitempty"`
	// FileKey is the configuration-file key that seeds it (imported once).
	FileKey string `json:"file_key,omitempty"`
	// AppliesTo says who reads it (SettingsApplies*).
	AppliesTo string `json:"applies_to"`
	// Fields describe object_list items (ST2).
	Fields []SettingField `json:"fields,omitempty"`
	// Format refines text and string_list values ("pem", "origin",
	// "ed25519_key"); the controller checks it, the console hints it.
	Format string `json:"format,omitempty"`
	// Reauth: changing this key is a trust or secret change and needs the
	// signed-in user's current password (and MFA code) in the PUT
	// (SettingsDocument.Reauth). API-credential and MCP callers cannot type
	// a password: they need the credentials.secret_write grant (ST2).
	Reauth bool `json:"reauth,omitempty"`
	// Ref (v50) says the string value is the ID of a resource of that kind
	// (SettingRef*), or "" for none: the console renders a searchable list
	// of those resources, and the controller refuses an ID that does not
	// exist.
	Ref string `json:"ref,omitempty"`
}

// Values of SettingKey.Ref.
const (
	SettingRefDNSDomain = "dns_domain" // a DNS domain (dnsd_..., GET /api/v1/dns/domains)
)

// settingRefPrefixes are the ID prefixes of SettingKey.Ref kinds.
var settingRefPrefixes = map[string]string{SettingRefDNSDomain: PrefixDNSDomain}

func i64(v int64) *int64 { return &v }

// SettingSections are the console sections in order.
func SettingSections() []SettingSection {
	return append([]SettingSection{
		{ID: "console", Title: "Console addresses", Description: "Addresses the console is opened at (a LAN http address next to an https public URL) and the address email links use."},
		{ID: "origins", Title: "Origins", Description: "Which networks proxy origins may reach, and which customers may use each origin credential name."},
		{ID: "cloud", Title: "Cloud provisioning", Description: "How servers created in cloud accounts find this controller and which Eridian packages they install."},
		{ID: "remote", Title: "Remote enrollment", Description: "Hosts Eridian may install and enroll over SSH or WinRM, or push an invitation to; package trust. The controller dials them; nothing connects back."},
		{ID: "acme", Title: "Managed certificates (ACME)", Description: "The ACME CA the controller orders managed certificates from. Off while no directory URL is set."},
		{ID: "geoip", Title: "IP geolocation", Description: "The IP geolocation database: global zones use it to send clients to the nearest site, services with country rules to find the country of a client. " + GeoIPAttribution + "."},
		{ID: "smtp", Title: "Email (SMTP)", Description: "Outgoing mail for alert and automation notifications. Off while no host is set."},
		{ID: "dns", Title: "DNS nameservers", Description: "The domain whose ns1, ns2, ... names the controller gives to servers with the nameserver on, and keeps the address records of."},
		{ID: "shares", Title: "Shares", Description: "File uploads into shares through the controller."},
		{ID: "mcp", Title: "Remote MCP", Description: "The /mcp endpoint for AI agents on your network (or over stdio) and its OAuth authorization server. Changes apply without a restart."},
		{ID: "agents", Title: "Agents", Description: "Per-server agent settings; group defaults and server overrides (agent settings)."},
	}, NodeSettingSections()...)
}

// ClusterSettingKeys is the catalog. ST2-ST4 add keys here; every key
// with a FileKey is imported once from the configuration file.
func ClusterSettingKeys() []SettingKey {
	keys := []SettingKey{
		{Key: "origins.allow_networks", Section: "origins", Scope: SettingsScopeCluster, Title: "Allowed private origin networks",
			Help: "Non-public networks (CIDR) proxy service endpoints may name by IP literal. Public addresses are always allowed.",
			Type: SettingCIDRList, Default: json.RawMessage(`[]`), MaxItems: 64,
			FileKey: "controller.allow_origin_networks", AppliesTo: SettingsAppliesController},
	}
	keys = append(keys, controllerSettingKeys()...)
	// Node keys (cards 42b and ST3): api/v1/node_settings.go.
	return append(keys, NodeSettingKeys()...)
}

// SettingsCatalog is GET /api/v1/settings/catalog.
type SettingsCatalog struct {
	Schema   string           `json:"schema"`
	Sections []SettingSection `json:"sections"`
	Keys     []SettingKey     `json:"keys"`
}

// SettingsDocument is one scope's values (eridian.settings_document/v1).
// Revision is the resource revision that stored it (0: never written).
type SettingsDocument struct {
	Schema   string                     `json:"schema"`
	Scope    string                     `json:"scope"`
	Revision uint64                     `json:"revision"`
	Values   map[string]json.RawMessage `json:"values"`
	// Note says why the change was made (optional, recorded in history).
	Note      string     `json:"note,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	// Reauth confirms the signed-in user when the change touches a key
	// with SettingKey.Reauth (PUT only; never stored).
	Reauth *CredentialReauth `json:"reauth,omitempty"`
}

// SettingsProblem is one validation finding; Field is "values.<key>"
// (or "note", "scope").
type SettingsProblem struct {
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

// KeyIndex maps catalog keys by name.
func KeyIndex(keys []SettingKey) map[string]SettingKey {
	m := make(map[string]SettingKey, len(keys))
	for _, k := range keys {
		m[k.Key] = k
	}
	return m
}

// CheckValue validates and canonicalizes one value for k.
func (k SettingKey) CheckValue(raw json.RawMessage) (json.RawMessage, error) {
	bad := func(format string, a ...any) error {
		return Errorf(CodeInvalidArgument, format, a...).WithField("values." + k.Key)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, bad("malformed JSON value")
	}
	if v == nil {
		return nil, bad("null is not a value; remove the key to use the default")
	}
	switch k.Type {
	case SettingInt:
		n, ok := v.(json.Number)
		if !ok {
			return nil, bad("must be an integer")
		}
		x, err := n.Int64()
		if err != nil {
			return nil, bad("must be an integer")
		}
		if (k.Min != nil && x < *k.Min) || (k.Max != nil && x > *k.Max) {
			return nil, bad("must be %s", bounds(k))
		}
		return json.Marshal(x)
	case SettingBool:
		b, ok := v.(bool)
		if !ok {
			return nil, bad("must be true or false")
		}
		return json.Marshal(b)
	case SettingString, SettingEnum, SettingURL, SettingSecretRef:
		s, ok := v.(string)
		if !ok {
			return nil, bad("must be a string")
		}
		s = strings.TrimSpace(s)
		switch k.Type {
		case SettingEnum:
			if !slices.Contains(k.Options, s) {
				return nil, bad("must be one of %s", strings.Join(k.Options, ", "))
			}
		case SettingURL:
			u, err := url.Parse(s)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return nil, bad("must be an absolute http(s) URL")
			}
		case SettingSecretRef:
			if err := ValidateID(s, PrefixStoredCredential); err != nil {
				return nil, bad("must be a stored credential ID (scred_...), never the secret itself")
			}
		default:
			max := k.MaxLen
			if max == 0 {
				max = 256
			}
			if !validText(s, max) {
				return nil, bad("must be at most %d printable characters", max)
			}
			if k.Ref != "" && s != "" {
				if p := settingRefPrefixes[k.Ref]; ValidateID(s, p) != nil {
					return nil, bad("must be the ID of a %s (%s_...), or empty", strings.ReplaceAll(k.Ref, "_", " "), p)
				}
			}
		}
		return json.Marshal(s)
	case SettingCIDRList:
		arr, ok := v.([]any)
		if !ok {
			return nil, bad("must be a list of CIDR networks")
		}
		if k.MaxItems > 0 && len(arr) > k.MaxItems {
			return nil, bad("at most %d networks", k.MaxItems)
		}
		out := make([]string, 0, len(arr))
		for _, x := range arr {
			s, ok := x.(string)
			if !ok {
				return nil, bad("must be a list of CIDR networks")
			}
			ps, err := ParseOriginNetworks([]string{s})
			if err != nil {
				return nil, bad("network %q: want CIDR such as 10.0.0.0/8", s)
			}
			if p := ps[0].String(); !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
		return json.Marshal(out)
	case SettingDuration, SettingText, SettingStringList, SettingObjectList:
		return k.checkST2(v)
	}
	return nil, bad("unsupported type %s", k.Type)
}

func bounds(k SettingKey) string {
	switch {
	case k.Min != nil && k.Max != nil:
		return fmt.Sprintf("%d-%d", *k.Min, *k.Max)
	case k.Min != nil:
		return fmt.Sprintf("at least %d", *k.Min)
	case k.Max != nil:
		return fmt.Sprintf("at most %d", *k.Max)
	}
	return "an integer"
}

// Problems checks d against the catalog: every error (refused) and
// warning. Values are canonicalized in place.
func (d *SettingsDocument) Problems(keys []SettingKey) (errs, warns []SettingsProblem) {
	idx := KeyIndex(keys)
	if d.Scope != SettingsScopeCluster {
		errs = append(errs, SettingsProblem{"scope", "only the cluster scope has a document"})
	}
	names := make([]string, 0, len(d.Values))
	for n := range d.Values {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		// A client holding a document from before the upgrade may still
		// send a retired key (card PD6): it is dropped with a warning,
		// never refused.
		if RetiredSettingKeys[n] {
			delete(d.Values, n)
			warns = append(warns, SettingsProblem{"values." + n, "retired setting, ignored: the controller never needs a callback URL"})
			continue
		}
		k, ok := idx[n]
		if !ok || k.Scope != d.Scope {
			errs = append(errs, SettingsProblem{"values." + n, "unknown setting"})
			continue
		}
		c, err := k.CheckValue(d.Values[n])
		if err != nil {
			f := "values." + n
			if e, ok := err.(*Error); ok && e.Field != "" {
				f = e.Field
			}
			errs = append(errs, SettingsProblem{f, err.(*Error).Message})
			continue
		}
		d.Values[n] = c
		if k.Type == SettingCIDRList && string(c) != "[]" {
			var nets []string
			_ = json.Unmarshal(c, &nets)
			for _, s := range nets {
				if s == "0.0.0.0/0" || s == "::/0" {
					warns = append(warns, SettingsProblem{"values." + n, s + " allows every address, including loopback and link-local"})
				}
			}
		}
	}
	if !validText(d.Note, 256) {
		errs = append(errs, SettingsProblem{"note", "must be at most 256 printable characters"})
	}
	return errs, warns
}

// Validate checks d (the first error) and canonicalizes values.
func (d *SettingsDocument) Validate(keys []SettingKey) error {
	if err := CheckSchema(d.Schema, SchemaSettingsDocument); err != nil {
		return err
	}
	if errs, _ := d.Problems(keys); len(errs) > 0 {
		return NewError(CodeInvalidArgument, errs[0].Field+": "+errs[0].Message).WithField(errs[0].Field)
	}
	return nil
}

// SettingsChange is one key a change sets differently (From/To absent:
// the default).
type SettingsChange struct {
	Key  string          `json:"key"`
	From json.RawMessage `json:"from,omitempty"`
	To   json.RawMessage `json:"to,omitempty"`
}

// DiffSettings lists the keys whose values differ between a and b.
func DiffSettings(a, b map[string]json.RawMessage) []SettingsChange {
	seen := map[string]bool{}
	for k := range a {
		seen[k] = true
	}
	for k := range b {
		seen[k] = true
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	out := []SettingsChange{}
	for _, k := range names {
		if !bytes.Equal(a[k], b[k]) {
			out = append(out, SettingsChange{Key: k, From: a[k], To: b[k]})
		}
	}
	return out
}

// SettingsSummary renders changes for revision summaries and audit events.
func SettingsSummary(changes []SettingsChange) string {
	if len(changes) == 0 {
		return "no value changes"
	}
	parts := make([]string, len(changes))
	for i, c := range changes {
		from, to := string(c.From), string(c.To)
		if from == "" {
			from = "default"
		}
		if to == "" {
			to = "default"
		}
		parts[i] = c.Key + " " + from + "→" + to
	}
	return strings.Join(parts, ", ")
}

// SettingValue is one key's effective value in a view.
type SettingValue struct {
	Key    string          `json:"key"`
	Value  json.RawMessage `json:"value"`
	Source string          `json:"source"` // SettingSource*
	// FileValue is the configuration file's value of FileKey, when set;
	// FileShadowed: it differs from the effective value (the file is a
	// seed only once imported).
	FileValue    json.RawMessage `json:"file_value,omitempty"`
	FileShadowed bool            `json:"file_shadowed,omitempty"`
}

// SettingsNode is one approved node's progress with the current revision
// (states as for transport settings).
type SettingsNode = TransportNode

// SettingsCounts counts nodes per state.
type SettingsCounts = TransportCounts

// Settings is the view (eridian.settings/v1).
type Settings struct {
	Schema    string             `json:"schema"`
	Scope     string             `json:"scope"`
	Current   SettingsDocument   `json:"current"`
	Effective []SettingValue     `json:"effective"`
	History   []SettingsDocument `json:"history"`
	// Imported are the keys already imported from the file (seed-only).
	Imported []string       `json:"imported"`
	Counts   SettingsCounts `json:"counts"`
	Nodes    []SettingsNode `json:"nodes"`
	// Suggested are values the console offers for unset keys (card ST2).
	// Empty since the callback URLs were retired (cards PD2, PD4).
	Suggested map[string]json.RawMessage `json:"suggested,omitempty"`
}

// SettingsValidation answers a proposed document
// (eridian.settings_validation/v1). Nothing is stored.
type SettingsValidation struct {
	Schema       string            `json:"schema"`
	Valid        bool              `json:"valid"`
	Errors       []SettingsProblem `json:"errors"`
	Warnings     []SettingsProblem `json:"warnings"`
	Changes      []SettingsChange  `json:"changes"`
	BaseRevision uint64            `json:"base_revision"`
	Targets      int               `json:"targets"`
	Offline      int               `json:"offline"`
}

// SettingsRollback re-applies an earlier version
// (eridian.settings_rollback/v1) as a new revision.
type SettingsRollback struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"` // 0: built-in defaults (empty document)
	Note     string `json:"note,omitempty"`
	// Reauth as for SettingsDocument.Reauth (card ST2).
	Reauth *CredentialReauth `json:"reauth,omitempty"`
}

// Validate checks SettingsRollback invariants.
func (r *SettingsRollback) Validate() error {
	if err := CheckSchema(r.Schema, SchemaSettingsRollback); err != nil {
		return err
	}
	if !validText(r.Note, 256) {
		return NewError(CodeInvalidArgument, "note must be at most 256 printable characters").WithField("note")
	}
	return nil
}

// NodeClusterSettings is what approved nodes get in
// ClusterSnapshot.settings: the cluster document revision and the values
// of keys applying to nodes. Absent until the document exists.
type NodeClusterSettings struct {
	Revision uint64                     `json:"revision"`
	Values   map[string]json.RawMessage `json:"values,omitempty"`
}

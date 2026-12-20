package v1

import (
	"bytes"
	"encoding/json"
	"regexp"
	"time"
)

// Stored credentials (internal/secrets): secret material entered in the
// console and kept on the controller for a consumer feature (cloud
// accounts first; later SMTP, ACME accounts, remote-enroll SSH/WinRM,
// bucket origins, MCP). Each entry has a kind ("cloud.aws", "smtp", ...)
// whose consumer validates the data, may test it and decides whether an
// entry is in use. The data is write-only: it is encrypted at rest in an
// owner-only file and never returned, logged or put in events. Creating or
// rotating needs a fresh password (and MFA code when enabled).

// Stored-credential schemas.
const (
	SchemaStoredCredential         = "eridian.stored_credential/v1"
	SchemaStoredCredentialRequest  = "eridian.stored_credential_request/v1"
	SchemaStoredCredentialRotation = "eridian.stored_credential_rotation/v1"
	SchemaStoredCredentialTest     = "eridian.stored_credential_test/v1"
	SchemaCredentialCheck          = "eridian.credential_check/v1"
	// v32: non-secret settings kept inside the sealed data.
	SchemaCredentialOptions       = "eridian.credential_options/v1"
	SchemaCredentialOptionsUpdate = "eridian.credential_options_update/v1"
)

// ResourceStoredCredential is the metadata resource (ID scred_...).
const ResourceStoredCredential ResourceKind = "stored_credential"

// PrefixStoredCredential identifies stored credentials.
const PrefixStoredCredential = "scred"

// MaxStoredCredentialData bounds the write-only data of one entry.
const MaxStoredCredentialData = 32 << 10

var credentialKindRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,31}(\.[a-z0-9_]{1,32}){0,3}$`)

// ValidCredentialKind reports whether k is a well-formed kind name.
func ValidCredentialKind(k string) bool { return credentialKindRe.MatchString(k) }

// StoredCredential describes an entry (GET /api/v1/credentials). It never
// carries secret material.
type StoredCredential struct {
	Schema    string     `json:"schema"`
	ID        string     `json:"id"`
	Revision  uint64     `json:"revision"`
	Kind      string     `json:"kind"`
	Name      string     `json:"name"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	RotatedAt *time.Time `json:"rotated_at,omitempty"`
	// OptionsUpdatedAt is the last change of the entry's non-secret
	// options (v32; PATCH /api/v1/credentials/{id}/options).
	OptionsUpdatedAt *time.Time `json:"options_updated_at,omitempty"`
	// UsedBy counts consumer resources referencing the entry (derived).
	UsedBy int `json:"used_by"`
}

// CredentialOptions are the non-secret settings stored inside an entry's
// sealed data (v32; GET/PATCH /api/v1/credentials/{id}/options). Options
// is kind-specific (cloud.azure: CloudAzureOptions) and never carries
// secret fields. Revision is the entry's revision (ETag).
type CredentialOptions struct {
	Schema           string          `json:"schema"`
	ID               string          `json:"id"`
	Kind             string          `json:"kind"`
	Revision         uint64          `json:"revision"`
	Options          json.RawMessage `json:"options"`
	OptionsUpdatedAt *time.Time      `json:"options_updated_at,omitempty"`
	// Changed names the options an update changed (update replies only).
	Changed []string `json:"changed,omitempty"`
}

// CredentialOptionsUpdate merges options into an entry without its secret
// (PATCH /api/v1/credentials/{id}/options, If-Match). Fields present in
// Options replace the stored value; absent fields stay. Secret fields are
// refused. No re-authentication: nothing secret is read or written by the
// caller.
type CredentialOptionsUpdate struct {
	Schema  string          `json:"schema"`
	Options json.RawMessage `json:"options"`
}

// Validate checks CredentialOptionsUpdate invariants (not the options,
// which are the kind's).
func (r *CredentialOptionsUpdate) Validate() error {
	if err := CheckSchema(r.Schema, SchemaCredentialOptionsUpdate); err != nil {
		return err
	}
	t := bytes.TrimSpace(r.Options)
	if len(t) == 0 || t[0] != '{' || !json.Valid(t) {
		return NewError(CodeInvalidArgument, "options must be a JSON object").WithField("options")
	}
	if len(t) > MaxStoredCredentialData {
		return NewError(CodeInvalidArgument, "options are larger than 32 KiB").WithField("options")
	}
	return nil
}

// CredentialReauth confirms the signed-in user for create and rotate:
// current password, plus a TOTP or recovery code when MFA is on.
type CredentialReauth struct {
	Password string `json:"password"`
	Code     string `json:"code,omitempty"`
}

// StoredCredentialRequest creates an entry (POST /api/v1/credentials).
// Data is kind-specific JSON; with Test the kind's check must pass first.
type StoredCredentialRequest struct {
	Schema string          `json:"schema"`
	Kind   string          `json:"kind"`
	Name   string          `json:"name"`
	Data   json.RawMessage `json:"data"`
	CredentialReauth
}

// Validate checks StoredCredentialRequest invariants (not the data, which
// is the kind's).
func (r *StoredCredentialRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaStoredCredentialRequest); err != nil {
		return err
	}
	if !ValidCredentialKind(r.Kind) {
		return NewError(CodeInvalidArgument, "kind must name a credential kind such as cloud.aws").WithField("kind")
	}
	if err := validateDisplayName("name", r.Name); err != nil {
		return err
	}
	return validData(r.Data)
}

// StoredCredentialRotation replaces an entry's data
// (POST /api/v1/credentials/{id}/rotate, If-Match).
type StoredCredentialRotation struct {
	Schema string          `json:"schema"`
	Data   json.RawMessage `json:"data"`
	CredentialReauth
}

// Validate checks StoredCredentialRotation invariants.
func (r *StoredCredentialRotation) Validate() error {
	if err := CheckSchema(r.Schema, SchemaStoredCredentialRotation); err != nil {
		return err
	}
	return validData(r.Data)
}

// StoredCredentialTest runs a kind's check on data without storing it
// (POST /api/v1/credentials/test -> CredentialCheck).
type StoredCredentialTest struct {
	Schema string          `json:"schema"`
	Kind   string          `json:"kind"`
	Data   json.RawMessage `json:"data"`
}

// Validate checks StoredCredentialTest invariants.
func (r *StoredCredentialTest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaStoredCredentialTest); err != nil {
		return err
	}
	if !ValidCredentialKind(r.Kind) {
		return NewError(CodeInvalidArgument, "kind must name a credential kind such as cloud.aws").WithField("kind")
	}
	return validData(r.Data)
}

func validData(d json.RawMessage) error {
	t := bytes.TrimSpace(d)
	if len(t) == 0 || t[0] != '{' || !json.Valid(t) {
		return NewError(CodeInvalidArgument, "data must be a JSON object").WithField("data")
	}
	if len(t) > MaxStoredCredentialData {
		return NewError(CodeInvalidArgument, "data is larger than 32 KiB").WithField("data")
	}
	return nil
}

// CredentialCheck is the outcome of a kind's check (Test connection).
// Account names what the material reaches (AWS account, Azure
// subscription, GCP project, mail server ...). Never secret.
type CredentialCheck struct {
	Schema    string    `json:"schema"`
	CheckedAt time.Time `json:"checked_at"`
	OK        bool      `json:"ok"`
	Account   string    `json:"account,omitempty"`
	Missing   []string  `json:"missing,omitempty"`
	// Unverified lists permissions the check could not confirm (v30).
	Unverified []string `json:"unverified,omitempty"`
	ErrorCode  Code     `json:"error_code,omitempty"`
	Error      string   `json:"error,omitempty"`
	// Field names the data field a failure is about ("data.regions" ...;
	// v28) so forms can show it next to the input.
	Field string `json:"field,omitempty"`
	// Help adds per-item guidance to Missing entries (v28).
	Help []CloudAccessHelp `json:"help,omitempty"`
}

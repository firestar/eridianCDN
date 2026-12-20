package v1

import (
	"fmt"
	"strings"
	"time"
)

// Stored origin credentials (card ST3, contract v33). USER DECISION
// 2026-12-20 reverses card 26's "secrets never on the controller":
// object-storage keys for proxy origins may be stored encrypted on the
// controller as stored credentials of kind CredentialKindOriginS3
// (internal/secrets) and are pushed over the mutual-TLS control connection
// only to edges serving a service that references them.
//
// A service endpoint's credential_ref names either a stored credential
// (its scred_ ID) or a name. A name resolves to the stored origin.s3
// credential with that name, when one exists (an imported file
// credential), else to the edge's own edge.origin_credentials file.
//
// Snapshots carry only NodeOriginCredential references (ID, name,
// revision): snapshots are persisted on nodes. The edge fetches the
// material (POST /control/v1/origin-credentials, OriginCredentialFetch ->
// OriginCredentialBundle) whenever the references change, holds it in
// memory only and forgets it when the reference leaves its snapshot
// (service or membership removed, credential deleted). The controller
// answers only references in the edge's current snapshot.
//
// Import from edge: edges report the names of their file credentials
// (Heartbeat.config.origin_credential_names). An operator asks one edge
// to upload a name (POST /api/v1/origin-credentials/import, re-auth);
// the edge's next snapshot lists it in CredentialUploads and the edge
// posts the file's keys (POST /control/v1/origin-credentials/upload,
// OriginCredentialUpload); the controller stores them as an origin.s3
// credential with that name.

// Origin credential schemas.
const (
	SchemaOriginCredentialFetch  = "eridian.origin_credential_fetch/v1"
	SchemaOriginCredentialBundle = "eridian.origin_credential_bundle/v1"
	SchemaOriginCredentialUpload = "eridian.origin_credential_upload/v1"
	SchemaOriginCredentialImport = "eridian.origin_credential_import/v1"
	SchemaOriginCredentialList   = "eridian.origin_credential_list/v1"
)

// MaxNodeOriginCredentials bounds the references in one snapshot.
const MaxNodeOriginCredentials = 256

// NodeOriginCredential references a stored origin credential in a
// snapshot (never secret). Revision changes on rotation.
type NodeOriginCredential struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Revision uint64 `json:"revision"`
}

// IsStoredCredentialRef reports whether a credential_ref names a stored
// credential by ID.
func IsStoredCredentialRef(ref string) bool {
	return strings.HasPrefix(ref, PrefixStoredCredential+"_") && ValidateID(ref, PrefixStoredCredential) == nil
}

func validateNodeOriginCredentials(refs []NodeOriginCredential, uploads []string) error {
	if len(refs) > MaxNodeOriginCredentials {
		return Errorf(CodeInvalidArgument, "at most %d origin credentials", MaxNodeOriginCredentials).WithField("origin_credentials")
	}
	seen := map[string]bool{}
	for i, r := range refs {
		f := fmt.Sprintf("origin_credentials[%d]", i)
		if ValidateID(r.ID, PrefixStoredCredential) != nil || seen[r.ID] {
			return NewError(CodeInvalidArgument, "invalid or duplicate stored credential ID").WithField(f + ".id")
		}
		seen[r.ID] = true
		if !validText(r.Name, 128) || r.Revision == 0 {
			return NewError(CodeInvalidArgument, "invalid origin credential reference").WithField(f)
		}
	}
	if len(uploads) > maxReportedCredNames {
		return NewError(CodeInvalidArgument, "too many credential uploads").WithField("credential_uploads")
	}
	for i, n := range uploads {
		if len(n) > maxCredentialRef || !credentialRefRe.MatchString(n) {
			return NewError(CodeInvalidArgument, "invalid credential name").WithField(fmt.Sprintf("credential_uploads[%d]", i))
		}
	}
	return nil
}

// OriginCredentialFetch asks for the material of referenced credentials
// (edge -> controller, mutual TLS).
type OriginCredentialFetch struct {
	Schema string   `json:"schema"`
	IDs    []string `json:"ids"`
}

// Validate checks OriginCredentialFetch invariants.
func (f *OriginCredentialFetch) Validate() error {
	if err := CheckSchema(f.Schema, SchemaOriginCredentialFetch); err != nil {
		return err
	}
	if len(f.IDs) == 0 || len(f.IDs) > MaxNodeOriginCredentials {
		return Errorf(CodeInvalidArgument, "ids: 1-%d", MaxNodeOriginCredentials).WithField("ids")
	}
	for i, id := range f.IDs {
		if ValidateID(id, PrefixStoredCredential) != nil {
			return NewError(CodeInvalidArgument, "invalid stored credential ID").WithField(fmt.Sprintf("ids[%d]", i))
		}
	}
	return nil
}

// OriginKeys are object-storage keys (secret).
type OriginKeys struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token,omitempty"`
}

// Valid reports whether the required keys are set.
func (k OriginKeys) Valid() bool {
	return strings.TrimSpace(k.AccessKeyID) != "" && strings.TrimSpace(k.SecretAccessKey) != "" &&
		len(k.AccessKeyID) <= 1024 && len(k.SecretAccessKey) <= 4096 && len(k.SessionToken) <= 8192
}

// OriginCredentialMaterial is one credential's keys in a bundle.
type OriginCredentialMaterial struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Revision uint64 `json:"revision"`
	OriginKeys
}

// OriginCredentialBundle answers a fetch (secret; never logged or
// persisted). Missing lists requested IDs the edge may not have (not in
// its snapshot, deleted or of another kind).
type OriginCredentialBundle struct {
	Schema      string                     `json:"schema"`
	Credentials []OriginCredentialMaterial `json:"credentials"`
	Missing     []string                   `json:"missing,omitempty"`
}

// OriginCredentialUpload carries a file credential an edge was asked to
// upload (edge -> controller, mutual TLS).
type OriginCredentialUpload struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	OriginKeys
}

// Validate checks OriginCredentialUpload invariants (never echoes keys).
func (u *OriginCredentialUpload) Validate() error {
	if err := CheckSchema(u.Schema, SchemaOriginCredentialUpload); err != nil {
		return err
	}
	if len(u.Name) > maxCredentialRef || !credentialRefRe.MatchString(u.Name) {
		return NewError(CodeInvalidArgument, "invalid credential name").WithField("name")
	}
	if !u.OriginKeys.Valid() {
		return NewError(CodeInvalidArgument, "access_key_id and secret_access_key are required").WithField("access_key_id")
	}
	return nil
}

// OriginCredentialImport asks one edge to upload its file credential Name
// (POST /api/v1/origin-credentials/import; re-authentication required).
type OriginCredentialImport struct {
	Schema string `json:"schema"`
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	CredentialReauth
}

// Validate checks OriginCredentialImport invariants.
func (r *OriginCredentialImport) Validate() error {
	if err := CheckSchema(r.Schema, SchemaOriginCredentialImport); err != nil {
		return err
	}
	if err := ValidateID(r.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if len(r.Name) > maxCredentialRef || !credentialRefRe.MatchString(r.Name) {
		return NewError(CodeInvalidArgument, "name: lowercase letters, digits, '.', '_' and '-'").WithField("name")
	}
	return nil
}

// Import states.
const (
	OriginImportPending = "pending" // waiting for the edge to upload
	OriginImportDone    = "done"
	OriginImportFailed  = "failed"
)

// OriginCredentialImportState is one import request's progress.
type OriginCredentialImportState struct {
	NodeID       string    `json:"node_id"`
	Name         string    `json:"name"`
	State        string    `json:"state"`
	Error        string    `json:"error,omitempty"`
	CredentialID string    `json:"credential_id,omitempty"`
	RequestedBy  string    `json:"requested_by"`
	RequestedAt  time.Time `json:"requested_at"`
}

// OriginCredentialInfo describes one stored origin.s3 credential for the
// console and MCP (metadata only, never keys).
type OriginCredentialInfo struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Revision  uint64     `json:"revision"`
	CreatedAt time.Time  `json:"created_at"`
	RotatedAt *time.Time `json:"rotated_at,omitempty"`
	// Services reference it (by ID or by name); Edges are the edges it is
	// delivered to.
	Services []string `json:"services"`
	Edges    []string `json:"edges"`
}

// EdgeFileCredentials lists the file credential names one edge reports.
type EdgeFileCredentials struct {
	NodeID string   `json:"node_id"`
	Names  []string `json:"names"`
}

// OriginCredentialList is GET /api/v1/origin-credentials/stored
// (eridian.origin_credential_list/v1).
type OriginCredentialList struct {
	Schema  string                        `json:"schema"`
	Stored  []OriginCredentialInfo        `json:"stored"`
	Files   []EdgeFileCredentials         `json:"files"`
	Imports []OriginCredentialImportState `json:"imports"`
}

package v1

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Share file upload (contract v45). An operator writes or deletes one file
// in a share through the controller: PUT/DELETE
// /api/v1/shares/{id}/files/{path...}. The controller never stores the
// content; it streams the request body to one writing member over that
// member's authenticated control link (mutual TLS, either reach mode): the
// member learns of the operation in its control response
// (ControlResponse.ShareFileOps, CapabilityShareFiles), pulls the bytes
// from the controller's node listener (ShareFileOpContentPath, SHA-256 in
// the HeaderShareFileSHA256 trailer), writes them atomically into its
// folder and posts the outcome (ShareFileOpResultPath). The member's
// inventory then picks the change up and replicates it like any local
// edit.

// Share file schemas.
const (
	SchemaShareFileUpload   = "eridian.share_file_upload/v1"    // PUT answer
	SchemaShareFileDelete   = "eridian.share_file_delete/v1"    // DELETE answer
	SchemaShareFileOpResult = "eridian.share_file_op_result/v1" // node -> controller
)

// Share file limits and names.
const (
	// SettingShareUploadMaxBytes is the cluster setting bounding one
	// upload; DefaultShareUploadMaxBytes its default, MaxShareUploadBytes
	// the hard maximum.
	SettingShareUploadMaxBytes       = "shares.upload_max_bytes"
	DefaultShareUploadMaxBytes int64 = 512 << 20
	MaxShareUploadBytes        int64 = 4 << 30
	// MaxMCPShareUploadBytes bounds an upload through MCP (base64 in a
	// tool call).
	MaxMCPShareUploadBytes = 8 << 20
	// MaxShareFileOps bounds the operations in one control response.
	MaxShareFileOps = 8
	// CapabilityShareFiles: the agent executes ControlResponse.ShareFileOps.
	CapabilityShareFiles = "share_files"
	// HeaderShareFileMtime optionally sets the file's modification time
	// (RFC 3339 or Unix seconds).
	HeaderShareFileMtime = "X-Eridian-Mtime"
	// HeaderShareFileSHA256 is the trailer of the content stream carrying
	// the hex SHA-256 the controller computed while streaming; an optional
	// request header on PUT that the upload must match.
	HeaderShareFileSHA256 = "X-Eridian-Sha256"
	// PrefixShareFileOp identifies share file operations (memory only).
	PrefixShareFileOp = "sfop"
)

func init() { idPrefixes[PrefixShareFileOp] = true }

// ShareFileOpContentPath and ShareFileOpResultPath are the node listener
// routes of one operation (mutual TLS, the operation's member only).
func ShareFileOpContentPath(id string) string { return "/node/v1/share-file-ops/" + id + "/content" }
func ShareFileOpResultPath(id string) string  { return "/node/v1/share-file-ops/" + id + "/result" }

// ShareFileUpload answers PUT /api/v1/shares/{id}/files/{path...}.
type ShareFileUpload struct {
	Schema       string `json:"schema"`
	ShareID      string `json:"share_id"`
	Path         string `json:"path"`
	MemberNodeID string `json:"member_node_id"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"` // hex
	// Replaced: a file existed at the path and was overwritten.
	Replaced bool `json:"replaced"`
}

// ShareFileDelete answers DELETE /api/v1/shares/{id}/files/{path...}.
type ShareFileDelete struct {
	Schema       string `json:"schema"`
	ShareID      string `json:"share_id"`
	Path         string `json:"path"`
	MemberNodeID string `json:"member_node_id"`
	Size         int64  `json:"size"` // of the removed file
}

// ShareFileOpKind is what a member does.
type ShareFileOpKind string

const (
	ShareFileOpUpload ShareFileOpKind = "upload"
	ShareFileOpDelete ShareFileOpKind = "delete"
)

// ShareFileOp is one operation for a member (ControlResponse.ShareFileOps).
type ShareFileOp struct {
	ID      string          `json:"id"`
	Kind    ShareFileOpKind `json:"kind"`
	ShareID string          `json:"share_id"`
	Path    string          `json:"path"`
	// Size is the upload's exact length.
	Size int64 `json:"size,omitempty"`
	// ModTime sets the written file's modification time (absent: now).
	ModTime *time.Time `json:"mtime,omitempty"`
	// NoReplace refuses to overwrite an existing file (If-None-Match: *).
	NoReplace bool `json:"no_replace,omitempty"`
}

// Validate checks ShareFileOp invariants.
func (o *ShareFileOp) Validate() error {
	if err := ValidateID(o.ID, PrefixShareFileOp); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(o.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if err := ValidateShareFilePath(o.Path); err != nil {
		return err.(*Error).WithField("path")
	}
	switch o.Kind {
	case ShareFileOpUpload:
		if o.Size < 0 || o.Size > MaxShareUploadBytes {
			return Errorf(CodeInvalidArgument, "size must be 0-%d", MaxShareUploadBytes).WithField("size")
		}
	case ShareFileOpDelete:
		if o.Size != 0 || o.NoReplace || o.ModTime != nil {
			return NewError(CodeInvalidArgument, "delete carries no size, mtime or no_replace").WithField("kind")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown kind %q", o.Kind).WithField("kind")
	}
	return nil
}

func validateShareFileOps(ops []ShareFileOp) error {
	if len(ops) > MaxShareFileOps {
		return Errorf(CodeInvalidArgument, "at most %d share file operations", MaxShareFileOps).WithField("share_file_ops")
	}
	for i := range ops {
		if err := ops[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("share_file_ops[%d].%s", i, e.Field))
		}
	}
	return nil
}

// ShareFileOpResult is a member's outcome of one operation, posted to
// ShareFileOpResultPath (eridian.share_file_op_result/v1).
type ShareFileOpResult struct {
	Schema string `json:"schema"`
	ID     string `json:"id"`
	// Code is empty on success, else the error code (Message says why).
	Code    Code   `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256,omitempty"` // hex, uploads
	// Replaced (upload): a file existed and was overwritten.
	Replaced bool `json:"replaced,omitempty"`
}

var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Validate checks ShareFileOpResult invariants.
func (r *ShareFileOpResult) Validate() error {
	if err := CheckSchema(r.Schema, SchemaShareFileOpResult); err != nil {
		return err
	}
	if err := ValidateID(r.ID, PrefixShareFileOp); err != nil {
		return err.(*Error).WithField("id")
	}
	if r.Code != "" && !r.Code.Known() {
		return Errorf(CodeInvalidArgument, "unknown code %q", r.Code).WithField("code")
	}
	if !validText(r.Message, maxMessageLen) {
		return Errorf(CodeInvalidArgument, "message must be at most %d printable bytes", maxMessageLen).WithField("message")
	}
	if r.Size < 0 {
		return NewError(CodeInvalidArgument, "size must not be negative").WithField("size")
	}
	if r.SHA256 != "" && !sha256HexRe.MatchString(r.SHA256) {
		return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField("sha256")
	}
	return nil
}

// ValidShareSHA256 reports whether s is 64 lowercase hex digits.
func ValidShareSHA256(s string) bool { return sha256HexRe.MatchString(s) }

// shareInternalPrefix starts names that belong to Eridian's own state in a
// share folder (inventory.IsInternalName), compared case-insensitively.
const shareInternalPrefix = ".eridian"

// ValidateShareFilePath checks a path operators may write in a share:
// ValidatePath (canonical, relative, portable on every platform) and no
// segment that names Eridian's own state (.eridian*: partial transfers,
// retained versions, caches), which is never indexed or replicated.
func ValidateShareFilePath(p string) error {
	if err := ValidatePath(p); err != nil {
		return err
	}
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(strings.ToLower(seg), shareInternalPrefix) {
			return Errorf(CodeInvalidArgument, "path %q uses the reserved name %q (.eridian*)", p, seg)
		}
	}
	return nil
}

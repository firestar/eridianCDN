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
//
// Contract v46 adds the reverse: GET .../file-list pages through every
// current file (list) and GET .../files/{path...} downloads one (stat on
// the members to find who holds the current version, then read: the member
// PUTs the bytes to ShareFileOpContentPath and the controller passes them
// straight on to the caller).

// Share file schemas.
const (
	SchemaShareFileUpload   = "eridian.share_file_upload/v1"    // PUT answer
	SchemaShareFileDelete   = "eridian.share_file_delete/v1"    // DELETE answer
	SchemaShareFileOpResult = "eridian.share_file_op_result/v1" // node -> controller
	SchemaShareFileList     = "eridian.share_file_list/v1"      // GET .../file-list (v46)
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
	// CapabilityShareFileRead: the agent also executes list, stat and read
	// operations (contract v46). They are never sent to other agents, whose
	// control response validation would refuse the kinds.
	CapabilityShareFileRead = "share_file_read"
	// DefaultShareFileListPage and MaxShareFileListPage bound one page of
	// GET .../file-list.
	DefaultShareFileListPage = 100
	MaxShareFileListPage     = 1000
	// MaxShareFileOpResultBytes bounds a member's posted outcome (a list
	// page; members stop at half of it).
	MaxShareFileOpResultBytes = 2 << 20
	// MaxMCPShareReadBytes bounds a file read through MCP: the content
	// becomes part of a model's context.
	MaxMCPShareReadBytes = 1 << 20
	// HeaderShareFileMtime optionally sets the file's modification time
	// (RFC 3339 or Unix seconds).
	HeaderShareFileMtime = "X-Eridian-Mtime"
	// HeaderShareFileSHA256 is the trailer of the content stream carrying
	// the hex SHA-256 the controller computed while streaming; an optional
	// request header on PUT that the upload must match.
	HeaderShareFileSHA256 = "X-Eridian-Sha256"
	// HeaderShareFileMember names the member a download came from.
	HeaderShareFileMember = "X-Eridian-Member"
	// HeaderShareFileNotAsked, on a download or HEAD, counts the share's
	// members that could not be asked about the file (offline, agent too
	// old, no answer): one of them may hold a newer version. Absent when
	// every member answered.
	HeaderShareFileNotAsked = "X-Eridian-Members-Not-Asked"
	// MinShareDownloadRate is the average rate (bytes per second) a
	// download through the controller must reach once its grace period is
	// over; slower ones are ended.
	MinShareDownloadRate = 8 << 10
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
	// Contract v46, only for agents advertising CapabilityShareFileRead:
	// list a page of the member's index, look one path up in it, and send
	// one file's bytes (PUT ShareFileOpContentPath).
	ShareFileOpList ShareFileOpKind = "list"
	ShareFileOpStat ShareFileOpKind = "stat"
	ShareFileOpRead ShareFileOpKind = "read"
)

// Reads reports whether k belongs to CapabilityShareFileRead.
func (k ShareFileOpKind) Reads() bool {
	return k == ShareFileOpList || k == ShareFileOpStat || k == ShareFileOpRead
}

// ShareFileOp is one operation for a member (ControlResponse.ShareFileOps).
type ShareFileOp struct {
	ID      string          `json:"id"`
	Kind    ShareFileOpKind `json:"kind"`
	ShareID string          `json:"share_id"`
	Path    string          `json:"path"`
	// Size is the upload's exact length; for a read the size the file must
	// still have.
	Size int64 `json:"size,omitempty"`
	// ModTime sets the written file's modification time (absent: now).
	ModTime *time.Time `json:"mtime,omitempty"`
	// NoReplace refuses to overwrite an existing file (If-None-Match: *).
	NoReplace bool `json:"no_replace,omitempty"`
	// SHA256 (read) is the hex hash the file must still have.
	SHA256 string `json:"sha256,omitempty"`
	// Folder, After, Limit and Tombstones (list): only paths below Folder,
	// the page after path After, its length, and deleted paths too.
	Folder     string `json:"folder,omitempty"`
	After      string `json:"after,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Tombstones bool   `json:"tombstones,omitempty"`
}

// Validate checks ShareFileOp invariants.
func (o *ShareFileOp) Validate() error {
	if err := ValidateID(o.ID, PrefixShareFileOp); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(o.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if o.Kind != ShareFileOpList {
		if err := ValidateShareFilePath(o.Path); err != nil {
			return err.(*Error).WithField("path")
		}
		if o.Folder != "" || o.After != "" || o.Limit != 0 || o.Tombstones {
			return NewError(CodeInvalidArgument, "folder, after, limit and tombstones belong to list").WithField("kind")
		}
	}
	if o.SHA256 != "" && o.Kind != ShareFileOpRead {
		return NewError(CodeInvalidArgument, "sha256 belongs to read").WithField("sha256")
	}
	switch o.Kind {
	case ShareFileOpList:
		if o.Path != "" || o.Size != 0 || o.NoReplace || o.ModTime != nil {
			return NewError(CodeInvalidArgument, "list carries no path, size, mtime or no_replace").WithField("kind")
		}
		if err := ValidateShareFileList(o.Folder, o.After, o.Limit); err != nil {
			return err
		}
	case ShareFileOpStat:
		if o.Size != 0 || o.NoReplace || o.ModTime != nil {
			return NewError(CodeInvalidArgument, "stat carries no size, mtime or no_replace").WithField("kind")
		}
	case ShareFileOpRead:
		if o.Size < 0 || !ValidShareSHA256(o.SHA256) || o.NoReplace || o.ModTime != nil {
			return NewError(CodeInvalidArgument, "read needs the file's size and sha256").WithField("kind")
		}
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

// ValidateShareFileList checks a list request's folder, cursor and page.
func ValidateShareFileList(folder, after string, limit int) error {
	if folder != "" {
		if err := ValidateShareFilePath(folder); err != nil {
			return err.(*Error).WithField("folder")
		}
	}
	if after != "" {
		if err := ValidatePath(after); err != nil {
			return NewError(CodeInvalidArgument, "after must be the next_cursor of a previous page").WithField("after")
		}
	}
	if limit < 1 || limit > MaxShareFileListPage {
		return Errorf(CodeInvalidArgument, "limit must be 1-%d", MaxShareFileListPage).WithField("limit")
	}
	return nil
}

// ShareFileEntry is one file as a member's index has it.
type ShareFileEntry struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime,omitzero"`
	SHA256  string    `json:"sha256,omitempty"` // hex
	// Version and Deleted travel between member and controller only.
	Version VersionVector `json:"version,omitempty"`
	Deleted bool          `json:"deleted,omitempty"`
}

func (e *ShareFileEntry) validate() error {
	if err := ValidatePath(e.Path); err != nil {
		return err
	}
	if e.Size < 0 || (!e.Deleted && !ValidShareSHA256(e.SHA256)) {
		return Errorf(CodeInvalidArgument, "file %q needs a size and sha256", e.Path)
	}
	return e.Version.Validate()
}

// ShareFileList is a page of a share's current files in path order
// (eridian.share_file_list/v1, GET /api/v1/shares/{id}/file-list), read
// live from member indexes: from one member holding the whole share, or
// merged over the members when copies are placed on some of them.
type ShareFileList struct {
	Schema  string           `json:"schema"`
	ShareID string           `json:"share_id"`
	Folder  string           `json:"folder,omitempty"`
	Items   []ShareFileEntry `json:"items"`
	// NextCursor is passed back as after; a page may be short or empty and
	// still have one.
	NextCursor string `json:"next_cursor,omitempty"`
	// Members answered this page. Partial: the page was merged and members
	// in Skipped could not be asked, so files only they hold are missing.
	Members []string            `json:"members"`
	Partial bool                `json:"partial"`
	Skipped []ShareFileListSkip `json:"skipped,omitempty"`
}

// ShareFileListSkip is a member a merged page lacks.
type ShareFileListSkip struct {
	NodeID string `json:"node_id"`
	Reason string `json:"reason"`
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
	// Files (list, stat) are index entries; More: the list goes on after
	// the last one.
	Files []ShareFileEntry `json:"files,omitempty"`
	More  bool             `json:"more,omitempty"`
	// Whole (list): the member vouches that this page is the share's
	// complete current state there: it receives the share, is inside its
	// transfer window, followed every sending peer moments ago with no work
	// left, and hides no local edit in the page's range. Absent (also from
	// agents that do not know the field): other members must be asked too.
	Whole bool `json:"whole,omitempty"`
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
	if len(r.Files) > MaxShareFileListPage {
		return Errorf(CodeInvalidArgument, "at most %d files", MaxShareFileListPage).WithField("files")
	}
	for i := range r.Files {
		if err := r.Files[i].validate(); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("files[%d]", i))
		}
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

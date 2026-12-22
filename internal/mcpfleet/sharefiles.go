package mcpfleet

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Share file upload and delete (contract v45): PUT and DELETE
// /api/v1/shares/{id}/files/{path...}. MCP carries small files only
// (base64, apiv1.MaxMCPShareUploadBytes); the controller streams them to
// one writing member, which replicates them like a local edit.

// ShareFileToolNames are the tools of this file, in registration order.
var ShareFileToolNames = []string{"eridian_share_file_upload", "eridian_share_file_delete", "eridian_share_file_list", "eridian_share_file_read"}

// ShareFileUploadInput uploads one small file.
type ShareFileUploadInput struct {
	ShareID       string `json:"share_id" jsonschema:"the share (share_...)"`
	Path          string `json:"path" jsonschema:"share-relative path with / separators, e.g. site/index.html; no .., no absolute paths, no .eridian* names"`
	ContentBase64 string `json:"content_base64" jsonschema:"the file's bytes, standard base64; at most 8 MiB decoded (larger files: PUT the API route)"`
	Member        string `json:"member,omitempty" jsonschema:"writing member (node_...) to write on; default: the first online member whose role sends changes"`
	NoReplace     bool   `json:"no_replace,omitempty" jsonschema:"refuse when the path already exists (If-None-Match: *)"`
	ModTime       string `json:"mtime,omitempty" jsonschema:"modification time to set, RFC 3339; default: now"`
	Mode          string `json:"mode,omitempty"`
	Confirmation  string `json:"confirmation,omitempty"`
}

// ShareFileDeleteInput deletes one file.
type ShareFileDeleteInput struct {
	ShareID      string `json:"share_id" jsonschema:"the share (share_...)"`
	Path         string `json:"path" jsonschema:"share-relative path of the file"`
	Member       string `json:"member,omitempty" jsonschema:"writing member (node_...) to delete on; default: the first online member whose role sends changes"`
	Mode         string `json:"mode,omitempty"`
	Confirmation string `json:"confirmation,omitempty"`
}

// ShareFileImpact is what an upload or delete does.
type ShareFileImpact struct {
	ShareID string `json:"share_id"`
	Path    string `json:"path"`
	Member  string `json:"member" jsonschema:"the member that writes; \"\" = chosen by the controller"`
	Size    int64  `json:"size,omitempty" jsonschema:"bytes uploaded"`
	SHA256  string `json:"sha256,omitempty"`
	// Exists: the members reported a current version of the path.
	Exists bool `json:"exists" jsonschema:"members reported a current (not deleted) copy of the path"`
	// Members is how many members reported the path.
	Members int    `json:"members"`
	Change  string `json:"change"`
}

func (m *module) shareFiles(r *mcpserver.Registry) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_file_upload", Title: "Upload a file into a share", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Destructive: true,
		Description: "Write one small file (base64, at most 8 MiB) into a share through the controller: it streams the bytes to one " +
			"writing member (read_write or send_only, online, not paused), which writes them atomically and verifies the SHA-256; " +
			"replication then copies the file to the other members. Replacing an existing file is disruptive (every member's copy " +
			"changes). Preview first (default), then apply with the confirmation. Larger files: PUT /api/v1/shares/{id}/files/{path}.",
		Schema: func(in *jsonschema.Schema) {
			maxLen(in, 64, "share_id", "member", "mtime")
			maxLen(in, 4096, "path")
			maxLen(in, base64.StdEncoding.EncodedLen(apiv1.MaxMCPShareUploadBytes), "content_base64")
			modeSchema(in)
		},
	}, m.shareFileUpload)
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: "eridian_share_file_delete", Title: "Delete a file from a share", Group: mcpserver.GroupFleet, Permissions: writePerms,
		Destructive: true,
		Description: "Delete one file from a share through the controller: a writing member removes it and the deletion replicates " +
			"to every member (retained versions follow the share's retention). Disruptive: preview first (default), show it to the " +
			"user, then apply with the confirmation.",
		Schema: func(in *jsonschema.Schema) {
			maxLen(in, 64, "share_id", "member")
			maxLen(in, 4096, "path")
			modeSchema(in)
		},
	}, m.shareFileDelete)
	m.shareFileReads(r)
}

// filePath is the API path of a share file (each segment escaped).
func filePath(shareID, p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/api/v1/shares/" + esc(shareID) + "/files/" + strings.Join(segs, "/")
}

// fileState reads what members report about path.
func fileState(ctx context.Context, c *mcpserver.Call, shareID, p string) (exists bool, members int, err error) {
	var fs apiv1.ShareFiles
	if err := get(ctx, c, "/api/v1/shares/"+esc(shareID)+"/files", url.Values{"path": {p}}, &fs); err != nil {
		return false, 0, err
	}
	for _, f := range fs.Items {
		if f.Path == p {
			return !f.Deleted, f.Members, nil
		}
	}
	return false, 0, nil
}

func checkFileArgs(shareID, p, member string) error {
	if err := checkID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return err
	}
	if err := optID(member, apiv1.PrefixNode, "member"); err != nil {
		return err
	}
	if err := apiv1.ValidateShareFilePath(p); err != nil {
		return err.(*apiv1.Error).WithField("path")
	}
	return nil
}

func (m *module) shareFileUpload(ctx context.Context, c *mcpserver.Call, in ShareFileUploadInput) (ChangeResult[ShareFileImpact, apiv1.ShareFileUpload], error) {
	type R = ChangeResult[ShareFileImpact, apiv1.ShareFileUpload]
	const tool = "eridian_share_file_upload"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if err := checkFileArgs(in.ShareID, in.Path, in.Member); err != nil {
		return R{}, err
	}
	if base64.StdEncoding.DecodedLen(len(in.ContentBase64)) > apiv1.MaxMCPShareUploadBytes+2 {
		return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "content is larger than %d bytes; upload larger files through the API",
			apiv1.MaxMCPShareUploadBytes).WithField("content_base64")
	}
	data, err := base64.StdEncoding.DecodeString(in.ContentBase64)
	if err != nil {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "content_base64 is not standard base64").WithField("content_base64")
	}
	if len(data) > apiv1.MaxMCPShareUploadBytes {
		return R{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "content is %d bytes; MCP uploads are at most %d bytes", len(data),
			apiv1.MaxMCPShareUploadBytes).WithField("content_base64")
	}
	hdr := http.Header{}
	if in.ModTime != "" {
		t, err := time.Parse(time.RFC3339Nano, in.ModTime)
		if err != nil {
			return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "mtime must be RFC 3339").WithField("mtime")
		}
		hdr.Set(apiv1.HeaderShareFileMtime, t.UTC().Format(time.RFC3339Nano))
	}
	sum := sha256.Sum256(data)
	imp := ShareFileImpact{ShareID: in.ShareID, Path: in.Path, Member: in.Member, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	// The confirmation binds the content by its hash.
	key := struct {
		ShareID, Path, Member, SHA256, ModTime string
		NoReplace                              bool
	}{in.ShareID, in.Path, in.Member, imp.SHA256, in.ModTime, in.NoReplace}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	if imp.Exists, imp.Members, err = fileState(ctx, c, in.ShareID, in.Path); err != nil {
		return R{}, err
	}
	out := R{Mode: mode, RequiresConfirmation: true}
	switch {
	case imp.Exists && in.NoReplace:
		imp.Change = "none: the path exists and no_replace is set (the controller refuses with already_exists)"
	case imp.Exists:
		imp.Change = "replace the file on every member"
		out.Disruptive, out.DisruptiveReasons = true, []string{"an existing file is replaced on every member"}
	default:
		imp.Change = "create the file; replication copies it to every receiving member"
	}
	out.Impact = imp
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, nil, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if g == nil {
		if out.Disruptive {
			return R{}, errNeedConfirmation(out.DisruptiveReasons)
		}
		return R{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "apply needs the confirmation from a preview of exactly these arguments").
			WithField("confirmation")
	}
	if in.NoReplace {
		hdr.Set("If-None-Match", "*")
	}
	hdr.Set(apiv1.HeaderShareFileSHA256, imp.SHA256)
	q := url.Values{}
	setIf(q, "member", in.Member)
	var res apiv1.ShareFileUpload
	if err := c.Controller.Call(ctx, mcpserver.Request{Method: http.MethodPut, Path: filePath(in.ShareID, in.Path), Query: q,
		Raw: data, Header: hdr}, &res); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	out.Impact.Member = res.MemberNodeID
	return out, nil
}

func (m *module) shareFileDelete(ctx context.Context, c *mcpserver.Call, in ShareFileDeleteInput) (ChangeResult[ShareFileImpact, apiv1.ShareFileDelete], error) {
	type R = ChangeResult[ShareFileImpact, apiv1.ShareFileDelete]
	const tool = "eridian_share_file_delete"
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if err := checkFileArgs(in.ShareID, in.Path, in.Member); err != nil {
		return R{}, err
	}
	key := struct{ ShareID, Path, Member string }{in.ShareID, in.Path, in.Member}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	imp := ShareFileImpact{ShareID: in.ShareID, Path: in.Path, Member: in.Member}
	if imp.Exists, imp.Members, err = fileState(ctx, c, in.ShareID, in.Path); err != nil {
		return R{}, err
	}
	imp.Change = "delete the file; the deletion replicates to every member"
	out := R{Mode: mode, RequiresConfirmation: true, Disruptive: true,
		DisruptiveReasons: []string{"the file is removed from every member"}}
	if !imp.Exists {
		out.Warnings = append(out.Warnings, "no member reported a current copy of this path (reports lag up to a heartbeat); the member answers not_found if it has none")
	}
	out.Impact = imp
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, nil, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(true)
		return out, nil
	}
	if g == nil {
		return R{}, errNeedConfirmation(out.DisruptiveReasons)
	}
	q := url.Values{}
	setIf(q, "member", in.Member)
	var res apiv1.ShareFileDelete
	if err := c.Controller.Call(ctx, mcpserver.Request{Method: http.MethodDelete, Path: filePath(in.ShareID, in.Path), Query: q}, &res); err != nil {
		return R{}, err
	}
	out.Applied, out.Result = true, &res
	out.Impact.Member = res.MemberNodeID
	return out, nil
}

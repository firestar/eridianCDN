package shares

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// Share file upload and delete through the controller (contract v45; see
// api/v1/sharefile.go). The controller picks one writing member, streams
// the request body to it over the member's control link
// (control.Service.ShareFileOp) and audits the outcome. Bytes are never
// buffered or stored here.

// FileOps runs share file operations on members (control.Service).
type FileOps interface {
	ShareFileOpReady(node string) error
	ShareFileOp(ctx context.Context, node string, op apiv1.ShareFileOp, body io.Reader) (apiv1.ShareFileOpResult, error)
}

// FileUpload is one upload request.
type FileUpload struct {
	Path   string
	Member string // node ID; "" picks one
	Size   int64
	Body   io.Reader
	// ModTime sets the file's modification time (nil: now).
	ModTime *time.Time
	// NoReplace refuses to overwrite (If-None-Match: *).
	NoReplace bool
	// SHA256 (hex), when set, must match the streamed bytes; a mismatch
	// cuts the stream so the member discards the file.
	SHA256 string
}

// UploadLimit is the largest upload allowed now (cluster setting
// shares.upload_max_bytes, at most apiv1.MaxShareUploadBytes).
func (s *Service) UploadLimit() int64 {
	limit := apiv1.DefaultShareUploadMaxBytes
	if s.opts.UploadLimit != nil {
		if v := s.opts.UploadLimit(); v > 0 {
			limit = v
		}
	}
	return min(limit, apiv1.MaxShareUploadBytes)
}

// writer picks the member that writes: want when set (it must be able to),
// else the first member (node ID order) whose role sends changes, that is
// not paused, reported its folder active and is online for file
// operations. The error lists why each member was passed over.
func (s *Service) writer(ctx context.Context, shareID, want string) (apiv1.ShareMember, error) {
	var none apiv1.ShareMember
	if err := validID(shareID, apiv1.PrefixShare, "share_id"); err != nil {
		return none, err
	}
	if want != "" {
		if err := validID(want, apiv1.PrefixNode, "member"); err != nil {
			return none, err
		}
	}
	if s.opts.FileOps == nil {
		return none, apiv1.NewError(apiv1.CodeUnavailable, "share file uploads are not available on this controller")
	}
	st, err := s.store()
	if err != nil {
		return none, err
	}
	var (
		sh apiv1.Share
		ms []apiv1.ShareMember
	)
	err = st.View(ctx, func(r *store.ReadTx) error {
		if sh, err = loadShare(r, shareID); err != nil {
			return err
		}
		ms, err = shareMembers(r, shareID)
		return err
	})
	if err != nil {
		return none, err
	}
	if sh.Paused {
		return none, apiv1.Errorf(apiv1.CodeFailedPrecondition, "share %s is paused; resume it first", shareID)
	}
	why := func(m apiv1.ShareMember) error {
		switch {
		case !sends(m.Role):
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "member %s is %s and never sends local changes", m.NodeID, m.Role)
		case m.Paused:
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "member %s is paused", m.NodeID)
		}
		if s.opts.Reports != nil {
			reps, _ := s.opts.Reports.ShareReports(m.NodeID)
			if rep, ok := reps[shareID]; ok && rep.State != apiv1.MemberActive {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "member %s reports its folder %s", m.NodeID, rep.State)
			}
		}
		return s.opts.FileOps.ShareFileOpReady(m.NodeID)
	}
	if want != "" {
		for _, m := range ms {
			if m.NodeID == want {
				if err := why(m); err != nil {
					return none, err
				}
				return m, nil
			}
		}
		return none, apiv1.Errorf(apiv1.CodeFailedPrecondition, "node %s is not a member of share %s", want, shareID).WithField("member")
	}
	if len(ms) == 0 {
		return none, apiv1.Errorf(apiv1.CodeFailedPrecondition, "share %s has no members", shareID)
	}
	var reasons []string
	for _, m := range ms {
		err := why(m)
		if err == nil {
			return m, nil
		}
		reasons = append(reasons, strings.TrimPrefix(err.Error(), string(apiv1.CodeOf(err))+": "))
	}
	return none, apiv1.Errorf(apiv1.CodeFailedPrecondition, "no member of share %s can write now: %s", shareID, strings.Join(reasons, "; "))
}

// shaCheck hashes the bytes read; once size bytes went through it fails
// the read instead of finishing when they do not match want.
type shaCheck struct {
	r    io.Reader
	h    hash.Hash
	n    int64
	size int64
	want string
}

func (c *shaCheck) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.h.Write(p[:n])
	c.n += int64(n)
	if c.n >= c.size {
		if got := hex.EncodeToString(c.h.Sum(nil)); got != c.want {
			return n, apiv1.Errorf(apiv1.CodeInvalidArgument, "body SHA-256 %s does not match %s %s", got, apiv1.HeaderShareFileSHA256, c.want)
		}
	}
	return n, err
}

func (s *Service) audit(ctx context.Context, actor apiv1.Actor, typ, shareID string, data map[string]any) {
	st, err := s.store()
	if err == nil {
		err = st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Append(apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
				Subject: apiv1.Subject{Kind: apiv1.ResourceShare, ID: shareID}, Data: mustJSON(data)})
			return err
		})
	}
	if err != nil {
		s.log.Warn("could not audit share file change", "type", typ, "share", shareID, "err", err)
	}
}

// UploadFile writes one file into share shareID on a writing member.
func (s *Service) UploadFile(ctx context.Context, actor apiv1.Actor, shareID string, up FileUpload) (apiv1.ShareFileUpload, error) {
	var out apiv1.ShareFileUpload
	if err := apiv1.ValidateShareFilePath(up.Path); err != nil {
		return out, err.(*apiv1.Error).WithField("path")
	}
	if up.Size < 0 {
		return out, apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Length required").WithField("Content-Length")
	}
	if limit := s.UploadLimit(); up.Size > limit {
		return out, apiv1.Errorf(apiv1.CodeInvalidArgument, "file is %d bytes; the upload limit is %d (setting %s)",
			up.Size, limit, apiv1.SettingShareUploadMaxBytes).WithField("Content-Length").WithDetail("max_bytes", strconv.FormatInt(limit, 10))
	}
	if up.SHA256 != "" && !apiv1.ValidShareSHA256(up.SHA256) {
		return out, apiv1.NewError(apiv1.CodeInvalidArgument, "SHA-256 must be 64 lowercase hex digits").WithField(apiv1.HeaderShareFileSHA256)
	}
	m, err := s.writer(ctx, shareID, up.Member)
	if err != nil {
		return out, err
	}
	body := up.Body
	if up.SHA256 != "" {
		body = &shaCheck{r: body, h: sha256.New(), size: up.Size, want: up.SHA256}
	}
	op := apiv1.ShareFileOp{Kind: apiv1.ShareFileOpUpload, ShareID: shareID, Path: up.Path, Size: up.Size, NoReplace: up.NoReplace}
	if up.ModTime != nil {
		t := up.ModTime.UTC()
		op.ModTime = &t
	}
	res, err := s.opts.FileOps.ShareFileOp(ctx, m.NodeID, op, body)
	if err != nil {
		return out, err
	}
	out = apiv1.ShareFileUpload{Schema: apiv1.SchemaShareFileUpload, ShareID: shareID, Path: up.Path, MemberNodeID: m.NodeID,
		Size: res.Size, SHA256: res.SHA256, Replaced: res.Replaced}
	s.audit(ctx, actor, "share.file_uploaded", shareID, map[string]any{"share_id": shareID, "path": up.Path, "node_id": m.NodeID,
		"size": res.Size, "sha256": res.SHA256, "replaced": res.Replaced})
	return out, nil
}

// DeleteFile removes one file from share shareID on a writing member; the
// deletion replicates like a local one.
func (s *Service) DeleteFile(ctx context.Context, actor apiv1.Actor, shareID, p, member string) (apiv1.ShareFileDelete, error) {
	var out apiv1.ShareFileDelete
	if err := apiv1.ValidateShareFilePath(p); err != nil {
		return out, err.(*apiv1.Error).WithField("path")
	}
	m, err := s.writer(ctx, shareID, member)
	if err != nil {
		return out, err
	}
	res, err := s.opts.FileOps.ShareFileOp(ctx, m.NodeID, apiv1.ShareFileOp{Kind: apiv1.ShareFileOpDelete, ShareID: shareID, Path: p}, nil)
	if err != nil {
		return out, err
	}
	out = apiv1.ShareFileDelete{Schema: apiv1.SchemaShareFileDelete, ShareID: shareID, Path: p, MemberNodeID: m.NodeID, Size: res.Size}
	s.audit(ctx, actor, "share.file_deleted", shareID, map[string]any{"share_id": shareID, "path": p, "node_id": m.NodeID, "size": res.Size})
	return out, nil
}

// parseMtime reads X-Eridian-Mtime: RFC 3339 or Unix seconds.
func parseMtime(v string) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return &t, nil
	}
	if sec, err := strconv.ParseInt(v, 10, 64); err == nil && sec >= 0 && sec < 1<<40 {
		t := time.Unix(sec, 0).UTC()
		return &t, nil
	}
	return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "%s must be RFC 3339 or Unix seconds", apiv1.HeaderShareFileMtime).WithField(apiv1.HeaderShareFileMtime)
}

// fileRoutes registers (cluster.edit; see Routes):
//
//	PUT    /api/v1/shares/{id}/files/{path...}   raw body (Content-Length) -> 201/200 eridian.share_file_upload/v1
//	DELETE /api/v1/shares/{id}/files/{path...}   -> 200 eridian.share_file_delete/v1
//
// ?member=<node_id> picks the writing member; PUT honours If-None-Match: *
// (409 already_exists), X-Eridian-Mtime and X-Eridian-Sha256.
func (s *Service) fileRoutes(mux *http.ServeMux, a *auth.Service) {
	edit := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(auth.PermClusterEdit, handler(f))
	}
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	mux.Handle("PUT /api/v1/shares/{id}/files/{path...}", edit(func(w http.ResponseWriter, r *http.Request) error {
		up := FileUpload{Path: r.PathValue("path"), Member: r.URL.Query().Get("member"), Size: r.ContentLength, Body: r.Body,
			SHA256: strings.ToLower(r.Header.Get(apiv1.HeaderShareFileSHA256))}
		switch v := r.Header.Get("If-None-Match"); v {
		case "":
		case "*":
			up.NoReplace = true
		default:
			return apiv1.NewError(apiv1.CodeInvalidArgument, "If-None-Match supports only *").WithField("If-None-Match")
		}
		mt, err := parseMtime(r.Header.Get(apiv1.HeaderShareFileMtime))
		if err != nil {
			return err
		}
		up.ModTime = mt
		if up.Size > s.UploadLimit() {
			// 413 with the usual error envelope; the body is never read.
			e := apiv1.Errorf(apiv1.CodeInvalidArgument, "file is %d bytes; the upload limit is %d (setting %s)",
				up.Size, s.UploadLimit(), apiv1.SettingShareUploadMaxBytes).WithField("Content-Length").
				WithDetail("max_bytes", strconv.FormatInt(s.UploadLimit(), 10))
			w.Header().Set("Connection", "close")
			httpapi.WriteJSON(w, http.StatusRequestEntityTooLarge, apiv1.ErrorEnvelope{Error: e})
			return nil
		}
		if up.Size < 0 {
			w.Header().Set("Connection", "close")
			httpapi.WriteJSON(w, http.StatusLengthRequired, apiv1.ErrorEnvelope{Error: apiv1.NewError(apiv1.CodeInvalidArgument,
				"Content-Length required (chunked uploads are not accepted)").WithField("Content-Length")})
			return nil
		}
		out, err := s.UploadFile(r.Context(), actor(r), r.PathValue("id"), up)
		if err != nil {
			return err
		}
		code := http.StatusCreated
		if out.Replaced {
			code = http.StatusOK
		}
		httpapi.WriteJSON(w, code, out)
		return nil
	}))
	mux.Handle("DELETE /api/v1/shares/{id}/files/{path...}", edit(func(w http.ResponseWriter, r *http.Request) error {
		out, err := s.DeleteFile(r.Context(), actor(r), r.PathValue("id"), r.PathValue("path"), r.URL.Query().Get("member"))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	}))
}

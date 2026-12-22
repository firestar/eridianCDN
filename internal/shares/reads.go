package shares

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// Listing a share's files and downloading one through the controller
// (contract v46; see api/v1/sharefile.go). The controller keeps no file
// lists and no content: it asks members over their control links. Which
// copy of a path is current follows from the members' version vectors, as
// in replication: a version another member's descends from (an older one,
// or one deleted since) is not.

// FileReads runs list, stat and read operations on members
// (control.Service).
type FileReads interface {
	ShareFileReadReady(node string) error
	ShareFileOp(ctx context.Context, node string, op apiv1.ShareFileOp, body io.Reader) (apiv1.ShareFileOpResult, error)
	ShareFileRead(ctx context.Context, node string, op apiv1.ShareFileOp) (io.ReadCloser, error)
}

const (
	// maxAskedMembers bounds the members merged into one list page,
	// askAtOnce how many of them are asked at a time.
	maxAskedMembers = 64
	askAtOnce       = 16
	// statAtOnce is askAtOnce for looking one path up, where every member
	// is asked and answers are tiny.
	statAtOnce = 64
	// maxWholeTries bounds the members asked whether they can answer a
	// list alone before the pages are merged.
	maxWholeTries = 3
	// maxListRounds bounds the member pages read for one answer when
	// everything on them was deleted.
	maxListRounds = 10
	// copyChunk is the size of the two buffers a download uses.
	copyChunk = 64 << 10
)

var (
	// memberAnswer bounds a member's answer to list and stat.
	memberAnswer = 10 * time.Second
	// findTime bounds looking one path up on all members together.
	findTime = 30 * time.Second
)

// fileReader is a member that can be asked.
type fileReader struct {
	m      apiv1.ShareMember
	paused bool
	// whole: by its last report it should hold every file of the share;
	// its answer must confirm it (ShareFileOpResult.Whole).
	whole bool
}

// readers returns the members of shareID that can be asked now, best
// first, and why the others cannot.
func (s *Service) readers(ctx context.Context, shareID string) ([]fileReader, []apiv1.ShareFileListSkip, error) {
	if s.opts.FileReads == nil {
		return nil, nil, apiv1.NewError(apiv1.CodeUnavailable, "reading share files is not available on this controller")
	}
	sh, err := s.GetShare(ctx, shareID)
	if err != nil {
		return nil, nil, err
	}
	ms, reps, err := s.reportsOf(ctx, shareID)
	if err != nil {
		return nil, nil, err
	}
	pl := sh.Policy.Placement
	everywhere := pl == nil || (pl.Copies == 0 && len(pl.SiteIDs) == 0 && len(pl.GroupIDs) == 0)
	inWindow := sh.Policy.Schedule.Allows(time.Now())
	var out []fileReader
	var skipped []apiv1.ShareFileListSkip
	for _, m := range ms {
		rep, reported := reps[m.NodeID]
		err := s.opts.FileReads.ShareFileReadReady(m.NodeID)
		if err == nil && reported && rep.State != apiv1.MemberActive && rep.State != apiv1.MemberPaused {
			err = apiv1.Errorf(apiv1.CodeFailedPrecondition, "member %s reports its folder %s", m.NodeID, rep.State)
		}
		if err != nil {
			skipped = append(skipped, skip(m.NodeID, err))
			continue
		}
		r := fileReader{m: m, paused: sh.Paused || m.Paused}
		r.whole = everywhere && inWindow && reported && m.Role.Receives() && !r.paused && rep.State == apiv1.MemberActive && rep.Pending == 0
		out = append(out, r)
	}
	if len(ms) == 0 {
		return nil, nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "share %s has no members", shareID)
	}
	if len(out) == 0 {
		return nil, nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "no member of share %s can show its files now: %s", shareID, reasons(skipped))
	}
	rank := func(r fileReader) int {
		switch {
		case r.whole && sends(r.m.Role):
			return 0
		case r.whole:
			return 1
		case !r.paused:
			return 2
		}
		return 3
	}
	slices.SortStableFunc(out, func(a, b fileReader) int { return rank(a) - rank(b) })
	return out, skipped, nil
}

func skip(node string, err error) apiv1.ShareFileListSkip {
	return apiv1.ShareFileListSkip{NodeID: node, Reason: strings.TrimPrefix(err.Error(), string(apiv1.CodeOf(err))+": ")}
}

// reasons joins why members were skipped, a handful of them.
func reasons(skipped []apiv1.ShareFileListSkip) string {
	const most = 5
	var why []string
	for _, k := range skipped[:min(len(skipped), most)] {
		why = append(why, k.Reason)
	}
	if n := len(skipped) - most; n > 0 {
		why = append(why, "and "+strconv.Itoa(n)+" more")
	}
	return strings.Join(why, "; ")
}

// answer is one member's reply.
type answer struct {
	node string
	res  apiv1.ShareFileOpResult
	err  error
}

// ask runs op on every reader, atOnce at a time, and hands each reply with
// the reader's index to each, one after another.
func (s *Service) ask(ctx context.Context, rs []fileReader, op apiv1.ShareFileOp, atOnce int, each func(i int, a answer)) {
	sem := make(chan struct{}, atOnce)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, r := range rs {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if op.Kind == apiv1.ShareFileOpList {
				// Until its reply was used up.
				select {
				case s.listAnswers <- struct{}{}:
					defer func() { <-s.listAnswers }()
				case <-ctx.Done(): // askOne says so
				}
			}
			a := s.askOne(ctx, r.m.NodeID, op)
			mu.Lock()
			defer mu.Unlock()
			each(i, a)
		})
	}
	wg.Wait()
}

func (s *Service) askOne(ctx context.Context, node string, op apiv1.ShareFileOp) answer {
	if err := ctx.Err(); err != nil {
		return answer{node: node, err: apiv1.Wrap(apiv1.CodeCanceled, err, "request canceled")}
	}
	octx, cancel := context.WithTimeout(ctx, memberAnswer)
	defer cancel()
	res, err := s.opts.FileReads.ShareFileOp(octx, node, op, nil)
	if err != nil && ctx.Err() == nil && octx.Err() != nil {
		err = apiv1.Errorf(apiv1.CodeUnavailable, "member %s did not answer within %s", node, memberAnswer)
	}
	return answer{node, res, err}
}

// held is a member's copy of a path.
type held struct {
	node string
	apiv1.ShareFileEntry
}

// current picks the current version among members' copies of one path and
// the members holding it; ok is false when the path is deleted or unknown.
// A tombstone with exactly a live copy's history is a surplus copy that
// placement removed there, not a deletion.
func current(copies []held) (cur held, holders []string, ok bool) {
	for i, c := range copies {
		if c.Deleted {
			continue
		}
		older := slices.ContainsFunc(copies, func(o held) bool { return c.Version.Compare(o.Version) == apiv1.VersionBefore })
		if older {
			continue
		}
		// Concurrent versions not settled yet: the winner replication
		// will pick (later mtime, then larger hash).
		d := c.ModTime.Compare(cur.ModTime)
		if !ok || d > 0 || (d == 0 && c.SHA256 > cur.SHA256) {
			cur, ok = copies[i], true
		}
	}
	for _, c := range copies {
		if ok && !c.Deleted && c.SHA256 == cur.SHA256 && c.Size == cur.Size {
			holders = append(holders, c.node)
		}
	}
	return cur, holders, ok
}

// ListFiles returns a page of the share's current files. A user runs at
// most maxUserLists at once.
func (s *Service) ListFiles(ctx context.Context, actor apiv1.Actor, shareID, folder, after string, limit int) (apiv1.ShareFileList, error) {
	out := apiv1.ShareFileList{Schema: apiv1.SchemaShareFileList, ShareID: shareID, Folder: folder, Items: []apiv1.ShareFileEntry{}, Members: []string{}}
	if limit == 0 {
		limit = apiv1.DefaultShareFileListPage
	}
	if err := apiv1.ValidateShareFileList(folder, after, limit); err != nil {
		return out, err
	}
	release, err := s.lists.take(actor)
	if err != nil {
		return out, err
	}
	defer release()
	rs, skipped, err := s.readers(ctx, shareID)
	if err != nil {
		return out, err
	}
	op := apiv1.ShareFileOp{Kind: apiv1.ShareFileOpList, ShareID: shareID, Folder: folder, After: after, Limit: limit}
	// A member that vouches for holding everything answers alone. One that
	// does not is asked again below, with its tombstones; one that failed
	// is not.
	var failed []string
	for _, r := range rs[:min(len(rs), maxWholeTries)] {
		if !r.whole {
			break
		}
		var a answer
		s.ask(ctx, []fileReader{r}, op, 1, func(_ int, got answer) { a = got })
		if a.err != nil {
			skipped, failed = append(skipped, skip(a.node, a.err)), append(failed, a.node)
			continue
		}
		if !a.res.Whole {
			continue
		}
		for _, f := range a.res.Files {
			if !f.Deleted {
				out.Items = append(out.Items, public(f))
			}
		}
		if a.res.More && len(a.res.Files) > 0 {
			out.NextCursor = a.res.Files[len(a.res.Files)-1].Path
		}
		out.Members = []string{a.node}
		return out, nil
	}
	rs = slices.DeleteFunc(rs, func(r fileReader) bool { return slices.Contains(failed, r.m.NodeID) })
	if len(rs) == 0 {
		return out, apiv1.Errorf(apiv1.CodeUnavailable, "no member of share %s could list its files: %s", shareID, reasons(skipped))
	}
	if len(rs) > maxAskedMembers {
		for _, r := range rs[maxAskedMembers:] {
			skipped = append(skipped, apiv1.ShareFileListSkip{NodeID: r.m.NodeID, Reason: "not asked: at most " + strconv.Itoa(maxAskedMembers) + " members are"})
		}
		rs = rs[:maxAskedMembers]
	}
	op.Tombstones = true
	for range maxListRounds {
		merge, errs := newPageMerge(limit), make([]error, len(rs))
		s.ask(ctx, rs, op, askAtOnce, func(i int, a answer) {
			if errs[i] = a.err; a.err == nil {
				merge.add(a)
			}
		})
		// Members that fail are not asked again: the answer says so.
		var keep []fileReader
		for i, r := range rs {
			if errs[i] != nil {
				skipped = append(skipped, skip(r.m.NodeID, errs[i]))
				continue
			}
			keep = append(keep, r)
		}
		if len(keep) == 0 {
			return out, errs[0]
		}
		rs = keep
		items, next := merge.page()
		out.Items, op.After, out.NextCursor = items, next, next
		if len(items) > 0 || next == "" {
			break
		}
	}
	for _, r := range rs {
		out.Members = append(out.Members, r.m.NodeID)
	}
	out.Skipped, out.Partial = skipped, len(skipped) > 0
	return out, nil
}

// public drops what only member and controller exchange.
func public(f apiv1.ShareFileEntry) apiv1.ShareFileEntry {
	f.Version = nil
	return f
}

// Found is a file's current version.
type Found struct {
	apiv1.ShareFileEntry
	Holders  []string // members holding it
	NotAsked int
}

// FindFile looks path up on the share's members: its current version and
// the members holding it. Every member is asked; Found.NotAsked counts
// those that could not be, one of which may hold a newer version.
func (s *Service) FindFile(ctx context.Context, shareID, p string) (Found, error) {
	var none Found
	if err := apiv1.ValidateShareFilePath(p); err != nil {
		return none, err.(*apiv1.Error).WithField("path")
	}
	rs, skipped, err := s.readers(ctx, shareID)
	if err != nil {
		return none, err
	}
	var copies []held
	fctx, cancel := context.WithTimeout(ctx, findTime)
	defer cancel()
	errs := make([]error, len(rs))
	s.ask(fctx, rs, apiv1.ShareFileOp{Kind: apiv1.ShareFileOpStat, ShareID: shareID, Path: p}, statAtOnce, func(i int, a answer) {
		switch {
		case a.err == nil && len(a.res.Files) == 1 && a.res.Files[0].Path == p:
			copies = append(copies, held{a.node, a.res.Files[0]})
		case a.err != nil && fctx.Err() != nil:
			errs[i] = apiv1.Errorf(apiv1.CodeUnavailable, "member %s did not answer within %s", a.node, findTime)
		case a.err != nil && apiv1.CodeOf(a.err) != apiv1.CodeNotFound:
			errs[i] = a.err
		}
	})
	for i, err := range errs {
		if err != nil {
			skipped = append(skipped, skip(rs[i].m.NodeID, err))
		}
	}
	if err := ctx.Err(); err != nil {
		return none, apiv1.Wrap(apiv1.CodeCanceled, err, "request canceled")
	}
	// What members that could not be asked last reported about the path
	// still counts: an older copy must not pass for the current one.
	absent := map[string]bool{}
	if _, reps, err := s.reportsOf(ctx, shareID); err == nil {
		for _, k := range skipped {
			for _, v := range reps[k.NodeID].FileVersions {
				if v.Path == p && v.Kind == apiv1.KindFile {
					absent[k.NodeID] = true
					e := apiv1.ShareFileEntry{Path: p, Size: v.Size, SHA256: strings.TrimPrefix(v.Hash, "sha256:"), Version: v.Version, Deleted: v.Deleted}
					if v.ModTime != nil {
						e.ModTime = *v.ModTime
					}
					copies = append(copies, held{k.NodeID, e})
				}
			}
		}
	}
	cur, holders, ok := current(copies)
	if ok {
		all := slices.Clone(holders)
		if holders = slices.DeleteFunc(holders, func(n string) bool { return absent[n] }); len(holders) == 0 {
			return none, apiv1.Errorf(apiv1.CodeUnavailable, "the current version of %s is only on %s, which cannot be asked now", p,
				strings.Join(all, ", ")).WithField("path")
		}
	}
	if !ok {
		if len(skipped) > 0 {
			return none, apiv1.Errorf(apiv1.CodeNotFound, "no member that could be asked holds a current %s; not asked: %s", p, reasons(skipped)).WithField("path")
		}
		return none, apiv1.Errorf(apiv1.CodeNotFound, "share %s has no current file %s", shareID, p).WithField("path")
	}
	return Found{ShareFileEntry: cur.ShareFileEntry, Holders: holders, NotAsked: len(skipped)}, nil
}

// Download is an open download: Body yields exactly File.Size bytes, not
// yet checked against File.SHA256 (copyVerified does). Close it.
type Download struct {
	File   apiv1.ShareFileEntry
	Member string
	// NotAsked: see Found.
	NotAsked int
	Body     io.Reader
	Close    func()
}

// OpenFile opens the current version of a share file on a member holding
// it and records the download in the audit log; nothing is handed out when
// that fails. maxBytes (0: none) refuses larger files.
func (s *Service) OpenFile(ctx context.Context, actor apiv1.Actor, shareID, p string, maxBytes int64) (*Download, error) {
	f, err := s.FindFile(ctx, shareID, p)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && f.Size > maxBytes {
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is %d bytes, more than the %d allowed for this request", p, f.Size, maxBytes).
			WithField("path").WithDetail("reason", "too_large").WithDetail("size", strconv.FormatInt(f.Size, 10)).
			WithDetail("max_bytes", strconv.FormatInt(maxBytes, 10))
	}
	release, err := s.downloads.take(actor)
	if err != nil {
		return nil, err
	}
	for _, node := range f.Holders {
		var body io.ReadCloser
		body, err = s.opts.FileReads.ShareFileRead(ctx, node, apiv1.ShareFileOp{ShareID: shareID, Path: p, Size: f.Size, SHA256: f.SHA256})
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			continue // another member may still have it
		}
		if err = s.auditDownload(ctx, actor, shareID, node, f.ShareFileEntry); err != nil {
			body.Close()
			break
		}
		return &Download{File: public(f.ShareFileEntry), Member: node, NotAsked: f.NotAsked, Body: body, Close: func() { body.Close(); release() }}, nil
	}
	release()
	return nil, err
}

func (s *Service) auditDownload(ctx context.Context, actor apiv1.Actor, shareID, node string, f apiv1.ShareFileEntry) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Append(apiv1.Event{Type: "share.file_downloaded", Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
			Subject: apiv1.Subject{Kind: apiv1.ResourceShare, ID: shareID}, Data: mustJSON(map[string]any{"share_id": shareID, "path": f.Path,
				"node_id": node, "size": f.Size, "sha256": f.SHA256})})
		return err
	})
}

// errBadContent: the member sent something else than its index says.
var errBadContent = apiv1.NewError(apiv1.CodeUnavailable, "the file's content does not match its recorded SHA-256 (it may be changing); try again")

// copyVerified copies d to w through two fixed buffers. The last chunk is
// written only after size and SHA-256 were checked, so a caller never gets
// a complete file with wrong content. begin runs before the first write;
// started reports whether it did. beforeWrite gets the length of each write.
func copyVerified(w io.Writer, d *Download, begin func(), beforeWrite func(n int)) (started bool, err error) {
	h := sha256.New()
	cur, held := make([]byte, copyChunk), make([]byte, 0, copyChunk)
	var total int64
	write := func(b []byte) error {
		if !started {
			started = true
			begin()
		}
		if len(b) == 0 {
			return nil
		}
		beforeWrite(len(b))
		_, err := w.Write(b)
		return err
	}
	for {
		n, rerr := io.ReadFull(d.Body, cur)
		h.Write(cur[:n])
		total += int64(n)
		end := errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF)
		if rerr != nil && !end {
			return started, rerr
		}
		if n > 0 {
			if len(held) > 0 {
				if err := write(held); err != nil {
					return started, err
				}
			}
			held, cur = cur[:n], held[:copyChunk]
		}
		if end {
			break
		}
	}
	if total != d.File.Size || hex.EncodeToString(h.Sum(nil)) != d.File.SHA256 {
		return started, errBadContent
	}
	return started, write(held)
}

// readRoutes registers (see Routes):
//
//	GET /api/v1/shares/{id}/file-list          cluster.read; folder, after, limit -> eridian.share_file_list/v1
//	GET /api/v1/shares/{id}/files/{path...}    cluster.read + share_content.read; the current version's bytes
//	                                           (max_bytes refuses larger files); HEAD answers its headers only
//
// A download carries Content-Length, X-Eridian-Sha256, X-Eridian-Mtime and
// X-Eridian-Member, and X-Eridian-Members-Not-Asked (a count) when members
// that may hold a newer version could not be asked. The connection is cut
// before the end when the content does not match the hash, when the caller
// takes nothing for clientIdle or, after rateGrace, less than minRate on
// average. Too many lists or downloads at once: resource_exhausted (429).
func (s *Service) readRoutes(mux *http.ServeMux, a *auth.Service) {
	mux.Handle("GET /api/v1/shares/{id}/file-list", a.Require(auth.PermClusterRead, handler(func(w http.ResponseWriter, r *http.Request) error {
		after, limit, err := pageParams(r)
		if err != nil {
			return err
		}
		pr, _ := auth.PrincipalFrom(r.Context())
		out, err := s.ListFiles(r.Context(), pr.Actor(), r.PathValue("id"), r.URL.Query().Get("folder"), after, limit)
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, out)
		return nil
	})))
	mux.Handle("GET /api/v1/shares/{id}/files/{path...}", a.Require(auth.PermClusterRead, a.Require(auth.PermShareContentRead,
		handler(s.download))))
}

func (s *Service) download(w http.ResponseWriter, r *http.Request) error {
	id, p := r.PathValue("id"), r.PathValue("path")
	var maxBytes int64
	if v := r.URL.Query().Get("max_bytes"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "max_bytes must be a positive integer").WithField("max_bytes")
		}
		maxBytes = n
	}
	head := func(f apiv1.ShareFileEntry, member string, notAsked int) {
		h := w.Header()
		// Never rendered or sniffed: the content is whatever was put in
		// the share.
		h.Set("Content-Type", "application/octet-stream")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(p)}))
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Length", strconv.FormatInt(f.Size, 10))
		h.Set(apiv1.HeaderShareFileSHA256, f.SHA256)
		h.Set(apiv1.HeaderShareFileMtime, f.ModTime.Format(time.RFC3339Nano))
		h.Set(apiv1.HeaderShareFileMember, member)
		if notAsked > 0 {
			h.Set(apiv1.HeaderShareFileNotAsked, strconv.Itoa(notAsked))
		}
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		f, err := s.FindFile(r.Context(), id, p)
		if err != nil {
			return err
		}
		head(f.ShareFileEntry, f.Holders[0], f.NotAsked)
		return nil
	}
	pr, _ := auth.PrincipalFrom(r.Context())
	d, err := s.OpenFile(r.Context(), pr.Actor(), id, p, maxBytes)
	if err != nil {
		return err
	}
	defer d.Close()
	rc := http.NewResponseController(w)
	start, sent := time.Now(), int64(0)
	started, err := copyVerified(w, d, func() { head(d.File, d.Member, d.NotAsked) }, func(n int) {
		sent += int64(n)
		_ = rc.SetWriteDeadline(writeDeadline(start, time.Now(), sent))
	})
	_ = rc.SetWriteDeadline(time.Time{})
	if err == nil {
		return nil
	}
	s.log.Warn("share file download failed", "share", id, "path", p, "member", d.Member, "err", err)
	if !started {
		return err
	}
	panic(http.ErrAbortHandler) // cut the answer: it must not look complete
}

package transfer

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// StagingDir is the per-share folder (inside the share root, so promotion
// is a same-volume rename) holding partial downloads. Its name carries
// inventory.PartialPrefix, so nothing below it is ever indexed.
const StagingDir = inventory.PartialPrefix + "staging"

// Failure reasons (details "reason" on errors).
const (
	ReasonLocalChanged = "local_changed" // the local file changed since it was indexed; retry after indexing
	ReasonConflict     = "conflict"      // a directory, symlink or file blocks the path
	ReasonCorrupt      = "corrupt"       // the assembled content did not match its hash
	ReasonCorruptChunk = "corrupt_chunk" // a chunk kept failing verification (verified prefix kept)
)

func localChanged(p string) error {
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s changed locally and is not indexed yet", p).WithDetail("reason", ReasonLocalChanged)
}

func conflict(p, why string) error {
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s: %s", p, why).WithDetail("reason", ReasonConflict)
}

func reasonOf(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Details["reason"]
	}
	return ""
}

// maxChunkAttempts bounds attempts per chunk before a transfer fails as
// corrupt (each attempt may use another source).
const maxChunkAttempts = 3

// job is one file version to fetch into a share.
type job struct {
	share    apiv1.NodeShare
	root     string // share root (inventory)
	path     string
	want     version
	sources  []apiv1.SharePeer // peers holding want, preferred first
	local    inventory.Row
	hasLocal bool
	limit    *Limiter // per-transfer limit (policy per_transfer)
	// beforePromote (card 24) runs after the final destination check, right
	// before the rename: it announces the version to the index and retains
	// the file being replaced. undo reverts it when the rename fails.
	beforePromote func(rt *os.Root) (undo func(), err error)
}

// partFile is the staging file (an *os.File; tests wrap it).
type partFile interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Sync() error
	Close() error
}

// receiver downloads, verifies and promotes file versions.
type receiver struct {
	client  *peerClient
	shares  ShareState
	now     func() time.Time
	minFree uint64
	// minFreeLive overrides minFree when set (card ST3 node settings).
	minFreeLive atomic.Pointer[uint64]
	// limiters returns the limiters j's bytes from peer pass (per
	// transfer, per node, per link policy and while throttled).
	limiters func(j job, peer string) []*Limiter
	// attempts returns the per-chunk attempt bound against peer (card
	// 42c link policies); nil: maxChunkAttempts.
	attempts  func(peer string) int
	freeSpace func(dir string) (uint64, error)
	stats     *counters
	// progress tracks this transfer for catch-up reports (PG7; nil: none).
	progress *progressBook

	// test hooks
	openPart   func(rt *os.Root, name string) (partFile, error)
	afterChunk func(path string, index int) error
}

func (r *receiver) open(rt *os.Root, name string) (partFile, error) {
	if r.openPart != nil {
		return r.openPart(rt, name)
	}
	return rt.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o600)
}

func stagingNames(h string) (data, manifest string) {
	hx := strings.TrimPrefix(h, "sha256:")
	return filepath.Join(StagingDir, hx+".part"), filepath.Join(StagingDir, hx+".manifest")
}

// fetch downloads j.want into staging (resuming a verified prefix), checks
// every chunk and the whole content, then renames it into place if the
// local file is still the one j was planned against.
func (r *receiver) fetch(ctx context.Context, j job) error {
	rt, err := os.OpenRoot(j.root)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "share folder unavailable")
	}
	defer rt.Close()
	if err := r.checkDest(rt, j); err != nil {
		return err
	}
	if err := rt.MkdirAll(StagingDir, 0o700); err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot create staging folder")
	}
	dataName, manName := stagingNames(j.want.hash)
	if j.want.size == 0 {
		if sum := sha256.Sum256(nil); "sha256:"+hex.EncodeToString(sum[:]) != j.want.hash {
			return apiv1.Errorf(apiv1.CodeUnavailable, "peer lists %s as empty with a non-empty hash", j.path)
		}
		f, err := rt.OpenFile(dataName, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "create staging file")
		}
		f.Close()
		return r.promote(rt, j, dataName, manName)
	}
	m, sources, err := r.manifest(ctx, rt, j, manName)
	if err != nil {
		return err
	}
	f, err := r.open(rt, dataName)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "open staging file")
	}
	err = r.download(ctx, rt, j, m, sources, f)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = apiv1.Wrap(apiv1.CodeUnavailable, cerr, "close staging file")
	}
	if err != nil {
		switch reasonOf(err) {
		case ReasonSourceChanged, ReasonCorrupt:
			// The version is gone or untrustworthy: never resume it.
			_ = rt.Remove(dataName)
			_ = rt.Remove(manName)
		case ReasonCorruptChunk:
			// The manifest may be what is wrong: fetch it again next time
			// and re-verify the kept prefix against it.
			_ = rt.Remove(manName)
		}
		return err
	}
	return r.promote(rt, j, dataName, manName)
}

// checkDest refuses to replace anything but the local state j was planned
// against: an unindexed or changed local file waits for the index, a
// directory or symlink in the way is a conflict.
func (r *receiver) checkDest(rt *os.Root, j job) error {
	fi, err := rt.Lstat(filepath.FromSlash(j.path))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if j.hasLocal && !j.local.Deleted {
			return localChanged(j.path) // removed locally, not indexed yet
		}
		return nil
	case err != nil:
		var pe *fs.PathError
		if errors.As(err, &pe) && strings.Contains(pe.Err.Error(), "not a directory") {
			return conflict(j.path, "a parent folder is a file")
		}
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot inspect "+j.path)
	}
	if !fi.Mode().IsRegular() {
		return conflict(j.path, "a "+kindName(fi)+" is in the way")
	}
	if !j.hasLocal || j.local.Deleted || j.local.Kind != apiv1.KindFile ||
		fi.Size() != j.local.Size || fi.ModTime().UnixNano() != j.local.MtimeNs {
		return localChanged(j.path)
	}
	return nil
}

func kindName(fi fs.FileInfo) string {
	switch {
	case fi.IsDir():
		return "folder"
	case fi.Mode()&fs.ModeSymlink != 0:
		return "symlink"
	}
	return "special file"
}

// manifest loads the staged manifest of j.want or fetches it from the
// first source that still holds the version. It returns the sources that
// do.
func (r *receiver) manifest(ctx context.Context, rt *os.Root, j job, name string) (*apiv1.FileManifest, []apiv1.SharePeer, error) {
	if b, err := rt.ReadFile(name); err == nil {
		var m apiv1.FileManifest
		if apiv1.Decode(b, apiv1.SchemaFileManifest, &m) == nil && m.Hash == j.want.hash && m.Size == j.want.size && m.Path != "" {
			return &m, j.sources, nil
		}
		_ = rt.Remove(name)
	}
	var lastErr error
	for i, src := range j.sources {
		m, err := r.client.manifest(ctx, src, j.share.ShareID, j.path, j.want.hash)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			lastErr = err
			continue
		}
		if m.Size != j.want.size {
			lastErr = apiv1.Errorf(apiv1.CodeUnavailable, "peer %s sent a manifest of another size", src.NodeID)
			continue
		}
		b, _ := jsonMarshal(m)
		tmp := name + ".tmp"
		if err := rt.WriteFile(tmp, b, 0o600); err != nil {
			return nil, nil, r.diskError(err, "save manifest")
		}
		if err := rt.Rename(tmp, name); err != nil {
			return nil, nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "save manifest")
		}
		return m, j.sources[i:], nil
	}
	if lastErr == nil {
		lastErr = apiv1.Errorf(apiv1.CodeUnavailable, "no peer offers %s", j.path)
	}
	return nil, nil, lastErr
}

func (r *receiver) diskError(err error, what string) error {
	if isNoSpace(err) {
		r.stats.diskFull.Add(1)
		return apiv1.Wrap(apiv1.CodeResourceExhausted, err, what+": disk full")
	}
	return apiv1.Wrap(apiv1.CodeUnavailable, err, what)
}

// download completes f to the manifest: the existing verified prefix is
// kept, the rest is fetched chunk by chunk, each chunk verified before the
// next starts, and the whole content verified at the end.
func (r *receiver) download(ctx context.Context, rt *os.Root, j job, m *apiv1.FileManifest, sources []apiv1.SharePeer, f partFile) error {
	cs, n := m.ChunkSize, len(m.Chunks)
	full := sha256.New()
	buf := make([]byte, 256<<10)
	verified := 0
	for ; verified < n; verified++ {
		off := int64(verified) * cs
		want := min(cs, m.Size-off)
		h := sha256.New()
		got, _ := io.CopyBuffer(h, io.NewSectionReader(f, off, want), buf)
		if got != want || "sha256:"+hex.EncodeToString(h.Sum(nil)) != m.Chunks[verified] {
			break
		}
		// Rehash into full in the same order (chunks are contiguous).
		if _, err := io.CopyBuffer(full, io.NewSectionReader(f, off, want), buf); err != nil {
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "read staging file")
		}
	}
	resumeAt := int64(verified) * cs
	if verified > 0 {
		r.stats.resumedBytes.Add(min(resumeAt, m.Size))
	}
	if err := f.Truncate(min(resumeAt, m.Size)); err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "truncate staging file")
	}
	if need := uint64(m.Size - min(resumeAt, m.Size)); need > 0 && r.freeSpace != nil {
		dir := filepath.Join(j.root, StagingDir)
		minFree := r.minFree
		if p := r.minFreeLive.Load(); p != nil {
			minFree = *p // node setting agent.transfer.min_free_bytes (card ST3)
		}
		if free, err := r.freeSpace(dir); err == nil && free < need+minFree {
			r.stats.diskFull.Add(1)
			return apiv1.Errorf(apiv1.CodeResourceExhausted, "not enough disk space for %s: need %d bytes plus %d reserved, %d free",
				j.path, need, minFree, free).WithDetail("reason", "disk_full")
		}
	}
	srcIdx := 0
	share := j.share.ShareID
	r.stats.addChunks(share, 0, int64(verified))
	from := ""
	if len(sources) > 0 {
		from = sources[0].NodeID
	}
	r.progress.start(share, apiv1.CatchupTransfer{Path: j.path, Size: m.Size, Chunks: n, ChunksDone: verified,
		ResumedChunks: verified, BytesDone: min(resumeAt, m.Size), From: from, StartedAt: r.now().UTC()})
	defer r.progress.end(share, j.path)
	for i := verified; i < n; i++ {
		off := int64(i) * cs
		size := min(cs, m.Size-off)
		if err := r.fetchChunk(ctx, j, &sources, &srcIdx, i, off, size, m.Chunks[i], full, f); err != nil {
			return err
		}
		r.stats.chunks.Add(1)
		r.stats.addChunks(share, 1, 0)
		if len(sources) > 0 {
			from = sources[srcIdx%len(sources)].NodeID
		}
		r.progress.chunk(share, j.path, from, size)
		if r.afterChunk != nil {
			if err := r.afterChunk(j.path, i); err != nil {
				return err
			}
		}
	}
	if got := "sha256:" + hex.EncodeToString(full.Sum(nil)); got != j.want.hash {
		r.stats.corruptChunks.Add(1)
		return apiv1.Errorf(apiv1.CodeUnavailable, "%s content hash %s does not match %s", j.path, got, j.want.hash).
			WithDetail("reason", ReasonCorrupt)
	}
	if err := f.Sync(); err != nil {
		return r.diskError(err, "sync staging file")
	}
	return nil
}

// fetchChunk gets chunk i verified into f, trying sources in turn: a bad
// chunk or a failed request counts as an attempt and moves to the next
// source; a source whose version changed is dropped. f and full are
// rolled back after every failed attempt. Attempts are bounded per source
// by its link policy's max_attempts (card 42c; default maxChunkAttempts):
// a source that used up its attempts is dropped from the transfer, and
// the chunk fails after as many attempts in all as the most patient
// source allows.
func (r *receiver) fetchChunk(ctx context.Context, j job, sources *[]apiv1.SharePeer, srcIdx *int, i int, off, size int64, want string, full hash.Hash, f partFile) error {
	attempts, budget := 0, 0
	tries := map[string]int{}
	for _, s := range *sources {
		budget = max(budget, r.maxAttempts(s.NodeID))
	}
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !r.shares.TransfersAllowed(j.share.ShareID, r.now()) {
			return apiv1.Errorf(apiv1.CodeUnavailable, "transfers of share %s paused or outside the schedule", j.share.ShareID)
		}
		srcs := *sources
		if len(srcs) == 0 {
			if lastErr != nil {
				return lastErr
			}
			return sourceChanged("no peer still offers %s at %s", j.path, j.want.hash)
		}
		k := *srcIdx % len(srcs)
		state, err := full.(encoding.BinaryMarshaler).MarshalBinary()
		if err != nil {
			return err
		}
		good, err := r.chunk(ctx, j, srcs[k], i, off, size, want, full, f)
		if err == nil && good {
			return nil
		}
		if terr := f.Truncate(off); terr != nil {
			return apiv1.Wrap(apiv1.CodeUnavailable, terr, "truncate staging file")
		}
		if uerr := full.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); uerr != nil {
			return uerr
		}
		switch {
		case err == nil:
			r.stats.corruptChunks.Add(1)
			err = apiv1.Errorf(apiv1.CodeUnavailable, "chunk %d of %s failed verification %d times", i, j.path, attempts+1).
				WithDetail("reason", ReasonCorruptChunk)
		case reasonOf(err) == ReasonSourceChanged:
			*sources = append(srcs[:k:k], srcs[k+1:]...)
			continue
		case apiv1.CodeOf(err) == apiv1.CodeResourceExhausted, ctx.Err() != nil:
			return err
		}
		if attempts++; attempts >= budget {
			return err
		}
		id := srcs[k].NodeID
		if tries[id]++; tries[id] >= r.maxAttempts(id) {
			// This source used up its link's attempts: go on without it.
			*sources, lastErr = append(srcs[:k:k], srcs[k+1:]...), err
			continue
		}
		*srcIdx++
	}
}

// maxAttempts is the per-chunk attempt bound against peer.
func (r *receiver) maxAttempts(peer string) int {
	if r.attempts == nil {
		return maxChunkAttempts
	}
	return r.attempts(peer)
}

// chunk fetches chunk i into f at off, hashing it into full. good is false
// when the bytes did not match the manifest (f and full are rolled back by
// the caller).
func (r *receiver) chunk(ctx context.Context, j job, src apiv1.SharePeer, i int, off, size int64, want string, full hash.Hash, f partFile) (bool, error) {
	body, err := r.client.chunk(ctx, src, j.share.ShareID, j.path, j.want.hash, i)
	if err != nil {
		return false, err
	}
	defer body.Close()
	h := sha256.New()
	w := io.MultiWriter(h, full, &failWriter{w: io.NewOffsetWriter(f, off)})
	in := LimitReader(ctx, io.LimitReader(body, size+1), r.limiters(j, src.NodeID)...)
	n, err := io.Copy(w, in)
	r.client.links.received(src.NodeID, n)
	if err != nil {
		var fw *writeError
		if errors.As(err, &fw) {
			return false, r.diskError(fw.err, "write staging file")
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		r.client.links.interrupted(src.NodeID, err)
		return false, apiv1.Wrap(apiv1.CodeUnavailable, err, fmt.Sprintf("chunk %d from %s interrupted", i, src.NodeID))
	}
	r.stats.bytes.Add(n)
	r.stats.addShare(j.share.ShareID, n)
	return n == size && "sha256:"+hex.EncodeToString(h.Sum(nil)) == want, nil
}

// writeError marks errors from the staging file (vs. the network).
type writeError struct{ err error }

func (e *writeError) Error() string { return e.err.Error() }
func (e *writeError) Unwrap() error { return e.err }

type failWriter struct{ w io.Writer }

func (f *failWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err != nil {
		return n, &writeError{err: err}
	}
	return n, nil
}

// promote sets the version's mode and mtime on the verified staging file
// and renames it over the destination, re-checking that the local state
// is still the planned one.
func (r *receiver) promote(rt *os.Root, j job, dataName, manName string) error {
	if runtime.GOOS != "windows" {
		mode := os.FileMode(j.want.mode & 0o777)
		if mode == 0 {
			mode = 0o644
		}
		if err := rt.Chmod(dataName, mode); err != nil {
			return apiv1.Wrap(apiv1.CodeUnavailable, err, "set file mode")
		}
	}
	mt := time.Unix(0, j.want.mtimeNs)
	if err := rt.Chtimes(dataName, mt, mt); err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "set file time")
	}
	dest := filepath.FromSlash(j.path)
	if dir := path.Dir(j.path); dir != "." {
		if err := rt.MkdirAll(filepath.FromSlash(dir), 0o755); err != nil {
			if errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrInvalid) || strings.Contains(err.Error(), "not a directory") {
				return conflict(j.path, "a parent folder is a file")
			}
			return r.diskError(err, "create folder")
		}
	}
	if err := r.checkDest(rt, j); err != nil {
		return err
	}
	undo := func() {}
	if j.beforePromote != nil {
		u, err := j.beforePromote(rt)
		if err != nil {
			return err
		}
		undo = u
	}
	if err := rt.Rename(dataName, dest); err != nil {
		undo()
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "promote "+j.path)
	}
	syncDir(rt, filepath.Dir(dest))
	_ = rt.Remove(manName)
	return nil
}

// syncDir makes a rename durable (no-op where directories cannot be
// synced).
func syncDir(rt *os.Root, dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := rt.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// sweepStaging removes staging files of versions no longer wanted that
// were left for longer than maxAge.
func sweepStaging(root string, keep map[string]bool, maxAge time.Duration, now time.Time) {
	rt, err := os.OpenRoot(root)
	if err != nil {
		return
	}
	defer rt.Close()
	d, err := rt.Open(StagingDir)
	if err != nil {
		return
	}
	ents, _ := d.ReadDir(-1)
	d.Close()
	for _, e := range ents {
		name := e.Name()
		hx, _, _ := strings.Cut(name, ".")
		if keep["sha256:"+hx] {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > maxAge {
			_ = rt.Remove(filepath.Join(StagingDir, name))
		}
	}
}

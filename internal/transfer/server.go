package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/httpapi"
	"meridian/internal/inventory"
)

// ShareState is the node's applied share memberships (shares.Node).
type ShareState interface {
	Share(id string) (apiv1.NodeShare, apiv1.MemberState, bool)
	TransfersAllowed(id string, now time.Time) bool
}

// IndexSource yields the open inventory index (inventory.Service); nil
// until it is open.
type IndexSource interface {
	Index() *inventory.Index
}

// Reason details on failed_precondition errors.
const (
	// ReasonSourceChanged: the requested version is no longer what the
	// source holds (edited, replaced or deleted since its inventory).
	ReasonSourceChanged = "source_changed"
)

func sourceChanged(format string, a ...any) error {
	return apiv1.Errorf(apiv1.CodeFailedPrecondition, format, a...).WithDetail("reason", ReasonSourceChanged)
}

// Server serves this node's share content to authenticated share peers on
// the agent peer listener (mutual TLS, ServerTLS):
//
//	GET /peer/v1/shares/{share}/inventory?base=N   meridian.inventory/v1 (304 when current)
//	GET /peer/v1/shares/{share}/manifest?path=&hash=  meridian.file_manifest/v1
//	GET /peer/v1/shares/{share}/chunk?path=&hash=&index=  raw chunk bytes
//
// A request is served only when the caller's certificate is a cluster
// node certificate, the caller is a receiving member of the share in this
// node's applied snapshot, this node's membership sends and is active,
// unpaused and inside its schedule. Only indexed (hashed) versions are
// served; a file that changed on disk since is refused as source_changed.
type Server struct {
	Creds     Credentials
	Shares    ShareState
	Inventory IndexSource
	Now       func() time.Time
	Log       *slog.Logger
	// MaxConcurrent bounds manifest and chunk requests served at once
	// (default 16); more wait.
	MaxConcurrent int

	once  sync.Once
	sem   chan struct{}
	mu    sync.Mutex
	out   map[string]*Limiter // share -> outgoing per_node limiter
	cache *manifestCache

	// mutateChunk (tests) corrupts chunk index of path when it returns true.
	mutateChunk func(path string, index int) bool
}

func (s *Server) init() {
	s.once.Do(func() {
		n := s.MaxConcurrent
		if n <= 0 {
			n = 16
		}
		s.sem = make(chan struct{}, n)
		s.out = map[string]*Limiter{}
		s.cache = newManifestCache(64)
	})
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Log
}

// Routes registers the peer endpoints on mux.
func (s *Server) Routes(mux *http.ServeMux) {
	s.init()
	mux.HandleFunc("GET /peer/v1/shares/{share}/inventory", s.handleInventory)
	mux.HandleFunc("GET /peer/v1/shares/{share}/manifest", s.handleManifest)
	mux.HandleFunc("GET /peer/v1/shares/{share}/chunk", s.handleChunk)
}

// outLimiter returns the share's outgoing per-node limiter at the current
// policy rate.
func (s *Server) outLimiter(sh apiv1.NodeShare) *Limiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.out[sh.ShareID]
	if l == nil {
		l = NewLimiter(sh.Policy.Bandwidth.PerNode)
		s.out[sh.ShareID] = l
	}
	l.SetRate(sh.Policy.Bandwidth.PerNode)
	return l
}

type authorized struct {
	share apiv1.NodeShare
	peer  string
	self  string
	root  string
	ix    *inventory.Index
}

// authorize checks the caller for share requests. Under hashed placement
// (card 12) a receiving member also serves the share's other receivers:
// its inventory so they can verify the copies it holds before dropping
// theirs, and (card 12b) the manifests and chunks of the copies it holds
// members whose role sends serve.
func (s *Server) authorize(r *http.Request) (authorized, error) {
	var a authorized
	_, ca, self, ok := s.Creds.PeerCredentials()
	if !ok {
		return a, apiv1.NewError(apiv1.CodeUnavailable, "node is not enrolled")
	}
	if r.TLS == nil {
		return a, apiv1.NewError(apiv1.CodeUnauthenticated, "peer certificate required")
	}
	peer, err := verifyPeer(r.TLS.PeerCertificates, ca, "", s.now())
	if err != nil {
		return a, apiv1.Wrap(apiv1.CodeUnauthenticated, err, "peer certificate required")
	}
	id := r.PathValue("share")
	if err := apiv1.ValidateID(id, apiv1.PrefixShare); err != nil {
		return a, err
	}
	sh, st, ok := s.Shares.Share(id)
	if !ok {
		return a, apiv1.Errorf(apiv1.CodeNotFound, "share %s is not on this node", id)
	}
	allowed := false
	for _, p := range sh.Peers {
		if p.NodeID == peer && p.Role.Receives() {
			allowed = true
			break
		}
	}
	if !allowed {
		return a, apiv1.Errorf(apiv1.CodePermissionDenied, "node %s is not a receiving member of share %s", peer, id)
	}
	if !sh.Role.Sends() && !(sh.Role.Receives() && sh.Policy.Placement.Hashed()) {
		return a, apiv1.Errorf(apiv1.CodePermissionDenied, "this member of share %s does not send (%s)", id, sh.Role)
	}
	if st != apiv1.MemberActive || !s.Shares.TransfersAllowed(id, s.now()) {
		return a, apiv1.Errorf(apiv1.CodeUnavailable, "transfers of share %s are paused, outside the schedule or the folder is %s", id, st)
	}
	ix := s.Inventory.Index()
	if ix == nil {
		return a, apiv1.NewError(apiv1.CodeUnavailable, "inventory is not open")
	}
	ss, err := ix.Share(r.Context(), id)
	if err != nil {
		return a, err
	}
	if ss.Root == "" {
		return a, apiv1.Errorf(apiv1.CodeUnavailable, "share %s is not indexed", id)
	}
	return authorized{share: sh, peer: peer, self: self, root: ss.Root, ix: ix}, nil
}

func (s *Server) acquire(ctx context.Context) (func(), error) {
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// startWriter sets the success headers on first write, so an export that
// fails before producing output can still answer with an error envelope.
type startWriter struct {
	w       http.ResponseWriter
	started bool
}

func (sw *startWriter) Write(p []byte) (int, error) {
	if !sw.started {
		sw.started = true
		sw.w.Header().Set("Content-Type", "application/json; charset=utf-8")
		sw.w.WriteHeader(http.StatusOK)
	}
	return sw.w.Write(p)
}

func (s *Server) handleInventory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a, err := s.authorize(r)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	var base uint64
	if v := r.URL.Query().Get("base"); v != "" {
		if base, err = strconv.ParseUint(v, 10, 64); err != nil {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "base must be a generation number").WithField("base"))
			return
		}
	}
	sw := &startWriter{w: w}
	err = a.ix.WriteInventoryWith(r.Context(), sw, a.self, a.share.ShareID, base, r.URL.Query().Get("tombstones") == "1")
	switch {
	case err == nil:
	case errors.Is(err, inventory.ErrUpToDate) && !sw.started:
		w.WriteHeader(http.StatusNotModified)
	case !sw.started:
		httpapi.WriteError(w, err)
	default:
		// Mid-stream failure: abort so the peer sees a truncated document.
		panic(http.ErrAbortHandler)
	}
}

// fileParams reads and checks path and hash, and returns the indexed row
// of that exact version.
func fileParams(r *http.Request, a authorized) (string, inventory.Row, error) {
	q := r.URL.Query()
	p, h := q.Get("path"), q.Get("hash")
	if err := apiv1.ValidatePath(p); err != nil {
		return "", inventory.Row{}, err.(*apiv1.Error).WithField("path")
	}
	if !apiv1.ValidHash(h) {
		return "", inventory.Row{}, apiv1.NewError(apiv1.CodeInvalidArgument, "hash must be sha256:<hex>").WithField("hash")
	}
	row, ok, err := a.ix.Get(r.Context(), a.share.ShareID, p)
	if err != nil {
		return "", row, err
	}
	if !ok || row.Deleted || row.Kind != apiv1.KindFile || row.Hash != h {
		return "", row, sourceChanged("%s is no longer at version %s on this node", p, h)
	}
	return p, row, nil
}

// openVersion opens path below root and checks it is still the indexed
// version (regular file, same size and mtime).
func openVersion(root, p string, row inventory.Row) (*os.File, error) {
	rt, err := os.OpenRoot(root)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "share folder unavailable")
	}
	defer rt.Close()
	name := filepath.FromSlash(p)
	fi, err := rt.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, sourceChanged("%s was removed", p)
		}
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot read "+p)
	}
	if !fi.Mode().IsRegular() || fi.Size() != row.Size || fi.ModTime().UnixNano() != row.MtimeNs {
		return nil, sourceChanged("%s changed since it was indexed", p)
	}
	f, err := rt.Open(name)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot open "+p)
	}
	return f, nil
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a, err := s.authorize(r)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	p, row, err := fileParams(r, a)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	key := fmt.Sprintf("%s|%s|%s|%d|%d", a.share.ShareID, p, row.Hash, row.Size, row.MtimeNs)
	m, ok := s.cache.get(key)
	if !ok {
		release, err := s.acquire(r.Context())
		if err != nil {
			return
		}
		m, err = buildManifest(r.Context(), a, p, row)
		release()
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		s.cache.put(key, m)
	}
	httpapi.WriteJSON(w, http.StatusOK, m)
}

// buildManifest reads the file once, hashing every chunk and the whole
// content; the result must equal the indexed hash and the file must not
// change while it is read.
func buildManifest(ctx context.Context, a authorized, p string, row inventory.Row) (*apiv1.FileManifest, error) {
	f, err := openVersion(a.root, p, row)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cs := apiv1.ChunkSize(row.Size)
	m := &apiv1.FileManifest{Schema: apiv1.SchemaFileManifest, NodeID: a.self, ShareID: a.share.ShareID, Path: p,
		Size: row.Size, Hash: row.Hash, Mode: row.Mode, ModTime: time.Unix(0, row.MtimeNs).UTC(), ChunkSize: cs,
		Chunks: make([]string, 0, apiv1.ChunkCount(row.Size, cs))}
	full := sha256.New()
	buf := make([]byte, 256<<10)
	for off := int64(0); off < row.Size; off += cs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ch := sha256.New()
		n, err := io.CopyBuffer(io.MultiWriter(ch, full), io.NewSectionReader(f, off, min(cs, row.Size-off)), buf)
		if err != nil {
			return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "read "+p)
		}
		if n != min(cs, row.Size-off) {
			return nil, sourceChanged("%s shrank while it was read", p)
		}
		m.Chunks = append(m.Chunks, "sha256:"+hex.EncodeToString(ch.Sum(nil)))
	}
	if got := "sha256:" + hex.EncodeToString(full.Sum(nil)); got != row.Hash {
		return nil, sourceChanged("%s content no longer matches its indexed hash", p)
	}
	if fi, err := f.Stat(); err != nil || fi.Size() != row.Size || fi.ModTime().UnixNano() != row.MtimeNs {
		return nil, sourceChanged("%s changed while it was read", p)
	}
	return m, nil
}

func (s *Server) handleChunk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a, err := s.authorize(r)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	p, row, err := fileParams(r, a)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	cs := apiv1.ChunkSize(row.Size)
	idx, err := strconv.Atoi(r.URL.Query().Get("index"))
	if err != nil || idx < 0 || idx >= apiv1.ChunkCount(row.Size, cs) {
		httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "index out of range").WithField("index"))
		return
	}
	release, err := s.acquire(r.Context())
	if err != nil {
		return
	}
	defer release()
	f, err := openVersion(a.root, p, row)
	if err != nil {
		httpapi.WriteError(w, err)
		return
	}
	defer f.Close()
	off := int64(idx) * cs
	n := min(cs, row.Size-off)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	w.WriteHeader(http.StatusOK)
	var dst io.Writer = &limitedWriter{ctx: r.Context(), w: w, ls: []*Limiter{s.outLimiter(a.share)}}
	if s.mutateChunk != nil && s.mutateChunk(p, idx) {
		dst = &flipWriter{w: dst}
	}
	if _, err := io.Copy(dst, io.NewSectionReader(f, off, n)); err != nil && r.Context().Err() == nil {
		s.log().Debug("chunk send failed", "share", a.share.ShareID, "path", p, "peer", a.peer, "err", err)
	}
}

// flipWriter corrupts the first byte it writes (tests).
type flipWriter struct {
	w    io.Writer
	done bool
}

func (f *flipWriter) Write(p []byte) (int, error) {
	if !f.done && len(p) > 0 {
		f.done = true
		q := append([]byte(nil), p...)
		q[0] ^= 0xff
		return f.w.Write(q)
	}
	return f.w.Write(p)
}

// manifestCache keeps recently built manifests (LRU), so several
// receivers of one version cost one read of the file.
type manifestCache struct {
	mu    sync.Mutex
	max   int
	items map[string]*apiv1.FileManifest
	order []string
}

func newManifestCache(n int) *manifestCache {
	return &manifestCache{max: n, items: map[string]*apiv1.FileManifest{}}
}

func (c *manifestCache) get(k string) (*apiv1.FileManifest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.items[k]
	return m, ok
}

func (c *manifestCache) put(k string, m *apiv1.FileManifest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.items[k]; ok {
		return
	}
	c.items[k] = m
	c.order = append(c.order, k)
	for len(c.order) > c.max {
		delete(c.items, c.order[0])
		c.order = c.order[1:]
	}
}

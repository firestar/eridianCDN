package publish

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// Cache to share defaults (v43).
const (
	// DefaultShareQueue bounds pending share writes per edge; beyond it the
	// oldest is dropped (counted in cache_share_dropped).
	DefaultShareQueue = 256
	// shareTempPrefix names in-progress files: the inventory never indexes
	// ".eridian-partial-" names, so a half-written body or metadata file
	// is never replicated.
	shareTempPrefix = inventory.PartialPrefix + "cache-"
	// maxShareMeta bounds a metadata file.
	maxShareMeta = 256 << 10
	// shareAccessPersist: an own file loaded from the share has its
	// accessed_at rewritten at most this often (every rewrite replicates).
	shareAccessPersist = time.Hour
	// shareTempMaxAge: leftover temporary files older than this are removed
	// by the sweep.
	shareTempMaxAge = time.Hour
	// shareIndexName is the file name used for directory requests ("/",
	// "/docs/") when the service has no index document.
	shareIndexName = "index.html"
)

// shareCache is the edge side of cache to share (v43, api/v1/cacheshare.go)
// for one Proxy. It maps a request to a file in the service's cache share
// folder (NodeService.cache_share.path), writes fresh origin fills there
// asynchronously (bounded queue, oldest dropped), loads misses from the
// local copy, deletes purged copies and keeps what this edge wrote under
// share.max_total_bytes by evicting its least recently accessed files.
//
// Request path mapping (shareFile): the request path below the share
// folder; a path ending in "/" gets the service's index document (or
// "index.html"); a non-empty key query adds "@q-<12 hex of its SHA-256>"
// before the extension, key header values "@h-<12 hex>" likewise. Paths
// that are not portable share paths (see apiv1.ValidatePath), use ".eridian"
// names or contain an encoded slash are not written.
type shareCache struct {
	p *Proxy
	// queueLimit bounds pending jobs (0: DefaultShareQueue).
	queueLimit int

	mu      sync.Mutex
	jobs    []shareJob
	running bool
	idx     map[string]*shareIndex // service ID -> files this edge wrote

	sweeping atomic.Bool

	written, hits, dropped, evicted atomic.Uint64
}

// shareIndex tracks the files one edge wrote for one service.
type shareIndex struct {
	root  string
	files map[string]*shareOwn // cache key ->
	total int64
}

type shareOwn struct {
	file  string // share-relative
	size  int64
	atime time.Time
}

type shareJobKind int

const (
	shareJobWrite   shareJobKind = iota // copy a fill into the share
	shareJobRewrite                     // rewrite a metadata file (304, access time)
)

type shareJob struct {
	kind shareJobKind
	svc  apiv1.NodeService
	m    cacheMeta
	f    fillInfo
	meta apiv1.CacheShareMeta // shareJobRewrite: the new metadata
}

// shareCopy is a verified-looking local copy of an entry in the share.
type shareCopy struct {
	meta apiv1.CacheShareMeta
	file string // OS path of the body
}

var errShareSkip = errors.New("not written")

// selfID is this node's ID (the snapshot's), "" without one.
func (p *Proxy) selfID() string {
	if p.Snapshots == nil {
		return ""
	}
	if snap, ok := p.Snapshots.Snapshot(); ok {
		return snap.NodeID
	}
	return ""
}

// Counters returns written, hits, dropped and evicted since start.
func (s *shareCache) counters() (written, hits, dropped, evicted uint64) {
	return s.written.Load(), s.hits.Load(), s.dropped.Load(), s.evicted.Load()
}

// ---- path mapping ----

func short(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

// shareFile maps a request path, its key query and key header values to
// the body's share-relative path (see shareCache); false when the request
// cannot be stored as a portable share file.
func shareFile(svc *apiv1.NodeService, reqPath, query string, keyHdr http.Header) (string, bool) {
	if !strings.HasPrefix(reqPath, "/") || strings.Contains(reqPath, slashMark) {
		return "", false
	}
	rel := reqPath[1:]
	if rel == "" || strings.HasSuffix(rel, "/") {
		idx := svc.IndexDocument
		if idx == "" {
			idx = shareIndexName
		}
		rel += idx
	}
	segs := strings.Split(rel, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || inventory.IsInternalName(seg) {
			return "", false
		}
	}
	suffix := ""
	if query != "" {
		suffix += "@q-" + short(query)
	}
	if svc.Cache != nil && len(svc.Cache.KeyHeaders) > 0 {
		var b strings.Builder
		set := false
		for _, k := range svc.Cache.KeyHeaders {
			v := strings.Join(keyHdr.Values(k), ",")
			set = set || v != ""
			b.WriteString(k + "\x00" + v + "\x00")
		}
		if set {
			suffix += "@h-" + short(b.String())
		}
	}
	if suffix != "" {
		last := segs[len(segs)-1]
		ext := path.Ext(last)
		if ext == last || len(ext) > 16 {
			ext = ""
		}
		segs[len(segs)-1] = strings.TrimSuffix(last, ext) + suffix + ext
	}
	rel = strings.Join(segs, "/")
	if apiv1.ValidatePath(rel) != nil {
		return "", false
	}
	return rel, true
}

// shareDir resolves share-relative directory rel under root, refusing
// symbolic links and non-directories on the way; create makes missing
// directories.
func shareDir(root, rel string, create bool) (string, error) {
	dir := root
	if rel == "" || rel == "." {
		return dir, nil
	}
	for _, seg := range strings.Split(rel, "/") {
		dir = filepath.Join(dir, seg)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist) && create:
			if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", err
			}
			if fi, err = os.Lstat(dir); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		}
		if !fi.IsDir() {
			return "", fmt.Errorf("%s is not a directory", dir)
		}
	}
	return dir, nil
}

// shareFilePath is the OS path of share-relative file rel, or an error when
// a directory on the way is a link or the file is not a regular file.
func shareFilePath(root, rel string) (string, fs.FileInfo, error) {
	dir, err := shareDir(root, path.Dir(rel), false)
	if err != nil {
		return "", nil, err
	}
	p := filepath.Join(dir, path.Base(rel))
	fi, err := os.Lstat(p)
	if err != nil {
		return "", nil, err
	}
	if !fi.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%s is not a regular file", p)
	}
	return p, fi, nil
}

// writeAtomic writes src to dir/name through a temporary file in dir and
// renames it in; want >= 0 is the size src must have. It returns the size
// and hex SHA-256 written.
func writeAtomic(dir, name string, src io.Reader, want int64) (int64, string, error) {
	tmp, err := os.CreateTemp(dir, shareTempPrefix+"*")
	if err != nil {
		return 0, "", err
	}
	fail := func(err error) (int64, string, error) {
		tmp.Close()
		os.Remove(tmp.Name())
		return 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), src)
	if err == nil && want >= 0 && n != want {
		err = fmt.Errorf("wrote %d bytes, want %d", n, want)
	}
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return 0, "", err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		os.Remove(tmp.Name())
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func metaName(key string) string { return key + ".json" }

// readShareMeta reads and validates key's metadata under root.
func readShareMeta(root, key string) (apiv1.CacheShareMeta, error) {
	var m apiv1.CacheShareMeta
	p, fi, err := shareFilePath(root, apiv1.CacheShareMetaDir+"/"+metaName(key))
	if err != nil {
		return m, err
	}
	if fi.Size() > maxShareMeta {
		return m, errors.New("metadata too large")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return m, err
	}
	if err := apiv1.Decode(b, apiv1.SchemaCacheShareMeta, &m); err != nil {
		return m, err
	}
	if m.Key != key {
		return m, errors.New("metadata names another key")
	}
	return m, nil
}

func writeShareMeta(root string, m apiv1.CacheShareMeta) error {
	dir, err := shareDir(root, apiv1.CacheShareMetaDir, true)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	_, _, err = writeAtomic(dir, metaName(m.Key), bytes.NewReader(b), int64(len(b)))
	return err
}

// removeShared deletes m's metadata and, when it still belongs to m, its
// body.
func removeShared(root string, m apiv1.CacheShareMeta) {
	if p, _, err := shareFilePath(root, apiv1.CacheShareMetaDir+"/"+metaName(m.Key)); err == nil {
		os.Remove(p)
	}
	if p, fi, err := shareFilePath(root, m.File); err == nil && fi.Size() == m.Size {
		os.Remove(p)
	}
}

// sharePurge reports whether a share copy is invalid under svc's purges
// (ignore) and whether it is safe to delete: stored below the purge floor
// or matched by a later purge. A mark above the current sequence is only
// ignored: the writer may simply have a newer snapshot than this edge.
func sharePurge(svc *apiv1.NodeService, m *apiv1.CacheShareMeta) (ignore, del bool) {
	cm := cacheMeta{Mark: m.PurgeMark, Path: m.Path}
	if !purged(svc, &cm) {
		return false, false
	}
	return true, m.PurgeMark <= svc.PurgeSeq
}

// ---- reading ----

// lookup returns the share copy of key for a request of objPath with key
// query q and key headers keyHdr, and whether it is still fresh; nil when
// there is none usable. Purged copies are deleted.
func (s *shareCache) lookup(svc *apiv1.NodeService, key, objPath, q string, keyHdr http.Header, now time.Time) (*shareCopy, bool) {
	cs := svc.CacheShare
	if cs == nil || !svc.Cache.ShareOn() {
		return nil, false
	}
	m, err := readShareMeta(cs.Path, key)
	if err != nil {
		return nil, false
	}
	if m.ServiceID != svc.ServiceID || m.Query != q || !syncPathOK(svc, m.Path, objPath) {
		return nil, false
	}
	if rel, ok := shareFile(svc, m.Path, q, keyHdr); !ok || rel != m.File {
		return nil, false
	}
	if s.p.uncached.outdates(key, m.StoredAt, now) {
		return nil, false // written or replicated late
	}
	if ignore, del := sharePurge(svc, &m); ignore {
		if del {
			removeShared(cs.Path, m)
			s.forget(svc.ServiceID, key)
		}
		return nil, false
	}
	p, fi, err := shareFilePath(cs.Path, m.File)
	if err != nil || fi.Size() != m.Size || m.Size > s.p.objectLimit(svc) {
		return nil, false
	}
	return &shareCopy{meta: m, file: p}, now.Before(m.ExpiresAt)
}

// load copies c into the edge cache, verifying size and SHA-256, with
// headers hdr, storedAt, freshness end fresh and purge mark mark.
func (s *shareCache) load(svc *apiv1.NodeService, c *shareCopy, hdr http.Header, storedAt, fresh time.Time, mark uint64) error {
	f, err := os.Open(c.file)
	if err != nil {
		return err
	}
	defer f.Close()
	cw, err := s.p.cache.begin()
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(cw, h), io.LimitReader(f, c.meta.Size+1))
	if err == nil && n != c.meta.Size {
		err = fmt.Errorf("share copy is %d bytes, metadata says %d", n, c.meta.Size)
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != c.meta.SHA256 {
		err = errors.New("share copy does not match its sha256")
	}
	if err != nil {
		cw.abort()
		return err
	}
	if now := s.p.now(); storedAt.After(now) {
		storedAt = now
	}
	meta := cacheMeta{Key: c.meta.Key, ServiceID: svc.ServiceID, Path: c.meta.Path, Header: pick(hdr, storedHeaders),
		StoredAt: storedAt, FreshTill: fresh, Mark: mark, FromShare: true}
	if err := cw.commit(meta); err != nil {
		return err
	}
	s.touched(svc, c)
	return nil
}

// touched records an access to c: own files get a newer access time (in
// memory, and in the metadata at most every shareAccessPersist).
func (s *shareCache) touched(svc *apiv1.NodeService, c *shareCopy) {
	self := s.p.selfID()
	if c.meta.WriterNodeID != self || svc.CacheShare == nil || !svc.CacheShare.Write {
		return
	}
	now := s.p.now()
	s.mu.Lock()
	if ix := s.idx[svc.ServiceID]; ix != nil && ix.root == svc.CacheShare.Path {
		if o := ix.files[c.meta.Key]; o != nil {
			o.atime = now
		}
	}
	s.mu.Unlock()
	if now.Sub(c.meta.AccessedAt) >= shareAccessPersist {
		m := c.meta
		m.AccessedAt = now.UTC()
		s.enqueue(shareJob{kind: shareJobRewrite, svc: *svc, meta: m})
	}
}

// refreshed rewrites c's metadata after the origin confirmed it (304).
func (s *shareCache) refreshed(svc *apiv1.NodeService, c *shareCopy, hdr http.Header, storedAt, fresh time.Time, mark uint64) {
	if svc.CacheShare == nil || !svc.CacheShare.Write {
		return
	}
	m := c.meta
	m.Header = pick(hdr, storedHeaders)
	m.ETag, m.LastModified = hdr.Get("Etag"), hdr.Get("Last-Modified")
	m.StoredAt, m.ExpiresAt, m.PurgeMark = storedAt.UTC(), fresh.UTC(), mark
	s.enqueue(shareJob{kind: shareJobRewrite, svc: *svc, meta: m})
}

// ---- writing ----

// filled is called by the proxy after it stored m from the origin.
func (s *shareCache) filled(svc *apiv1.NodeService, m cacheMeta, f fillInfo) {
	cs := svc.CacheShare
	if cs == nil || !cs.Write || !svc.Cache.ShareOn() {
		return
	}
	pol := svc.Cache
	if fillShareable(pol, &m, &f, s.p.now(), pol.Share.MaxObjectBytes, apiv1.CacheShareMinTTL*time.Second) != "" {
		return
	}
	if _, ok := shareFile(svc, m.Path, f.query, f.keyHeaders); !ok {
		return
	}
	s.enqueue(shareJob{kind: shareJobWrite, svc: *svc, m: m, f: f})
}

// enqueue adds j, dropping the oldest job when the queue is full, and
// starts the worker.
func (s *shareCache) enqueue(j shareJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := s.queueLimit
	if limit <= 0 {
		limit = DefaultShareQueue
	}
	for len(s.jobs) >= limit {
		s.dropped.Add(1)
		s.jobs = s.jobs[1:]
	}
	s.jobs = append(s.jobs, j)
	if !s.running {
		s.running = true
		s.p.bg.Add(1)
		go s.work()
	}
}

func (s *shareCache) work() {
	defer s.p.bg.Done()
	for {
		s.mu.Lock()
		if len(s.jobs) == 0 {
			s.running = false
			s.mu.Unlock()
			return
		}
		j := s.jobs[0]
		s.jobs = s.jobs[1:]
		s.mu.Unlock()
		var err error
		switch j.kind {
		case shareJobWrite:
			err = s.write(j)
		case shareJobRewrite:
			err = s.rewrite(j)
		}
		switch {
		case err == nil:
		case errors.Is(err, errShareSkip):
		default:
			s.dropped.Add(1)
			s.p.log().Warn("cache share write failed", "service", j.svc.ServiceID, "err", err)
		}
	}
}

// write copies one fill from the edge cache into the share.
func (s *shareCache) write(j shareJob) error {
	cs := j.svc.CacheShare
	root := cs.Path
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return fmt.Errorf("share folder %s is not available", root)
	}
	rel, ok := shareFile(&j.svc, j.m.Path, j.f.query, j.f.keyHeaders)
	if !ok {
		return errShareSkip
	}
	f, cm, err := s.p.cache.open(j.m.Key)
	if err != nil {
		return errShareSkip // evicted or purged meanwhile
	}
	defer f.Close()
	if !cm.StoredAt.Equal(j.m.StoredAt) || cm.Size != j.m.Size || cm.FromShare || cm.Synced {
		return errShareSkip // replaced meanwhile; a newer fill writes itself
	}
	dir, err := shareDir(root, path.Dir(rel), true)
	if err != nil {
		return err
	}
	n, sum, err := writeAtomic(dir, path.Base(rel), f, cm.Size)
	if err != nil {
		return err
	}
	now := s.p.now()
	self := s.p.selfID()
	meta := apiv1.CacheShareMeta{Schema: apiv1.SchemaCacheShareMeta, ServiceID: j.svc.ServiceID, Key: cm.Key, Path: cm.Path,
		Query: j.f.query, File: rel, Status: http.StatusOK, Header: cm.Header, ETag: cm.Header.Get("Etag"),
		LastModified: cm.Header.Get("Last-Modified"), StoredAt: cm.StoredAt.UTC(), ExpiresAt: cm.FreshTill.UTC(),
		PurgeMark: cm.Mark, Size: n, SHA256: sum, WriterNodeID: self, AccessedAt: now.UTC()}
	if err := writeShareMeta(root, meta); err != nil {
		return err
	}
	s.written.Add(1)
	s.track(&j.svc, meta, now)
	return nil
}

// rewrite replaces a metadata file when its body is still the one it
// describes.
func (s *shareCache) rewrite(j shareJob) error {
	cs := j.svc.CacheShare
	cur, err := readShareMeta(cs.Path, j.meta.Key)
	if err != nil || cur.SHA256 != j.meta.SHA256 || cur.File != j.meta.File {
		return errShareSkip
	}
	if err := j.meta.Validate(); err != nil {
		return errShareSkip
	}
	return writeShareMeta(cs.Path, j.meta)
}

// ---- own files: index, eviction, sweep ----

// indexLocked returns svc's own-file index, (re)building it from the
// metadata files when missing or for another folder. Callers hold s.mu;
// it is released while the folder is read.
func (s *shareCache) indexLocked(svc *apiv1.NodeService, self string) *shareIndex {
	root := svc.CacheShare.Path
	if ix := s.idx[svc.ServiceID]; ix != nil && ix.root == root {
		return ix
	}
	s.mu.Unlock()
	ix := s.scan(svc, self, nil)
	s.mu.Lock()
	if cur := s.idx[svc.ServiceID]; cur != nil && cur.root == root {
		return cur
	}
	if s.idx == nil {
		s.idx = map[string]*shareIndex{}
	}
	s.idx[svc.ServiceID] = ix
	return ix
}

// scan reads every metadata file of svc in its folder: purged copies are
// deleted, leftover temporary files removed, and the files self wrote
// returned as an index. visit, when set, sees every valid metadata of svc.
func (s *shareCache) scan(svc *apiv1.NodeService, self string, visit func(apiv1.CacheShareMeta)) *shareIndex {
	root := svc.CacheShare.Path
	ix := &shareIndex{root: root, files: map[string]*shareOwn{}}
	dir, err := shareDir(root, apiv1.CacheShareMetaDir, false)
	if err != nil {
		return ix
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ix
	}
	now := s.p.now()
	for _, e := range ents {
		name := e.Name()
		if strings.HasPrefix(name, shareTempPrefix) {
			if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > shareTempMaxAge {
				os.Remove(filepath.Join(dir, name))
			}
			continue
		}
		key, ok := strings.CutSuffix(name, ".json")
		if !ok || !apiv1.ValidCacheKey(key) {
			continue
		}
		m, err := readShareMeta(root, key)
		if err != nil || m.ServiceID != svc.ServiceID {
			continue
		}
		if ignore, del := sharePurge(svc, &m); ignore {
			if del {
				removeShared(root, m)
			}
			continue
		}
		if visit != nil {
			visit(m)
		}
		if self == "" || m.WriterNodeID != self {
			continue
		}
		at := m.AccessedAt
		if at.IsZero() {
			at = m.StoredAt
		}
		ix.files[key] = &shareOwn{file: m.File, size: m.Size, atime: at}
		ix.total += m.Size
	}
	return ix
}

// track adds a file this edge wrote and evicts over the service's cap.
func (s *shareCache) track(svc *apiv1.NodeService, m apiv1.CacheShareMeta, now time.Time) {
	s.mu.Lock()
	ix := s.indexLocked(svc, m.WriterNodeID)
	if old := ix.files[m.Key]; old != nil {
		ix.total -= old.size
	}
	ix.files[m.Key] = &shareOwn{file: m.File, size: m.Size, atime: now}
	ix.total += m.Size
	victims := evictable(ix, svc.Cache.Share.MaxTotalBytes)
	s.mu.Unlock()
	s.evict(svc, m.WriterNodeID, victims)
}

// evictable removes from ix the least recently accessed files until the
// rest fit in limit and returns them by key.
func evictable(ix *shareIndex, limit int64) map[string]*shareOwn {
	if ix.total <= limit {
		return nil
	}
	keys := make([]string, 0, len(ix.files))
	for k := range ix.files {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return ix.files[a].atime.Compare(ix.files[b].atime) })
	out := map[string]*shareOwn{}
	for _, k := range keys {
		if ix.total <= limit {
			break
		}
		out[k] = ix.files[k]
		ix.total -= ix.files[k].size
		delete(ix.files, k)
	}
	return out
}

// evict deletes the victims' files when their metadata still says self
// wrote them.
func (s *shareCache) evict(svc *apiv1.NodeService, self string, victims map[string]*shareOwn) {
	root := svc.CacheShare.Path
	for key, o := range victims {
		m, err := readShareMeta(root, key)
		if err != nil || m.WriterNodeID != self || m.File != o.file {
			continue // replaced by another edge: no longer ours
		}
		removeShared(root, m)
		s.evicted.Add(1)
	}
}

func (s *shareCache) forget(serviceID, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ix := s.idx[serviceID]; ix != nil {
		if o := ix.files[key]; o != nil {
			ix.total -= o.size
			delete(ix.files, key)
		}
	}
}

// sweep applies purges to the share copies of svcs (deleting purged
// files, replicated late copies included), rebuilds the own-file indexes
// and evicts over each cap. It runs from the proxy's purge sweep.
func (s *shareCache) sweep(svcs []apiv1.NodeService) {
	self := s.p.selfID()
	live := map[string]bool{}
	for i := range svcs {
		svc := &svcs[i]
		if svc.CacheShare == nil || !svc.Cache.ShareOn() {
			continue
		}
		live[svc.ServiceID] = true
		ix := s.scan(svc, self, nil)
		var victims map[string]*shareOwn
		if svc.CacheShare.Write {
			s.mu.Lock()
			if old := s.idx[svc.ServiceID]; old != nil && old.root == ix.root {
				for k, o := range ix.files { // keep newer in-memory access times
					if p := old.files[k]; p != nil && p.atime.After(o.atime) {
						o.atime = p.atime
					}
				}
			}
			victims = evictable(ix, svc.Cache.Share.MaxTotalBytes)
			if s.idx == nil {
				s.idx = map[string]*shareIndex{}
			}
			s.idx[svc.ServiceID] = ix
			s.mu.Unlock()
		}
		s.evict(svc, self, victims)
	}
	s.mu.Lock()
	for id := range s.idx {
		if !live[id] {
			delete(s.idx, id)
		}
	}
	s.mu.Unlock()
}

// sweepAsync runs sweep in the background unless one is running.
func (s *shareCache) sweepAsync(svcs []apiv1.NodeService) {
	if len(svcs) == 0 || !s.sweeping.CompareAndSwap(false, true) {
		return
	}
	s.p.bg.Add(1)
	go func() {
		defer s.p.bg.Done()
		defer s.sweeping.Store(false)
		s.sweep(svcs)
	}()
}

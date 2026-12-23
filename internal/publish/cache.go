package publish

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// diskCache stores proxied responses under dir (card 26): per entry a body
// file <key>-<random>.body and a metadata file <key>.meta, in a two-hex
// fan-out directory. Bodies are written to tmp/ and renamed in, then the
// metadata is replaced atomically, so a crash leaves either the old entry,
// the new one, or an orphan body that the next open removes. The index is
// kept in memory; least recently used entries are evicted beyond max.
type diskCache struct {
	dir string
	max int64

	mu    sync.Mutex
	idx   map[string]*cacheEntry
	total int64
}

// cacheMeta is an entry's persisted metadata.
type cacheMeta struct {
	Key       string      `json:"key"`
	ServiceID string      `json:"service_id"`
	Path      string      `json:"path"` // request path (purge matching; see slashMark)
	Body      string      `json:"body"` // body file name
	Size      int64       `json:"size"`
	Header    http.Header `json:"header"`
	StoredAt  time.Time   `json:"stored_at"`
	FreshTill time.Time   `json:"fresh_till"`
	// Mark is the service's purge sequence when the entry was fetched.
	Mark uint64 `json:"mark"`
	// Synced: the body came from a peer edge (v42 cache sync), not from
	// the origin; it is never announced again.
	Synced bool `json:"synced,omitempty"`
	// FromShare: the body was loaded from the service's cache share (v43
	// cache to share); it is never written back nor announced.
	FromShare bool `json:"from_share,omitempty"`
}

type cacheEntry struct {
	meta  cacheMeta
	atime time.Time
}

const (
	metaSuffix = ".meta"
	bodySuffix = ".body"
	maxMetaLen = 256 << 10
)

func validKey(k string) bool {
	if len(k) != 64 {
		return false
	}
	_, err := hex.DecodeString(k)
	return err == nil
}

// openCache loads the index from dir, removing temporary files, unreadable
// metadata and bodies no entry references.
func openCache(dir string, max int64, now time.Time) (*diskCache, error) {
	c := &diskCache{dir: dir, max: max, idx: map[string]*cacheEntry{}}
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o700); err != nil {
		return nil, err
	}
	tmps, _ := os.ReadDir(filepath.Join(dir, "tmp"))
	for _, t := range tmps {
		os.Remove(filepath.Join(dir, "tmp", t.Name()))
	}
	referenced := map[string]bool{}
	var bodies []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && filepath.Dir(p) != dir {
				return filepath.SkipDir
			}
			return nil
		}
		switch name := d.Name(); {
		case strings.HasSuffix(name, metaSuffix):
			m, ok := readMeta(p)
			if !ok || m.Key != strings.TrimSuffix(name, metaSuffix) {
				os.Remove(p)
				return nil
			}
			fi, err := os.Stat(filepath.Join(filepath.Dir(p), m.Body))
			if err != nil || fi.Size() != m.Size {
				os.Remove(p)
				return nil
			}
			referenced[filepath.Join(filepath.Dir(p), m.Body)] = true
			c.idx[m.Key] = &cacheEntry{meta: m, atime: now}
			c.total += m.Size
		case strings.HasSuffix(name, bodySuffix):
			bodies = append(bodies, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, b := range bodies {
		if !referenced[b] {
			os.Remove(b)
		}
	}
	c.mu.Lock()
	c.evictLocked()
	c.mu.Unlock()
	return c, nil
}

func readMeta(p string) (cacheMeta, bool) {
	var m cacheMeta
	b, err := os.ReadFile(p)
	if err != nil || len(b) > maxMetaLen || json.Unmarshal(b, &m) != nil {
		return m, false
	}
	if !validKey(m.Key) || m.Body != filepath.Base(m.Body) || !strings.HasPrefix(m.Body, m.Key+"-") || !strings.HasSuffix(m.Body, bodySuffix) || m.Size < 0 {
		return m, false
	}
	return m, true
}

func (c *diskCache) shard(key string) string { return filepath.Join(c.dir, key[:2]) }

// get returns a copy of key's metadata.
func (c *diskCache) get(key string, now time.Time) (cacheMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.idx[key]
	if !ok {
		return cacheMeta{}, false
	}
	e.atime = now
	m := e.meta
	m.Header = m.Header.Clone()
	return m, true
}

// open opens key's body; the metadata returned matches the file.
func (c *diskCache) open(key string) (*os.File, cacheMeta, error) {
	c.mu.Lock()
	e, ok := c.idx[key]
	if !ok {
		c.mu.Unlock()
		return nil, cacheMeta{}, fs.ErrNotExist
	}
	m := e.meta
	m.Header = m.Header.Clone()
	f, err := os.Open(filepath.Join(c.shard(key), m.Body))
	c.mu.Unlock()
	return f, m, err
}

// spill closes the partial body and reopens it for reading; closing the
// reader removes it (used when a response turns out too large to cache).
func (w *cacheWriter) spill() (io.ReadCloser, error) {
	p := filepath.Join(w.c.dir, "tmp", w.name)
	if err := w.f.Close(); err != nil {
		os.Remove(p)
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		os.Remove(p)
		return nil, err
	}
	return &removingFile{File: f, path: p}, nil
}

type removingFile struct {
	*os.File
	path string
}

func (r *removingFile) Close() error {
	err := r.File.Close()
	os.Remove(r.path)
	return err
}

// cacheWriter streams one body into tmp/.
type cacheWriter struct {
	c    *diskCache
	f    *os.File
	name string
	n    int64
}

func (c *diskCache) begin() (*cacheWriter, error) {
	var r [8]byte
	rand.Read(r[:])
	name := hex.EncodeToString(r[:])
	f, err := os.OpenFile(filepath.Join(c.dir, "tmp", name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &cacheWriter{c: c, f: f, name: name}, nil
}

func (w *cacheWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	w.n += int64(n)
	return n, err
}

func (w *cacheWriter) abort() {
	w.f.Close()
	os.Remove(filepath.Join(w.c.dir, "tmp", w.name))
}

// commit installs the body under m.Key, replacing any previous entry.
func (w *cacheWriter) commit(m cacheMeta) error {
	c := w.c
	if err := w.f.Sync(); err != nil {
		w.abort()
		return err
	}
	if err := w.f.Close(); err != nil {
		os.Remove(filepath.Join(c.dir, "tmp", w.name))
		return err
	}
	shard := c.shard(m.Key)
	if err := os.MkdirAll(shard, 0o700); err != nil {
		os.Remove(filepath.Join(c.dir, "tmp", w.name))
		return err
	}
	m.Body, m.Size = m.Key+"-"+w.name+bodySuffix, w.n
	if err := os.Rename(filepath.Join(c.dir, "tmp", w.name), filepath.Join(shard, m.Body)); err != nil {
		os.Remove(filepath.Join(c.dir, "tmp", w.name))
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.writeMetaLocked(m); err != nil {
		os.Remove(filepath.Join(shard, m.Body))
		return err
	}
	if old, ok := c.idx[m.Key]; ok {
		c.total -= old.meta.Size
		if old.meta.Body != m.Body {
			os.Remove(filepath.Join(shard, old.meta.Body))
		}
	}
	c.idx[m.Key] = &cacheEntry{meta: m, atime: m.StoredAt}
	c.total += m.Size
	c.evictLocked()
	return nil
}

func (c *diskCache) writeMetaLocked(m cacheMeta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := filepath.Join(c.dir, "tmp", m.Key+metaSuffix)
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(c.shard(m.Key), m.Key+metaSuffix))
}

// update rewrites key's metadata (after a 304 revalidation of the entry
// with body file body); false when the entry is gone or was replaced.
func (c *diskCache) update(key, body string, fn func(*cacheMeta)) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.idx[key]
	if !ok || e.meta.Body != body {
		return false
	}
	m := e.meta
	m.Header = m.Header.Clone()
	fn(&m)
	if c.writeMetaLocked(m) != nil {
		return false
	}
	e.meta = m
	return true
}

func (c *diskCache) removeLocked(key string) {
	e, ok := c.idx[key]
	if !ok {
		return
	}
	delete(c.idx, key)
	c.total -= e.meta.Size
	os.Remove(filepath.Join(c.shard(key), key+metaSuffix))
	os.Remove(filepath.Join(c.shard(key), e.meta.Body))
}

func (c *diskCache) remove(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(key)
}

// sweep removes every entry drop reports; it returns how many.
func (c *diskCache) sweep(drop func(*cacheMeta) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for k, e := range c.idx {
		if drop(&e.meta) {
			c.removeLocked(k)
			n++
		}
	}
	return n
}

// evictLocked drops least recently used entries until the cache is at
// most 90% of max.
func (c *diskCache) evictLocked() {
	if c.total <= c.max {
		return
	}
	es := make([]*cacheEntry, 0, len(c.idx))
	for _, e := range c.idx {
		es = append(es, e)
	}
	slices.SortFunc(es, func(a, b *cacheEntry) int { return a.atime.Compare(b.atime) })
	for _, e := range es {
		if c.total <= c.max/10*9 {
			break
		}
		c.removeLocked(e.meta.Key)
	}
}

// resize changes the bound and evicts at once when over it (card ST3
// edge.cache_max_bytes, applied live).
func (c *diskCache) resize(max int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.max = max
	c.evictLocked()
}

// limit is the bound in use.
func (c *diskCache) limit() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.max
}

// stats reports entries and bytes.
func (c *diskCache) stats() (int, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.idx), c.total
}

var errTooLarge = errors.New("response exceeds the cacheable size")

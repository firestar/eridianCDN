package publish

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"

	apiv1 "eridian/api/v1"
)

// Compressed variants (package A, contract section 6). A request that finds
// no variant gets the plain body and queues a job; one background worker
// compresses it to disk for later requests. A variant's key contains the
// identity of the body it was made from, and it is only looked up after that
// body was found valid: a purged or replaced body cannot come back through
// its variant.

const (
	// variantVersion is part of every key: raise it when an encoder or its
	// settings change.
	variantVersion = "1"
	variantMinSize = 1 << 10
	variantMaxSize = 8 << 20
	// variantMinDisk is the least bound of the store; above it, a tenth of
	// the edge cache.
	variantMinDisk = 64 << 20
	variantQueue   = 64
	// variantRest is how many times as long as a job took the worker rests
	// after it: it uses at most a quarter of one CPU.
	variantRest = 3
	// variantUselessMax bounds the bodies remembered as not worth it.
	variantUselessMax = 8192
	// variantBackoff is the pause after the store failed (disk full).
	variantBackoff = time.Minute
	// variantSettle: a share file changed this recently may change again
	// within the resolution of its modification time.
	variantSettle = 2 * time.Second
	// variantFileCheck is how often variants of share files that are gone
	// or changed are looked for.
	variantFileCheck = 10 * time.Minute

	gzipLevel     = 6
	brotliQuality = 5
	brotliWindow  = 19 // 512 KiB
)

// Headers of a variant's metadata: what it was made from.
const (
	metaVariantBody = "Variant-Body" // cache entry's body file
	metaVariantFile = "Variant-File" // or the share file with size and time
	metaVariantSize = "Variant-Size"
	metaVariantTime = "Variant-Time"
)

var (
	errNotUseful   = errors.New("compression saves too little")
	errBodyChanged = errors.New("the body changed or is gone")
	errStopping    = errors.New("the edge is stopping")
)

// variantJob is one body to compress.
type variantJob struct {
	key, service, coding string
	size                 int64
	body                 string // cache entry's body file, or
	path                 string // a share file, which must still be info
	info                 os.FileInfo
}

// variantStore holds the variants of an edge. Its zero value is ready; the
// disk store is opened by the worker, so that no request waits for it.
type variantStore struct {
	disk   atomic.Pointer[diskCache]
	openMu sync.Mutex

	mu      sync.Mutex
	queue   []variantJob
	pending map[string]bool     // queued or being made, by key
	useless map[string]struct{} // by key
	retry   time.Time           // no jobs before this
	running bool
	stopped bool
	quit    chan struct{}
	wg      sync.WaitGroup

	busy      atomic.Int64 // nanoseconds spent on jobs
	fileCheck time.Time    // last look at the share files (tick only)
}

func variantKey(service, identity, coding string) string {
	d := sha256.New()
	for _, s := range []string{"eridian.variant/" + variantVersion, service, coding, identity} {
		io.WriteString(d, s)
		d.Write([]byte{0})
	}
	return hex.EncodeToString(d.Sum(nil))
}

func variantLimit(cache int64) int64 { return max(cache/10, variantMinDisk) }

// openVariants returns the disk store, bounded by the cache size in use;
// nil without create when there is none yet.
func (p *Proxy) openVariants(create bool) (*diskCache, error) {
	if err := p.init(); err != nil {
		return nil, err
	}
	v := &p.variants
	v.openMu.Lock()
	defer v.openMu.Unlock()
	limit := variantLimit(p.cache.limit())
	if d := v.disk.Load(); d != nil {
		if d.limit() != limit {
			d.resize(limit)
		}
		return d, nil
	}
	dir := filepath.Join(filepath.Dir(p.Dir), "variants")
	if !create {
		if _, err := os.Stat(dir); err != nil {
			return nil, nil
		}
	}
	d, err := openCache(dir, limit, p.now())
	if err != nil {
		return nil, err
	}
	v.disk.Store(d)
	return d, nil
}

// variant opens the variant key.
func (p *Proxy) variant(key string) (*os.File, int64, bool) {
	d := p.variants.disk.Load()
	if d == nil {
		return nil, 0, false
	}
	if _, ok := d.get(key, p.now()); !ok { // also marks it as used
		return nil, 0, false
	}
	f, m, err := d.open(key)
	if err != nil {
		return nil, 0, false
	}
	return f, m.Size, true
}

// queueVariant asks for a variant of ent. It never waits: with a full queue
// a later request asks again.
func (p *Proxy) queueVariant(key, service, coding string, ent *entity) {
	v := &p.variants
	v.mu.Lock()
	ok := v.wantedLocked(key)
	v.mu.Unlock()
	if !ok {
		return
	}
	job := variantJob{key: key, service: service, coding: coding, size: ent.size, body: ent.body, path: ent.path}
	if ent.body == "" {
		fi, err := ent.file.Stat()
		if err != nil {
			return
		}
		job.info = fi
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.wantedLocked(key) {
		return
	}
	if v.pending == nil {
		v.pending, v.quit = map[string]bool{}, make(chan struct{})
	}
	v.pending[key] = true
	v.queue = append(v.queue, job)
	if !v.running {
		v.running = true
		v.wg.Add(1)
		go p.makeVariants()
	}
}

func (v *variantStore) wantedLocked(key string) bool {
	if v.stopped || v.pending[key] || len(v.queue) >= variantQueue || time.Now().Before(v.retry) {
		return false
	}
	_, useless := v.useless[key]
	return !useless
}

// stop ends the worker, also in the middle of a job, and waits for it.
func (v *variantStore) stop() {
	v.mu.Lock()
	if !v.stopped {
		v.stopped = true
		if v.quit != nil {
			close(v.quit)
		}
	}
	v.mu.Unlock()
	v.wg.Wait()
}

// makeVariants is the worker. It ends when the queue is empty.
func (p *Proxy) makeVariants() {
	v := &p.variants
	defer v.wg.Done()
	var enc encoders
	for {
		v.mu.Lock()
		if v.stopped || len(v.queue) == 0 {
			v.running, v.queue = false, nil
			clear(v.pending)
			v.mu.Unlock()
			return
		}
		job := v.queue[0]
		v.queue = v.queue[1:]
		v.mu.Unlock()

		start := time.Now()
		err, broken := p.makeVariant(&job, &enc)
		took := time.Since(start)
		v.busy.Add(int64(took))

		v.mu.Lock()
		delete(v.pending, job.key)
		switch {
		case broken:
			v.retry = time.Now().Add(variantBackoff)
		case errors.Is(err, errNotUseful):
			if v.useless == nil || len(v.useless) >= variantUselessMax {
				v.useless = map[string]struct{}{}
			}
			v.useless[job.key] = struct{}{}
		}
		v.mu.Unlock()
		if broken {
			p.log().Warn("cannot store compressed variants", "err", err, "retry_after", variantBackoff)
		} else if err != nil {
			p.log().Debug("no compressed variant made", "service", job.service, "err", err)
		}
		t := time.NewTimer(variantRest * took)
		select {
		case <-t.C:
		case <-v.quit:
			t.Stop()
		}
	}
}

// makeVariant runs one job. broken says that the store failed, not the
// body.
func (p *Proxy) makeVariant(job *variantJob, enc *encoders) (err error, broken bool) {
	defer func() {
		if r := recover(); r != nil {
			// An encoder bug must not stop the edge, nor be tried again.
			*enc = encoders{}
			err, broken = fmt.Errorf("%w: encoder failed: %v", errNotUseful, r), false
		}
	}()
	d, err := p.openVariants(true)
	if err != nil {
		return err, true
	}
	if _, ok := d.get(job.key, p.now()); ok {
		return nil, false // made before a restart
	}
	src, meta, err := p.variantSource(job)
	if err != nil {
		return err, false
	}
	defer src.Close()
	cw, err := d.begin()
	if err != nil {
		return err, true
	}
	committed := false
	defer func() {
		if !committed {
			cw.abort()
		}
	}()
	out := bufio.NewWriterSize(&cappedWriter{w: cw, left: job.size - job.size/20}, 32<<10)
	w := enc.start(job.coding, out)
	in := &readErrors{Reader: &stoppableReader{r: src, quit: p.variants.quit}}
	n, err := io.Copy(w, io.LimitReader(in, job.size+1))
	if err == nil {
		err = w.Close()
	}
	if err == nil {
		err = out.Flush()
	}
	switch {
	case in.err != nil:
		return in.err, false
	case errors.Is(err, errNotUseful):
		return err, false
	case err != nil:
		return err, true
	case n != job.size || !job.unchanged(src):
		return errBodyChanged, false
	}
	committed = true // or cleaned up by commit
	if err := cw.commit(meta); err != nil {
		return err, true
	}
	if job.body != "" && !p.cache.hasBody(job.body) {
		d.remove(job.key) // purged or replaced meanwhile
	}
	return nil, false
}

// variantSource opens the body of job and describes the variant.
func (p *Proxy) variantSource(job *variantJob) (*os.File, cacheMeta, error) {
	meta := cacheMeta{Key: job.key, ServiceID: job.service, StoredAt: p.now(), Header: http.Header{"Content-Encoding": {job.coding}}}
	if job.body != "" {
		f, base, err := p.cache.open(bodyKey(job.body))
		if err != nil {
			return nil, meta, errBodyChanged
		}
		if base.Body != job.body {
			f.Close()
			return nil, meta, errBodyChanged
		}
		meta.Path, meta.Mark = base.Path, base.Mark
		meta.Header.Set(metaVariantBody, job.body)
		return f, meta, nil
	}
	if age := time.Since(job.info.ModTime()); age >= 0 && age < variantSettle {
		return nil, meta, errBodyChanged
	}
	f, err := os.Open(job.path)
	if err != nil {
		return nil, meta, errBodyChanged
	}
	// The path is opened outside the confinement of Edge.serveFile, so it
	// must be the very file that was served.
	if !job.unchanged(f) {
		f.Close()
		return nil, meta, errBodyChanged
	}
	meta.Header.Set(metaVariantFile, job.path)
	meta.Header.Set(metaVariantSize, strconv.FormatInt(job.size, 10))
	meta.Header.Set(metaVariantTime, strconv.FormatInt(job.info.ModTime().UnixNano(), 10))
	return f, meta, nil
}

// unchanged reports whether f is still the share file the job was made for.
// Cache bodies never change.
func (job *variantJob) unchanged(f *os.File) bool {
	if job.info == nil {
		return true
	}
	fi, err := f.Stat()
	return err == nil && os.SameFile(fi, job.info) && fi.Size() == job.size && fi.ModTime().Equal(job.info.ModTime())
}

// bodyKey is the cache key of a body file name (<key>-<random>.body).
func bodyKey(body string) string { return body[:min(len(body), 64)] }

// hasBody reports whether body is the body of a stored entry.
func (c *diskCache) hasBody(body string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.idx[bodyKey(body)]
	return ok && e.meta.Body == body
}

// encoders are kept while the worker runs, since they are large.
type encoders struct {
	gz *gzip.Writer
	br *brotli.Writer
}

func (e *encoders) start(coding string, w io.Writer) io.WriteCloser {
	if coding == codingBrotli {
		if e.br == nil {
			e.br = brotli.NewWriterOptions(w, brotli.WriterOptions{Quality: brotliQuality, LGWin: brotliWindow})
		} else {
			e.br.Reset(w)
		}
		return e.br
	}
	if e.gz == nil {
		e.gz, _ = gzip.NewWriterLevel(w, gzipLevel)
	} else {
		e.gz.Reset(w)
	}
	return e.gz
}

// cappedWriter fails with errNotUseful once more than left bytes came.
type cappedWriter struct {
	w    io.Writer
	left int64
}

func (c *cappedWriter) Write(b []byte) (int, error) {
	if c.left -= int64(len(b)); c.left < 0 {
		return 0, errNotUseful
	}
	return c.w.Write(b)
}

type stoppableReader struct {
	r    io.Reader
	quit <-chan struct{}
}

func (s *stoppableReader) Read(b []byte) (int, error) {
	select {
	case <-s.quit:
		return 0, errStopping
	default:
		return s.r.Read(b)
	}
}

// sweepVariants drops variants of purged, replaced or unpublished content,
// and of services that no longer compress; svcs are the proxy services by
// ID. The cache itself was swept before, so whatever a purge covers has no
// base entry any more.
func (p *Proxy) sweepVariants(svcs map[string]*apiv1.NodeService) {
	d, err := p.openVariants(false)
	if err != nil {
		p.log().Warn("cannot open compressed variants", "err", err)
		return
	}
	if d == nil || p.Snapshots == nil {
		return
	}
	snap, ok := p.Snapshots.Snapshot()
	if !ok {
		return
	}
	type use struct {
		plan  *compressionPlan
		proxy bool
	}
	uses := map[string]use{}
	add := func(s *apiv1.NodeService) {
		plan, _ := compileCompression(s)
		uses[s.ServiceID] = use{plan, s.OriginKind == apiv1.OriginProxy}
	}
	for i := range snap.Services {
		add(&snap.Services[i])
	}
	for _, s := range svcs {
		add(s)
	}
	n := d.sweep(func(m *cacheMeta) bool {
		u, ok := uses[m.ServiceID]
		if !ok || !u.plan.offers(m.Header.Get("Content-Encoding")) {
			return true
		}
		body := m.Header.Get(metaVariantBody)
		return u.proxy != (body != "") || (u.proxy && !p.cache.hasBody(body))
	})
	if now := p.now(); now.Sub(p.variants.fileCheck) >= variantFileCheck {
		p.variants.fileCheck = now
		n += d.sweepFiles()
	}
	if n > 0 {
		p.log().Info("compressed variants removed", "variants", n)
	}
}

// sweepFiles drops variants of share files that are gone or changed. The
// files are looked at without holding the store.
func (c *diskCache) sweepFiles() int {
	c.mu.Lock()
	files := map[string]http.Header{}
	for k, e := range c.idx {
		if e.meta.Header.Get(metaVariantFile) != "" {
			files[k] = e.meta.Header // never changed
		}
	}
	c.mu.Unlock()
	n := 0
	for k, h := range files {
		fi, err := os.Lstat(h.Get(metaVariantFile))
		if err != nil || strconv.FormatInt(fi.Size(), 10) != h.Get(metaVariantSize) || strconv.FormatInt(fi.ModTime().UnixNano(), 10) != h.Get(metaVariantTime) {
			c.remove(k)
			n++
		}
	}
	return n
}

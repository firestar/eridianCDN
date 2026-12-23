package publish

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/transfer"
)

// Files of access logs on an edge: <dir>/<service ID>/ holds current.jsonl,
// the rotated files and service.json (logMeta).
//
//	current.jsonl                       being written
//	20261223T101500Z[-n][_cust_...].jsonl       rotated, waiting to be compressed
//	20261223T101500Z[-n][_cust_...].jsonl.gz    rotated
//
// The customer the service belonged to is part of a rotated file's name, and
// a change of owner starts a new file: whoever gets a service later does not
// get the visitors of the one before.
//
// A crash leaves at most half a line at the end of current.jsonl, which is
// cut off, and half a *.tmp file, which is deleted. A rotated file is
// removed only after its compressed copy is complete.

const (
	logQueueSize = 4096
	// logRotateBytes starts a new file; a service with little room gets
	// smaller ones (rotateAt), so that something can be deleted.
	logRotateBytes = 16 << 20
	// logBatchBytes and logBatchLines bound one write.
	logBatchBytes = 256 << 10
	logBatchLines = 1024
	// logMinFree pauses writing while less of the disk is free (or 5% of
	// it, if that is less).
	logMinFree    = 512 << 20
	logSpaceEvery = 2 * time.Second
	logSweepEvery = 10 * time.Second
	logIdleClose  = time.Minute
	// maxLogTailBytes bounds the answer to a tail.
	maxLogTailBytes = 4 << 20
	// logReaders bounds the reads at once.
	logReaders = 4
	logTmp     = ".tmp"
	logMetaDoc = "service.json"
	logTime    = "20060102T150405Z"
)

// logMeta is what an edge remembers about a service's logs, also when the
// service is no longer delivered to it.
type logMeta struct {
	CustomerID    string `json:"customer_id,omitempty"`
	RetentionDays int    `json:"retention_days"`
}

// logFile is a rotated file.
type logFile struct {
	name, customer string
	size           int64
	start, end     time.Time
	gz             bool
	// busy: being compressed. stuck: could not be deleted.
	busy, stuck bool
}

// logDir is the state of one service's folder.
type logDir struct {
	id, path string
	meta     logMeta
	max      int64
	active   bool // logging is on
	files    []logFile
	rotated  int64 // bytes of files, and of a copy being made

	// The current file. size is where the last complete line ends; torn
	// says that the file may be longer.
	f          io.WriteCloser
	size       int64
	start, end time.Time
	torn       bool
	// retryAt pauses writing after an error, rotateAfter rotating.
	retryAt, rotateAfter time.Time
}

func (d *logDir) total() int64 { return d.rotated + d.size }

func (d *logDir) rotateAt() int64 { return min(logRotateBytes, max(d.max/4, 1)) }

func (d *logDir) current() string { return filepath.Join(d.path, apiv1.AccessLogCurrent) }

// AccessLogs writes and reads the access logs of an edge
// (<data_dir>/edge/logs).
type AccessLogs struct {
	Dir       string
	Snapshots Snapshots // which services have logging on; nil: unknown
	Log       *slog.Logger
	Now       func() time.Time
	// Space returns free and total bytes of the disk (tests); nil:
	// transfer.DiskUsage.
	Space func(dir string) (free, total uint64, err error)
	// Open opens a current file for appending (tests); nil: os.OpenFile.
	Open func(path string) (io.WriteCloser, error)

	q       chan *logRecord
	dropped atomic.Uint64
	readers chan struct{}
	kick    chan struct{} // a file waits to be compressed

	mu      sync.Mutex // never taken by a request
	dirs    map[string]*logDir
	trash   []string // files that could not be deleted
	low     bool
	checked time.Time
	written int64 // since checked
	warned  time.Time
}

// NewAccessLogs returns logs in dir. Run writes them.
func NewAccessLogs(dir string, snaps Snapshots, log *slog.Logger) *AccessLogs {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &AccessLogs{Dir: dir, Snapshots: snaps, Log: log, q: make(chan *logRecord, logQueueSize), readers: make(chan struct{}, logReaders),
		kick: make(chan struct{}, 1), dirs: map[string]*logDir{}}
}

func (l *AccessLogs) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// add queues rec, or drops it when the writer is behind. It never waits.
func (l *AccessLogs) add(rec *logRecord) {
	select {
	case l.q <- rec:
	default:
		l.dropped.Add(1)
	}
}

// drop counts n lines that could not be written. Callers hold l.mu.
func (l *AccessLogs) drop(n int, why string, err error) {
	l.dropped.Add(uint64(n))
	if now := time.Now(); now.Sub(l.warned) >= time.Minute {
		l.warned = now
		l.Log.Warn("access log lines dropped", "reason", why, "err", err, "dropped_total", l.dropped.Load())
	}
}

// Run writes queued lines until ctx ends, then those still queued.
func (l *AccessLogs) Run(ctx context.Context) error {
	l.mu.Lock()
	l.load()
	l.sweep()
	l.mu.Unlock()
	cctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { l.compressLoop(cctx) })
	defer func() {
		cancel()
		wg.Wait()
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, d := range l.dirs {
			d.close()
		}
	}()
	t := time.NewTicker(logSweepEvery)
	defer t.Stop()
	for {
		select {
		case rec := <-l.q:
			l.drain(rec)
		case <-t.C:
			l.mu.Lock()
			l.sweep()
			l.mu.Unlock()
		case <-ctx.Done():
			for {
				select {
				case rec := <-l.q:
					l.drain(rec)
				default:
					return nil
				}
			}
		}
	}
}

// drain writes rec and what else is queued, with one write per service.
func (l *AccessLogs) drain(rec *logRecord) {
	type batch struct {
		plan  *logPlan
		buf   bytes.Buffer
		lines int
	}
	var batches []*batch
	size := 0
	for n := 0; ; {
		var b *batch
		for _, x := range batches {
			if x.plan == rec.plan {
				b = x
			}
		}
		if b == nil {
			b = &batch{plan: rec.plan}
			batches = append(batches, b)
		}
		before := b.buf.Len()
		if err := rec.appendLine(&b.buf); err != nil {
			b.buf.Truncate(before)
			l.dropped.Add(1)
		} else {
			b.lines++
		}
		size += b.buf.Len() - before
		if n++; n == logBatchLines || size >= logBatchBytes {
			break
		}
		select {
		case rec = <-l.q:
			continue
		default:
		}
		break
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, b := range batches {
		if b.lines > 0 {
			l.write(b.plan, b.buf.Bytes(), b.lines)
		}
	}
}

// write appends the lines b of p's service. Callers hold l.mu.
func (l *AccessLogs) write(p *logPlan, b []byte, lines int) {
	if !l.space() {
		l.drop(lines, "low disk space", nil)
		return
	}
	now := l.now()
	d := l.dirs[p.service]
	if d == nil {
		d = &logDir{id: p.service, path: filepath.Join(l.Dir, p.service)}
		if err := os.MkdirAll(d.path, 0o700); err != nil {
			l.drop(lines, "cannot create the folder", err)
			return
		}
		l.dirs[p.service] = d
	}
	if now.Before(d.retryAt) {
		l.drop(lines, "waiting after an error", nil)
		return
	}
	fail := func(why string, err error) {
		d.close()
		d.retryAt = now.Add(logSpaceEvery)
		l.drop(lines, why, err)
	}
	if err := l.apply(d, p.customer, p.retentionDays, now); err != nil {
		fail("cannot start a file for the service's owner", err)
		return
	}
	d.max, d.active = p.maxBytes, true
	if d.size > 0 && (d.size+int64(len(b)) > d.rotateAt() || !sameDay(d.start, now)) && !now.Before(d.rotateAfter) {
		if err := l.rotate(d); err != nil {
			// Go on with the old file; the limits below still hold.
			d.rotateAfter = now.Add(30 * time.Second)
			l.Log.Warn("cannot rotate an access log", "service", d.id, "err", err)
		}
	}
	if !l.room(d, int64(len(b))) {
		l.drop(lines, "size limit reached", nil)
		return
	}
	if err := l.append(d, b, now); err != nil {
		fail("write error", err)
	}
}

// append writes b to the current file. After an error the file is cut back
// to its last complete line, now or before the next write.
func (l *AccessLogs) append(d *logDir, b []byte, now time.Time) error {
	if d.torn {
		if err := os.Truncate(d.current(), d.size); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		d.torn = false
	}
	if d.f == nil {
		open := l.Open
		if open == nil {
			open = func(p string) (io.WriteCloser, error) {
				return os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
			}
		}
		f, err := open(d.current())
		if err != nil {
			return err
		}
		d.f = f
	}
	if _, err := d.f.Write(b); err != nil {
		d.close()
		if os.Truncate(d.current(), d.size) != nil {
			d.torn = true
		}
		return err
	}
	if d.size == 0 {
		d.start = now
	}
	d.size, d.end = d.size+int64(len(b)), now
	l.written += int64(len(b))
	return nil
}

func (d *logDir) close() {
	if d.f != nil {
		_ = d.f.Close()
		d.f = nil
	}
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.UTC().Date()
	by, bm, bd := b.UTC().Date()
	return ay == by && am == bm && ad == bd
}

// space reports whether enough of the disk is free. Callers hold l.mu.
func (l *AccessLogs) space() bool {
	now := time.Now()
	if now.Sub(l.checked) < logSpaceEvery && l.written < 8<<20 {
		return !l.low
	}
	l.checked, l.written = now, 0
	usage := l.Space
	if usage == nil {
		usage = transfer.DiskUsage
	}
	free, total, err := usage(l.Dir)
	l.low = err == nil && total > 0 && free < min(total/20, logMinFree)
	return !l.low
}

// room deletes the oldest files until need more bytes fit into the limits:
// d's own files for the service's, and for the edge's those of the service
// that uses most, so that a busy service does not push out the logs of the
// others. Callers hold l.mu.
func (l *AccessLogs) room(d *logDir, need int64) bool {
	for d.total()+need > d.max {
		if !l.removeOldest(d) {
			return false
		}
	}
	for {
		var (
			sum  int64
			most *logDir
		)
		for _, x := range l.dirs {
			sum += x.total()
			if x.oldest() >= 0 && (most == nil || x.total() > most.total()) {
				most = x
			}
		}
		if sum+need <= apiv1.MaxEdgeLogBytes {
			return true
		}
		if most == nil {
			return false
		}
		l.removeOldest(most)
	}
}

// oldest is the index of the oldest file that can be deleted, or -1.
func (d *logDir) oldest() int {
	return slices.IndexFunc(d.files, func(f logFile) bool { return !f.busy && !f.stuck })
}

func (l *AccessLogs) removeOldest(d *logDir) bool {
	i := d.oldest()
	if i >= 0 {
		l.remove(d, i)
	}
	return i >= 0
}

// remove deletes file i of d; one that cannot be deleted keeps counting.
func (l *AccessLogs) remove(d *logDir, i int) {
	if err := os.Remove(filepath.Join(d.path, d.files[i].name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.files[i].stuck = true
		l.Log.Warn("cannot delete an access log", "service", d.id, "file", d.files[i].name, "err", err)
		return
	}
	d.rotated -= d.files[i].size
	d.files = slices.Delete(d.files, i, i+1)
}

// apply records the owner and retention time of d. Lines of another owner
// go to a file of their own. Callers hold l.mu.
func (l *AccessLogs) apply(d *logDir, customer string, days int, now time.Time) error {
	m := logMeta{CustomerID: customer, RetentionDays: days}
	if d.meta == m {
		return nil
	}
	if d.meta.CustomerID != m.CustomerID && d.size > 0 {
		if err := l.rotate(d); err != nil {
			return err
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	// On disk before the first line of the new owner.
	tmp := filepath.Join(d.path, logMetaDoc+logTmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(tmp, filepath.Join(d.path, logMetaDoc))
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	syncDir(d.path)
	d.meta = m
	return nil
}

func syncDir(p string) {
	if runtime.GOOS == "windows" {
		return
	}
	if f, err := os.Open(p); err == nil {
		_ = f.Sync()
		f.Close()
	}
}

// rotate closes the current file and gives it its final name. Callers hold
// l.mu.
func (l *AccessLogs) rotate(d *logDir) error {
	d.close()
	if d.torn {
		if err := os.Truncate(d.current(), d.size); err != nil {
			return err
		}
		d.torn = false
	}
	owner := ""
	if d.meta.CustomerID != "" {
		owner = "_" + d.meta.CustomerID
	}
	stem := d.start.UTC().Format(logTime)
	name := stem + owner + ".jsonl"
	taken := func(n string) bool {
		return slices.ContainsFunc(d.files, func(f logFile) bool { return strings.TrimSuffix(f.name, ".gz") == n })
	}
	for i := 1; taken(name); i++ {
		name = fmt.Sprintf("%s-%d%s.jsonl", stem, i, owner)
	}
	if err := os.Rename(d.current(), filepath.Join(d.path, name)); err != nil {
		return err
	}
	d.files = append(d.files, logFile{name: name, customer: d.meta.CustomerID, size: d.size, start: d.start, end: d.end})
	d.rotated += d.size
	d.size, d.start, d.end = 0, time.Time{}, time.Time{}
	select {
	case l.kick <- struct{}{}:
	default:
	}
	return nil
}

// sweep does what time brings: new days, changed settings, logging turned
// off, services gone, and files past their retention time. Callers hold
// l.mu.
func (l *AccessLogs) sweep() {
	now := l.now()
	known := false
	svcs := map[string]*apiv1.NodeService{}
	if l.Snapshots != nil {
		var snap apiv1.ClusterSnapshot
		if snap, known = l.Snapshots.Snapshot(); known {
			for i := range snap.Services {
				svcs[snap.Services[i].ServiceID] = &snap.Services[i]
			}
		}
	}
	l.trash = slices.DeleteFunc(l.trash, func(p string) bool {
		err := os.Remove(p)
		return err == nil || errors.Is(err, os.ErrNotExist)
	})
	for id, d := range l.dirs {
		if known {
			d.active = false
			if sv := svcs[id]; sv != nil && sv.AccessLog != nil {
				p, _ := compileLog(sv)
				m := d.meta
				if p != nil {
					d.active, d.max = true, p.maxBytes
					m = logMeta{CustomerID: p.customer, RetentionDays: p.retentionDays}
				} else if n := sv.AccessLog.RetentionDays; n > 0 && n <= apiv1.MaxLogRetentionDays {
					m.RetentionDays = n
				}
				if err := l.apply(d, m.CustomerID, m.RetentionDays, now); err != nil {
					l.Log.Warn("cannot record the settings of an access log", "service", id, "err", err)
				}
			}
		}
		if d.size > 0 && (!sameDay(d.start, now) || known && !d.active) {
			if err := l.rotate(d); err != nil {
				l.Log.Warn("cannot rotate an access log", "service", id, "err", err)
			}
		}
		if d.f != nil && now.Sub(d.end) > logIdleClose {
			d.close()
		}
		days := d.meta.RetentionDays
		if days <= 0 {
			days = apiv1.DefaultLogRetentionDays
		}
		limit := now.Add(-time.Duration(days) * 24 * time.Hour)
		for i := len(d.files) - 1; i >= 0; i-- {
			d.files[i].stuck = false
			if !d.files[i].busy && d.files[i].end.Before(limit) {
				l.remove(d, i)
			}
		}
		// A lower limit holds at once, not with the next line.
		if d.active {
			for d.total() > d.max && l.removeOldest(d) {
			}
		}
		if known && !d.active && len(d.files) == 0 && d.size == 0 {
			d.close()
			for _, n := range []string{apiv1.AccessLogCurrent, logMetaDoc} {
				os.Remove(filepath.Join(d.path, n))
			}
			d.meta = logMeta{} // written again should the service come back
			if err := os.Remove(d.path); err == nil || errors.Is(err, os.ErrNotExist) {
				delete(l.dirs, id)
			}
		}
	}
}

// ---- start ----

var logNameRe = regexp.MustCompile(`^([0-9]{8}T[0-9]{6}Z)(?:-[0-9]{1,6})?(?:_(cust_[0-9a-z]{26}))?\.jsonl(\.gz)?$`)

// load reads the folders left by an earlier process and repairs what a
// crash left behind. Callers hold l.mu.
func (l *AccessLogs) load() {
	if err := os.MkdirAll(l.Dir, 0o700); err != nil {
		l.Log.Warn("cannot create the access log folder", "err", err)
		return
	}
	entries, err := os.ReadDir(l.Dir)
	if err != nil {
		l.Log.Warn("cannot read the access log folder", "err", err)
		return
	}
	for _, e := range entries {
		if !e.IsDir() || apiv1.ValidateID(e.Name(), apiv1.PrefixService) != nil || l.dirs[e.Name()] != nil {
			continue
		}
		d := &logDir{id: e.Name(), path: filepath.Join(l.Dir, e.Name()), max: apiv1.DefaultLogTotalBytes}
		if err := l.loadDir(d); err != nil {
			l.Log.Warn("cannot read a service's access logs", "service", d.id, "err", err)
			continue
		}
		l.dirs[d.id] = d
	}
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

func (l *AccessLogs) loadDir(d *logDir) error {
	entries, err := os.ReadDir(d.path)
	if err != nil {
		return err
	}
	// Without a readable owner the lines are the operator's alone.
	if b, err := os.ReadFile(filepath.Join(d.path, logMetaDoc)); err == nil && json.Unmarshal(b, &d.meta) != nil {
		d.meta = logMeta{}
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	for _, e := range entries {
		name, p := e.Name(), filepath.Join(d.path, e.Name())
		if strings.HasSuffix(name, logTmp) {
			l.discard(p)
			continue
		}
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if name == apiv1.AccessLogCurrent {
			if d.size, err = cutLastLine(p, fi.Size()); err != nil {
				return err
			}
			if d.size > 0 {
				d.end = fi.ModTime()
				d.start = firstLineTime(p, d.end)
			}
			continue
		}
		m := logNameRe.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		if m[3] == "" && names[name+".gz"] {
			// Compressed, but not removed any more.
			l.discard(p)
			continue
		}
		start, err := time.Parse(logTime, m[1])
		if err != nil {
			continue
		}
		d.files = append(d.files, logFile{name: name, customer: m[2], size: fi.Size(), start: start, end: fi.ModTime(), gz: m[3] != ""})
		d.rotated += fi.Size()
	}
	slices.SortStableFunc(d.files, func(a, b logFile) int { return a.end.Compare(b.end) })
	return nil
}

// discard deletes p, now or with a later sweep.
func (l *AccessLogs) discard(p string) {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		l.trash = append(l.trash, p)
	}
}

// cutLastLine cuts a file off after its last complete line.
func cutLastLine(p string, size int64) (int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	end := size
	buf := make([]byte, 32<<10)
	for end > 0 {
		n := min(int64(len(buf)), end)
		if _, err := f.ReadAt(buf[:n], end-n); err != nil {
			f.Close()
			return 0, err
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			end += int64(i) + 1 - n
			break
		}
		end -= n
	}
	f.Close()
	if end == size {
		return size, nil
	}
	mod := time.Time{}
	if fi, err := os.Stat(p); err == nil {
		mod = fi.ModTime()
	}
	if err := os.Truncate(p, end); err != nil {
		return 0, err
	}
	if !mod.IsZero() {
		_ = os.Chtimes(p, mod, mod)
	}
	return end, nil
}

func firstLineTime(p string, fallback time.Time) time.Time {
	f, err := os.Open(p)
	if err != nil {
		return fallback
	}
	defer f.Close()
	b, err := bufio.NewReader(io.LimitReader(f, 64<<10)).ReadBytes('\n')
	var line struct {
		Time time.Time `json:"time"`
	}
	if err != nil || json.Unmarshal(b, &line) != nil || line.Time.IsZero() {
		return fallback
	}
	return line.Time
}

// ---- compression ----

// compressLoop compresses rotated files one at a time, next to the writer.
func (l *AccessLogs) compressLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.kick:
		case <-t.C:
		}
		for ctx.Err() == nil && l.compressNext(ctx) {
		}
	}
}

// compressNext compresses one file; false: none is left or it failed (the
// next attempt is a minute later).
func (l *AccessLogs) compressNext(ctx context.Context) bool {
	l.mu.Lock()
	var (
		d    *logDir
		name string
		size int64
		end  time.Time
	)
	for _, x := range l.dirs {
		for i := range x.files {
			if f := &x.files[i]; !f.gz && !f.busy && !f.stuck && (d == nil || f.end.Before(end)) {
				d, name, size, end = x, f.name, f.size, f.end
			}
		}
	}
	if d == nil || !l.space() {
		l.mu.Unlock()
		return false
	}
	file := func() int { return slices.IndexFunc(d.files, func(f logFile) bool { return f.name == name }) }
	d.files[file()].busy = true
	d.rotated += size // the copy, at most
	src := filepath.Join(d.path, name)
	l.mu.Unlock()

	tmp := src + ".gz" + logTmp
	n, err := gzipFile(ctx, src, tmp, end)
	if err == nil {
		if err = os.Rename(tmp, src+".gz"); err == nil {
			syncDir(d.path) // before the original goes; not under the lock, it may take long
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	d.rotated -= size
	i := file()
	d.files[i].busy = false
	if err != nil {
		l.discard(tmp)
		if ctx.Err() == nil {
			l.Log.Warn("cannot compress an access log", "service", d.id, "file", name, "err", err)
		}
		return false
	}
	l.discard(src)
	d.files[i].name, d.files[i].size, d.files[i].gz = name+".gz", n, true
	d.rotated += n - size
	return true
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// gzipFile writes a complete compressed copy of src to dst.
func gzipFile(ctx context.Context, src, dst string, mod time.Time) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	zw, _ := gzip.NewWriterLevel(out, gzip.BestSpeed)
	_, err = io.Copy(zw, ctxReader{ctx, in})
	if err == nil {
		err = zw.Close()
	}
	if err == nil {
		err = out.Sync()
	}
	var size int64
	if err == nil {
		var fi os.FileInfo
		if fi, err = out.Stat(); err == nil {
			size = fi.Size()
		}
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return 0, err
	}
	return size, os.Chtimes(dst, mod, mod)
}

// ---- reading ----

// visible lists the files of op's service that op may see, newest first.
// Callers hold l.mu.
func (l *AccessLogs) visible(op apiv1.EdgeLogOp) (*logDir, []logFile) {
	d := l.dirs[op.ServiceID]
	if d == nil {
		return nil, nil
	}
	may := func(customer string) bool { return op.CustomerID == "" || op.CustomerID == customer }
	var out []logFile
	if d.size > 0 && may(d.meta.CustomerID) {
		out = append(out, logFile{name: apiv1.AccessLogCurrent, size: d.size, start: d.start, end: d.end})
	}
	for _, f := range slices.Backward(d.files) {
		if may(f.customer) {
			out = append(out, f)
		}
	}
	return d, out
}

// EdgeLogList answers a list operation (control.EdgeLogHandler).
func (l *AccessLogs) EdgeLogList(op apiv1.EdgeLogOp) apiv1.AccessLogState {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := apiv1.AccessLogState{Files: []apiv1.AccessLogFile{}, Dropped: l.dropped.Load()}
	if l.low {
		st.Paused = "less than 5% or 512 MiB of the disk is free"
	}
	_, files := l.visible(op)
	for _, f := range files {
		st.Total++
		st.TotalBytes += f.size
		if st.OldestAt == nil || f.start.Before(*st.OldestAt) {
			at := f.start.UTC()
			st.OldestAt = &at
		}
		if len(st.Files) < op.Limit {
			st.Files = append(st.Files, apiv1.AccessLogFile{Name: f.name, Size: f.size, StartedAt: f.start.UTC(), EndedAt: f.end.UTC(),
				Current: f.name == apiv1.AccessLogCurrent})
		}
	}
	return st
}

type openLog struct {
	io.Reader
	close func()
}

func (o openLog) Close() error { o.close(); return nil }

// EdgeLogOpen opens the bytes a read or tail operation asks for
// (control.EdgeLogHandler). At most logReaders are open at once.
func (l *AccessLogs) EdgeLogOpen(ctx context.Context, op apiv1.EdgeLogOp) (io.ReadCloser, int64, error) {
	select {
	case l.readers <- struct{}{}:
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	release := sync.OnceFunc(func() { <-l.readers })
	if op.Kind == apiv1.EdgeLogTail {
		b, err := l.tail(op)
		release()
		return io.NopCloser(bytes.NewReader(b)), int64(len(b)), err
	}
	f, size, err := l.openFile(op)
	if err != nil {
		release()
		return nil, 0, err
	}
	return openLog{io.LimitReader(f, size), func() { f.Close(); release() }}, size, nil
}

func (l *AccessLogs) openFile(op apiv1.EdgeLogOp) (*os.File, int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	d, files := l.visible(op)
	i := slices.IndexFunc(files, func(f logFile) bool { return f.name == op.File })
	if i < 0 {
		return nil, 0, apiv1.NewError(apiv1.CodeNotFound, "this server has no such access log; it may have been compressed or deleted since it was listed").WithField("file")
	}
	if files[i].size > apiv1.MaxEdgeLogReadBytes {
		return nil, 0, apiv1.Errorf(apiv1.CodeFailedPrecondition, "the file is larger than %d bytes", apiv1.MaxEdgeLogReadBytes).WithField("file")
	}
	f, err := os.Open(filepath.Join(d.path, files[i].name))
	if err != nil {
		l.Log.Warn("cannot open an access log", "service", d.id, "file", files[i].name, "err", err)
		return nil, 0, apiv1.NewError(apiv1.CodeUnavailable, "the server cannot read this file")
	}
	return f, files[i].size, nil
}

// tail returns the last op.Lines lines, oldest first, from the newest files
// (at most four, and maxLogTailBytes).
func (l *AccessLogs) tail(op apiv1.EdgeLogOp) ([]byte, error) {
	type part struct {
		f *os.File
		logFile
	}
	var parts []part
	defer func() {
		for _, p := range parts {
			p.f.Close()
		}
	}()
	l.mu.Lock()
	d, files := l.visible(op)
	for _, x := range files[:min(len(files), 4)] {
		f, err := os.Open(filepath.Join(d.path, x.name))
		if err != nil {
			l.mu.Unlock()
			l.Log.Warn("cannot open an access log", "service", d.id, "file", x.name, "err", err)
			return nil, apiv1.NewError(apiv1.CodeUnavailable, "the server cannot read its access logs")
		}
		parts = append(parts, part{f, x})
	}
	l.mu.Unlock()
	lines, left := op.Lines, maxLogTailBytes
	var got [][]byte // newest file first
	for _, p := range parts {
		if lines <= 0 {
			break
		}
		var r io.Reader
		cut := false
		if p.gz {
			zr, err := gzip.NewReader(bufio.NewReader(p.f))
			if err != nil {
				return nil, apiv1.NewError(apiv1.CodeUnavailable, "the server cannot read its access logs")
			}
			r = io.LimitReader(zr, apiv1.MaxEdgeLogReadBytes)
		} else {
			off := max(p.size-int64(left), 0)
			cut = off > 0
			r = io.NewSectionReader(p.f, off, p.size-off)
		}
		b, n, full, err := lastLines(r, cut, lines, left)
		if err != nil {
			return nil, apiv1.NewError(apiv1.CodeUnavailable, "the server cannot read its access logs")
		}
		got = append(got, b)
		lines, left = lines-n, left-len(b)
		if full {
			break
		}
	}
	slices.Reverse(got)
	return bytes.Join(got, nil), nil
}

// lastLines returns the last max complete lines of r that fit into budget
// bytes, how many there are, and whether budget left some out. cut: r
// begins inside a line.
func lastLines(r io.Reader, cut bool, lines, budget int) (out []byte, n int, full bool, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var (
		keep [][]byte
		size int
	)
	full = cut
	for {
		b, err := br.ReadBytes('\n')
		if err == io.EOF {
			break // what is left is no complete line
		}
		if err != nil {
			return nil, 0, false, err
		}
		if cut {
			cut = false
			continue
		}
		keep, size = append(keep, b), size+len(b)
		for len(keep) > lines || size > budget {
			full = full || size > budget
			size -= len(keep[0])
			keep[0] = nil
			keep = keep[1:]
		}
	}
	return bytes.Join(keep, nil), len(keep), full, nil
}

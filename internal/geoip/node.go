package geoip

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
)

// Snapshots is the node's applied cluster state (control.Agent).
type Snapshots interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
}

// Fetcher downloads database sum from the controller into dst, resuming
// at offset; it writes at most limit-offset bytes (control.Agent.FetchGeoIP).
type Fetcher func(ctx context.Context, sum string, offset, limit int64, dst io.Writer) (int64, error)

// Node keeps a node's copy of the geolocation database its snapshot names
// (service "node.geoip"): it fetches the file from the controller once,
// verifies its SHA-256, stores it as <Dir>/<sha256>.mmdb and maps it. The
// lookup (routing.GeoLocator, contract v44) and the edge (publish.CountryDB,
// contract v47) of a process share one. Only the current file is kept; a
// failed fetch keeps the previous database, also across a restart.
type Node struct {
	Snapshots Snapshots
	Fetch     Fetcher
	// Dir holds the database (<data_dir>/node/geoip).
	Dir   string
	Every time.Duration // how often the snapshot is checked (default 5s)
	Log   *slog.Logger
	Now   func() time.Time
	// Changed, when set, is called after a database was loaded or dropped,
	// so that the controller hears of it at once.
	Changed func()

	mu      sync.RWMutex
	db      *DB
	sum     string
	version string

	stMu    sync.Mutex
	lastErr string
	fails   int
	next    time.Time
	want    string // the database fails and next are about
}

// Name implements lifecycle.Service.
func (n *Node) Name() string { return "node.geoip" }

func (n *Node) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

func (n *Node) log() *slog.Logger {
	if n.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return n.Log
}

// Run keeps the database current until ctx ends.
func (n *Node) Run(ctx context.Context) error {
	every := n.Every
	if every <= 0 {
		every = 5 * time.Second
	}
	defer n.close()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		n.Step(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (n *Node) close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.db != nil {
		_ = n.db.Close()
		n.db, n.sum, n.version = nil, "", ""
	}
}

// Needed reports whether the node of this snapshot uses the database: a
// lookup of a global zone, or an edge with country rules (contract v47).
func Needed(snap *apiv1.ClusterSnapshot) bool {
	return slices.ContainsFunc(snap.Routes, func(r apiv1.NodeRoute) bool { return r.Scope == apiv1.ZoneScopeGlobal }) ||
		slices.ContainsFunc(snap.Services, func(sv apiv1.NodeService) bool { return sv.Access.Countries() })
}

func (n *Node) changed() {
	if n.Changed != nil {
		n.Changed()
	}
}

// Step loads, fetches or drops the database the snapshot names.
func (n *Node) Step(ctx context.Context) {
	snap, ok := n.Snapshots.Snapshot()
	if !ok {
		return
	}
	want := snap.GeoIP
	n.mu.RLock()
	have := n.sum
	n.mu.RUnlock()
	if want == nil {
		switch {
		case Needed(&snap):
			// The controller lost its copy (a restored backup): an old
			// database is better than none.
			if have == "" {
				n.loadStored("")
			}
		case have != "":
			// Nothing uses it any more: unmap and remove the file.
			n.close()
			n.cleanup("")
			n.changed()
		}
		return
	}
	if want.SHA256 == have {
		return
	}
	if have == "" {
		// After a restart: use what an earlier run had until the new one
		// is here.
		n.loadStored(want.SHA256)
	}
	n.stMu.Lock()
	if n.want != want.SHA256 { // the retry delay was for another one
		n.want, n.fails, n.next = want.SHA256, 0, time.Time{}
	}
	wait := n.now().Before(n.next)
	n.stMu.Unlock()
	if wait {
		return
	}
	err := n.load(ctx, *want)
	n.stMu.Lock()
	defer n.stMu.Unlock()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		n.fails++
		n.lastErr = err.Error()
		n.next = n.now().Add(min(30*time.Second<<min(n.fails-1, 6), 30*time.Minute))
		n.log().Warn("geolocation database not loaded; the previous one stays in use, if any", "sha256", want.SHA256, "err", err)
		return
	}
	n.fails, n.lastErr, n.next = 0, "", time.Time{}
}

func (n *Node) path(sum string) string { return filepath.Join(n.Dir, sum+".mmdb") }

// load makes want the current database: the stored file when present
// (files are only renamed into place after verification), else a fresh
// download.
func (n *Node) load(ctx context.Context, want apiv1.NodeGeoIP) error {
	if err := os.MkdirAll(n.Dir, 0o700); err != nil {
		return err
	}
	final := n.path(want.SHA256)
	if st, err := os.Stat(final); err != nil || st.Size() != want.Size {
		if err := n.download(ctx, want); err != nil {
			return err
		}
	}
	if err := n.use(want.SHA256, want.Version); err != nil {
		return err
	}
	n.cleanup(want.SHA256)
	n.log().Info("geolocation database loaded", "version", want.Version, "sha256", want.SHA256, "bytes", want.Size)
	return nil
}

// loadStored maps the newest database an earlier run stored, unless the
// wanted one is there. Files get their name only after their digest was
// checked.
func (n *Node) loadStored(want string) {
	if want != "" {
		if _, err := os.Stat(n.path(want)); err == nil {
			return
		}
	}
	entries, _ := os.ReadDir(n.Dir)
	var best string
	var at time.Time
	for _, e := range entries {
		sum, ok := strings.CutSuffix(e.Name(), ".mmdb")
		if !ok || !apiv1.ValidSHA256Hex(sum) {
			continue
		}
		if fi, err := e.Info(); err == nil && (best == "" || fi.ModTime().After(at)) {
			best, at = sum, fi.ModTime()
		}
	}
	if best != "" && n.use(best, "") == nil {
		n.log().Info("stored geolocation database in use until the current one is loaded", "sha256", best)
	}
}

// use maps the stored database sum in place of the current one. A file that
// cannot be read is removed.
func (n *Node) use(sum, version string) error {
	db, err := Open(n.path(sum))
	if err != nil {
		_ = os.Remove(n.path(sum))
		return err
	}
	n.mu.Lock()
	old := n.db
	n.db, n.sum, n.version = db, sum, version
	if n.version == "" {
		n.version = db.Metadata().BuiltAt().Format("2006-01-02")
	}
	n.mu.Unlock()
	if old != nil {
		_ = old.Close() // after the swap: nobody holds it (Locate and Country read under the lock)
	}
	n.changed()
	return nil
}

// download fetches want into <sum>.part (resuming a partial file),
// verifies size and digest and renames it into place.
func (n *Node) download(ctx context.Context, want apiv1.NodeGeoIP) error {
	if n.Fetch == nil {
		return errors.New("no controller connection to fetch the database from")
	}
	part := n.path(want.SHA256) + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	off := st.Size()
	if off > want.Size {
		_ = f.Truncate(0)
		off = 0
	}
	if off < want.Size {
		_, err = n.Fetch(ctx, want.SHA256, off, want.Size, f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		var ae *apiv1.Error
		if errors.As(err, &ae) && ae.Code == apiv1.CodeConflict {
			_ = os.Remove(part) // the controller cannot resume: start over
		}
		return err
	}
	got, size, err := fileSHA256(part)
	if err != nil {
		return err
	}
	if size != want.Size || got != want.SHA256 {
		_ = os.Remove(part)
		return fmt.Errorf("downloaded database does not match its digest (%d bytes, sha256 %s)", size, got)
	}
	return os.Rename(part, n.path(want.SHA256))
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// cleanup removes every database file but keep's (and its partial file).
func (n *Node) cleanup(keep string) {
	entries, err := os.ReadDir(n.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".mmdb") && !strings.HasSuffix(name, ".mmdb.part") {
			continue
		}
		if keep != "" && strings.HasPrefix(name, keep+".") {
			continue
		}
		_ = os.Remove(filepath.Join(n.Dir, name))
	}
}

// Locate implements routing.GeoLocator.
func (n *Node) Locate(addr netip.Addr) (apiv1.GeoLocation, bool, string) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.db == nil {
		return apiv1.GeoLocation{}, false, "this lookup has not loaded the IP geolocation database"
	}
	loc, ok := n.db.Lookup(addr)
	if !ok {
		return apiv1.GeoLocation{}, false, "the client address is not in the IP geolocation database"
	}
	if !loc.HasCoords {
		return apiv1.GeoLocation{}, false, "the IP geolocation database has no coordinates for the client address"
	}
	return apiv1.GeoLocation{Source: apiv1.GeoSourceIP, IP: addr.String(), Country: loc.Country, City: loc.City,
		Latitude: loc.Latitude, Longitude: loc.Longitude}, true, ""
}

// Country implements publish.CountryDB: addr's country code ("": the
// database has none for it); loaded is false without a database. Unlike
// Locate it needs no coordinates.
func (n *Node) Country(addr netip.Addr) (code string, loaded bool) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.db == nil {
		return "", false
	}
	loc, _ := n.db.Lookup(addr)
	return strings.ToUpper(loc.Country), true
}

// SHA256 implements publish.CountryDB: the loaded database, "" without one.
func (n *Node) SHA256() string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.sum
}

// Version implements routing.GeoLocator.
func (n *Node) Version() string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.version
}

// Status reports the loaded database (sha256, "" when none) and the last
// load error.
func (n *Node) Status() (sum, version, lastErr string) {
	n.mu.RLock()
	sum, version = n.sum, n.version
	n.mu.RUnlock()
	n.stMu.Lock()
	defer n.stMu.Unlock()
	return sum, version, n.lastErr
}

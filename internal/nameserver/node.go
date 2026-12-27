package nameserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	apiv1 "eridian/api/v1"
)

// Snapshots is the node's applied cluster state (control.Agent).
type Snapshots interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
}

// Fetcher downloads domain id's content with digest sum from the
// controller into dst, at most limit bytes (control.Agent.FetchDNSZone).
type Fetcher func(ctx context.Context, id, sum string, limit int64, dst io.Writer) (int64, error)

// Retry and refresh timing.
const (
	defaultEvery    = 2 * time.Second
	listenRetry     = 30 * time.Second
	rescanEvery     = 30 * time.Second
	fetchTimeout    = 2 * time.Minute
	maxFetchBackoff = 5 * time.Minute
	// maxErrorLen keeps report texts well inside the heartbeat's limit.
	maxErrorLen = 400
)

// Node is the nameserver of a node process (service "node.nameserver"):
// it follows ClusterSnapshot.nameserver, keeps every delivered domain's
// content in memory and on disk, opens and moves the listener and answers
// through Server. Snapshot changes apply at runtime, without a restart.
type Node struct {
	Snapshots Snapshots
	Fetch     Fetcher
	// Contact returns the last successful control exchange (the agent's
	// Status().LastContact, persisted across restarts); nil or zero: the
	// process start counts.
	Contact func() time.Time
	// Dir holds the domains' content (<data_dir>/node/dns).
	Dir   string
	Every time.Duration // how often the snapshot is checked (default 2s)
	Log   *slog.Logger
	Now   func() time.Time
	// Changed, when set, is called when the report changes in a way the
	// controller should hear of at once (control.Agent.Nudge).
	Changed func()
	// Server answers; nil: one with the defaults.
	Server *Server

	// HostFirewall, when set, is told whether the nameserver is switched
	// on (card B11): on servers whose only filter is Eridian's own
	// firewall it writes the switch for the root-only unit that opens and
	// closes port 53. Called on every change and at the first step.
	HostFirewall func(on bool)
	hfSent       int // 0 none yet, 1 off, 2 on
	once         sync.Once
	mu           sync.Mutex
	started      time.Time
	domains      map[string]*domain
	enabled      bool
	listen       string // the snapshot's listen address
	bindAt       time.Time
	scanAt       time.Time
	fetchOK      time.Time // last successful content fetch (a control exchange too)
	lastErr      string
	errAt        time.Time
	sig          string // report signature last announced through Changed
}

type domain struct {
	want     apiv1.NodeDNSDomain
	z        *zone // being answered: want's content, or an older one
	loadedAt time.Time
	expired  bool
	err      string
	bad      bool // err is about the content itself (state error)
	fails    int
	next     time.Time
	failSum  string
}

// Name implements lifecycle.Service.
func (n *Node) Name() string { return "node.nameserver" }

func (n *Node) init() {
	n.once.Do(func() {
		if n.Log == nil {
			n.Log = slog.New(slog.DiscardHandler)
		}
		if n.Server == nil {
			n.Server = &Server{}
		}
		if n.Server.Log == nil {
			n.Server.Log = n.Log
		}
		if n.Server.Now == nil {
			n.Server.Now = n.Now
		}
		n.Server.init()
		n.started = n.now()
		n.domains = map[string]*domain{}
	})
}

func (n *Node) now() time.Time {
	if n.Now != nil {
		return n.Now()
	}
	return time.Now()
}

// Run follows the snapshot until ctx ends, then closes the listener.
func (n *Node) Run(ctx context.Context) error {
	n.init()
	every := n.Every
	if every <= 0 {
		every = defaultEvery
	}
	defer n.Server.Close()
	t := time.NewTicker(every)
	defer t.Stop()
	type changer interface{ Changed() <-chan struct{} }
	for {
		n.Step(ctx)
		var ch <-chan struct{}
		if c, ok := n.Snapshots.(changer); ok {
			ch = c.Changed()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-ch:
		}
	}
}

// Step applies the snapshot once: listener, domain content, expiry.
func (n *Node) Step(ctx context.Context) {
	n.init()
	defer func() {
		if r := recover(); r != nil {
			n.Server.recovered(r)
		}
	}()
	snap, ok := n.Snapshots.Snapshot()
	var want *apiv1.NodeNameserver
	if ok {
		want = snap.Nameserver
	}
	now := n.now()
	if want == nil {
		n.off(ok)
		if ok {
			n.tellHostFirewall(false)
		}
		n.announce()
		return
	}
	n.mu.Lock()
	n.enabled = true
	listenChanged := want.Listen != n.listen
	n.listen = want.Listen
	n.mu.Unlock()
	n.ensureListener(want.Listen, listenChanged, now)
	n.tellHostFirewall(true)
	n.syncDomains(ctx, want.Domains)
	n.Server.alias.prune()
	n.Server.rl.prune(now)
	n.publish()
	n.announce()
}

// tellHostFirewall passes the switch to HostFirewall when it changed
// (and once at the first step with a snapshot). Without a snapshot the
// last state stays as it is.
func (n *Node) tellHostFirewall(on bool) {
	if n.HostFirewall == nil {
		return
	}
	v := 1
	if on {
		v = 2
	}
	n.mu.Lock()
	same := n.hfSent == v
	n.hfSent = v
	n.mu.Unlock()
	if !same {
		n.HostFirewall(on)
	}
}

// off: the snapshot names no nameserver (switched off, or the controller
// does not count this server as one). Sockets close; with a snapshot the
// content is dropped from memory and disk as well.
func (n *Node) off(haveSnapshot bool) {
	n.Server.Close()
	n.mu.Lock()
	n.enabled, n.listen = false, ""
	n.bindAt, n.scanAt = time.Time{}, time.Time{}
	if haveSnapshot {
		n.domains = map[string]*domain{}
	}
	n.mu.Unlock()
	if haveSnapshot {
		n.Server.setTable(nil)
		n.cleanup(nil)
	}
}

func (n *Node) ensureListener(addr string, changed bool, now time.Time) {
	listening, _, _ := n.Server.Status()
	n.mu.Lock()
	retry := !now.Before(n.bindAt)
	rescan := !now.Before(n.scanAt)
	n.mu.Unlock()
	switch {
	case changed || (!listening && retry):
		err := n.Server.Listen(addr)
		n.mu.Lock()
		n.bindAt = now.Add(listenRetry)
		n.scanAt = now.Add(rescanEvery)
		n.mu.Unlock()
		if err != nil {
			n.setErr(err.Error())
			n.Log.Warn("nameserver cannot listen; retrying", "listen", addr, "err", err)
			return
		}
		_, bound, _ := n.Server.Status()
		n.Log.Info("nameserver listening", "listen", addr, "bound", bound)
		n.clearListenErr()
	case listening && rescan:
		n.Server.Rescan()
		n.mu.Lock()
		n.scanAt = now.Add(rescanEvery)
		n.mu.Unlock()
	}
}

func (n *Node) setErr(msg string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lastErr, n.errAt = cleanText(msg), n.now().UTC()
}

func (n *Node) clearListenErr() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if strings.HasPrefix(n.lastErr, "listen") {
		n.lastErr, n.errAt = "", time.Time{}
	}
}

// syncDomains loads, fetches and drops content to match want.
func (n *Node) syncDomains(ctx context.Context, want []apiv1.NodeDNSDomain) {
	keep := map[string]bool{}
	for _, w := range want {
		keep[w.ID] = true
	}
	n.mu.Lock()
	for id := range n.domains {
		if !keep[id] {
			delete(n.domains, id)
		}
	}
	n.mu.Unlock()
	n.cleanup(keep)
	for _, w := range want {
		if ctx.Err() != nil {
			return
		}
		n.syncDomain(ctx, w)
	}
}

func (n *Node) syncDomain(ctx context.Context, w apiv1.NodeDNSDomain) {
	n.mu.Lock()
	d := n.domains[w.ID]
	fresh := d == nil
	if fresh {
		d = &domain{}
		n.domains[w.ID] = d
	}
	d.want = w
	have := d.z != nil && d.z.sum == w.SHA256
	n.mu.Unlock()
	if fresh {
		// After a restart: the stored copy answers at once, also when it
		// is older than the one delivered.
		if z, err := n.loadStored(w); err == nil {
			n.mu.Lock()
			d.z, d.loadedAt = z, n.now().UTC()
			have = z.sum == w.SHA256
			n.mu.Unlock()
			n.publish()
		} else if !errors.Is(err, os.ErrNotExist) {
			n.Log.Warn("stored DNS content dropped", "domain", w.Name, "err", err)
		}
	}
	if have {
		n.mu.Lock()
		d.err, d.bad, d.fails = "", false, 0
		n.mu.Unlock()
		return
	}
	now := n.now()
	n.mu.Lock()
	if d.failSum != w.SHA256 {
		d.failSum, d.fails, d.next = w.SHA256, 0, time.Time{}
	}
	wait := now.Before(d.next)
	n.mu.Unlock()
	if wait {
		return
	}
	z, bad, err := n.fetch(ctx, w)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.domains[w.ID] != d {
		return // dropped meanwhile
	}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		d.fails++
		d.err, d.bad = cleanText(err.Error()), bad
		d.next = now.Add(min(5*time.Second<<min(d.fails-1, 8), maxFetchBackoff))
		n.Log.Warn("DNS content not loaded; the previous copy stays in use, if any", "domain", w.Name, "serial", w.Serial, "err", err)
		return
	}
	d.z, d.loadedAt, d.err, d.bad, d.fails = z, n.now().UTC(), "", false, 0
	n.fetchOK = n.now()
	n.Log.Info("DNS content loaded", "domain", w.Name, "serial", w.Serial, "bytes", w.Size)
}

func (n *Node) path(id string) string { return filepath.Join(n.Dir, id+".json") }

// verify checks content bytes against what the snapshot names and
// compiles them. bad: the content itself is wrong.
func verify(b []byte, w apiv1.NodeDNSDomain) (*zone, error) {
	sum := apiv1.NameserverZoneDigest(b)
	var nz apiv1.NameserverZone
	if err := apiv1.Decode(b, apiv1.SchemaNameserverZone, &nz); err != nil {
		return nil, fmt.Errorf("content of %s is invalid: %w", w.Name, err)
	}
	if nz.DomainID != w.ID || !strings.EqualFold(nz.Name, w.Name) {
		return nil, fmt.Errorf("content is for %s (%s), not %s (%s)", nz.Name, nz.DomainID, w.Name, w.ID)
	}
	return compile(&nz, sum, int64(len(b)))
}

// loadStored reads the stored copy of w's domain: any older verified copy
// is fine (it was written only after its digest was checked).
func (n *Node) loadStored(w apiv1.NodeDNSDomain) (*zone, error) {
	f, err := os.Open(n.path(w.ID))
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, apiv1.MaxNameserverZoneSize+1))
	f.Close()
	if err == nil && len(b) > apiv1.MaxNameserverZoneSize {
		err = errors.New("stored content is too large")
	}
	var z *zone
	if err == nil {
		z, err = verify(b, w)
	}
	if err != nil {
		_ = os.Remove(n.path(w.ID))
		return nil, err
	}
	return z, nil
}

// fetch downloads w's content, checks digest and content and stores it.
func (n *Node) fetch(ctx context.Context, w apiv1.NodeDNSDomain) (*zone, bool, error) {
	if n.Fetch == nil {
		return nil, false, errors.New("no controller connection to fetch DNS content from")
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	var buf bytes.Buffer
	if _, err := n.Fetch(ctx, w.ID, w.SHA256, w.Size, &buf); err != nil {
		return nil, false, err
	}
	b := buf.Bytes()
	if got := apiv1.NameserverZoneDigest(b); got != w.SHA256 || int64(len(b)) != w.Size {
		return nil, true, fmt.Errorf("content of %s does not match its digest (%d bytes, sha256 %s)", w.Name, len(b), got)
	}
	z, err := verify(b, w)
	if err != nil {
		return nil, true, err
	}
	if z.serial != w.Serial {
		return nil, true, fmt.Errorf("content of %s has serial %d, not %d", w.Name, z.serial, w.Serial)
	}
	if err := os.MkdirAll(n.Dir, 0o700); err != nil {
		return nil, false, err
	}
	if err := writeFileAtomic(n.path(w.ID), b); err != nil {
		// Still answer from memory; the next restart fetches again.
		n.Log.Warn("cannot store DNS content", "domain", w.Name, "err", err)
	}
	return z, false, nil
}

func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".dns-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// cleanup removes stored content not in keep (nil: all) and temp files.
func (n *Node) cleanup(keep map[string]bool) {
	entries, err := os.ReadDir(n.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".dns-") && strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(filepath.Join(n.Dir, name))
			continue
		}
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || apiv1.ValidateID(id, apiv1.PrefixDNSDomain) != nil || keep[id] {
			continue
		}
		_ = os.Remove(filepath.Join(n.Dir, name))
	}
}

// publish builds the answering table from the domains: expired ones (no
// control contact for their SOA expire) answer SERVFAIL.
func (n *Node) publish() {
	// The agent's last contact survives restarts (persisted): a node that
	// comes back after a long outage expires its domains at once. Only
	// without any known contact does the process start count.
	contact := n.started
	if n.Contact != nil {
		if c := n.Contact(); !c.IsZero() {
			contact = c
		}
	}
	now := n.now()
	n.mu.Lock()
	if n.fetchOK.After(contact) {
		contact = n.fetchOK
	}
	t := &table{zones: make(map[string]*entry, len(n.domains))}
	for _, d := range n.domains {
		e := &entry{}
		if d.z != nil && d.z.name == strings.ToLower(d.want.Name) {
			e.z = d.z
			d.expired = now.Sub(contact) > d.z.expire
			e.expired = d.expired
		}
		t.zones[strings.ToLower(d.want.Name)+"."] = e
	}
	n.mu.Unlock()
	n.Server.setTable(t)
}

// Report is Heartbeat.nameserver (nil when the build has no nameserver).
// It never calls into the control agent, so the agent may call it while
// building a heartbeat.
func (n *Node) Report() *apiv1.NameserverReport {
	if !nameserverBuilt {
		return nil
	}
	n.init()
	r := &apiv1.NameserverReport{Features: Features(), Counters: n.Server.Counters()}
	listening, bound, berr := n.Server.Status()
	if listening && apiv1.ValidateListenAddress(bound, false) == nil {
		r.Listening, r.Listen = true, bound
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if r.Listen == "" && n.listen != "" && listening {
		r.Listen = n.listen
	}
	r.LastError = n.lastErr
	if n.errAt != (time.Time{}) {
		at := n.errAt
		r.LastErrorAt = &at
	}
	if berr != nil && r.LastError == "" {
		r.LastError = cleanText(berr.Error())
	}
	ids := make([]string, 0, len(n.domains))
	for id := range n.domains {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		d := n.domains[id]
		dr := apiv1.NameserverDomainReport{ID: id, Error: d.err}
		switch {
		case d.z != nil && d.expired:
			dr.State = apiv1.NSExpired
		case d.z != nil && d.z.sum == d.want.SHA256:
			dr.State, dr.Error = apiv1.NSServing, ""
		case d.z != nil:
			dr.State = apiv1.NSStale
		case d.bad:
			dr.State = apiv1.NSError
		default:
			dr.State = apiv1.NSLoading
		}
		if d.z != nil {
			dr.Serial, dr.SHA256 = d.z.serial, d.z.sum
			at := d.loadedAt
			dr.LoadedAt = &at
		}
		r.Domains = append(r.Domains, dr)
	}
	return r
}

// announce calls Changed when what the controller shows moved: listening,
// a domain state or serial, the last error.
func (n *Node) announce() {
	if n.Changed == nil {
		return
	}
	r := n.Report()
	var sb strings.Builder
	fmt.Fprintf(&sb, "%v|%s|%s", r.Listening, r.Listen, r.LastError)
	for _, d := range r.Domains {
		fmt.Fprintf(&sb, "|%s:%s:%d", d.ID, d.State, d.Serial)
	}
	sig := sb.String()
	n.mu.Lock()
	changed := sig != n.sig
	n.sig = sig
	n.mu.Unlock()
	if changed {
		n.Changed()
	}
}

// cleanText makes s fit a report field: printable, bounded.
func cleanText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) > maxErrorLen {
		cut := maxErrorLen
		for cut > 0 && !utf8RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

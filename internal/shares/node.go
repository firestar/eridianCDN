package shares

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// DefaultRecheck is how often a node re-validates its share folders (an
// unmounted volume or fixed permissions is noticed within this time).
const DefaultRecheck = time.Minute

// SnapshotSource is the node's applied cluster state (control.Agent).
type SnapshotSource interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
	Changed() <-chan struct{}
}

// Node applies this node's share memberships ("agent.shares"). For each
// membership in the applied snapshot it checks the folder locally: the
// platform matches, it does not overlap the data directory, a static
// agent.roots entry or another share (after resolving symlinks), it is a
// directory that can be listed, and it is writable when the role receives
// changes (a missing folder is created when its parent exists). Accepted
// folders become inventory roots with the share's exclusions; every
// membership's state is reported in heartbeats. Membership never publishes
// anything and removing one never deletes files.
type Node struct {
	DataDir   string           // <data_dir>
	Static    []inventory.Root // agent.roots from the configuration
	Snapshots SnapshotSource
	// StateFile persists which folders were accepted, so after a restart a
	// vanished folder (unmounted volume) is reported unavailable and kept,
	// never recreated empty on another disk. Empty: memory only.
	StateFile string
	// Nudge sends a heartbeat now (control.Agent.Nudge) so new states
	// reach the controller without waiting for the next poll.
	Nudge func()
	// Touched asks the inventory to rescan a share-relative directory now
	// (inventory.Service.Touch) after a file was written or deleted
	// through the controller (contract v45); nil: the next scan finds it.
	Touched func(shareID string, dirs ...string) bool
	// Index is the inventory (inventory.Service.Index; nil until open),
	// for listing and reading files through the controller (contract v46);
	// nil: refused.
	Index func() *inventory.Index
	// Synced reports whether this member has caught up with every peer of
	// a share (transfer.Replicator.Synced): only then may its file list
	// stand for the whole share. nil: never.
	Synced  func(ctx context.Context, shareID string) bool
	Recheck time.Duration
	Log     *slog.Logger

	mu        sync.Mutex
	evaluated bool
	roots     []inventory.Root
	reports   []apiv1.ShareReport
	shares    map[string]apiv1.NodeShare
	states    map[string]apiv1.MemberState
	accepted  map[string]string // share ID -> folder accepted (persisted in StateFile)
	changed   chan struct{}
}

// Name implements lifecycle.Service.
func (n *Node) Name() string { return "agent.shares" }

func (n *Node) log() *slog.Logger {
	if n.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return n.Log
}

type nodeState struct {
	Accepted map[string]string `json:"accepted"`
}

func (n *Node) initLocked() {
	if n.changed != nil {
		return
	}
	n.changed = make(chan struct{})
	n.accepted = map[string]string{}
	if n.StateFile == "" {
		return
	}
	b, err := os.ReadFile(n.StateFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			n.log().Warn("cannot read share state; treating every folder as new", "err", err)
		}
		return
	}
	var st nodeState
	if err := json.Unmarshal(b, &st); err != nil {
		n.log().Warn("discarding unreadable share state", "err", err)
		return
	}
	for id, p := range st.Accepted {
		n.accepted[id] = p
	}
}

// saveLocked persists the accepted folders (atomic replace).
func (n *Node) saveLocked() {
	if n.StateFile == "" {
		return
	}
	b, _ := json.MarshalIndent(nodeState{Accepted: n.accepted}, "", "  ")
	err := os.MkdirAll(filepath.Dir(n.StateFile), 0o700)
	if err == nil {
		tmp := n.StateFile + ".tmp"
		if err = os.WriteFile(tmp, append(b, '\n'), 0o600); err == nil {
			err = os.Rename(tmp, n.StateFile)
		}
	}
	if err != nil {
		n.log().Warn("cannot persist share state", "err", err)
	}
}

// Roots implements inventory.RootSource: static roots plus accepted
// membership folders.
func (n *Node) Roots() []inventory.Root {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.evaluated {
		n.evaluateLocked()
	}
	return slices.Clone(n.roots)
}

// RootsChanged implements inventory.RootSource.
func (n *Node) RootsChanged() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.initLocked()
	return n.changed
}

// Reports returns the membership states for the next heartbeat
// (control.Agent.ShareReports).
func (n *Node) Reports() []apiv1.ShareReport {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.evaluated {
		n.evaluateLocked()
	}
	return slices.Clone(n.reports)
}

// Share returns membership id as applied and its local state.
func (n *Node) Share(id string) (apiv1.NodeShare, apiv1.MemberState, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	sh, ok := n.shares[id]
	return sh, n.states[id], ok
}

// TransfersAllowed reports whether share id may transfer now: accepted,
// not paused, inside its schedule. Replication (card 10) checks it before
// every transfer and applies the policy's bandwidth limits.
func (n *Node) TransfersAllowed(id string, now time.Time) bool {
	sh, st, ok := n.Share(id)
	return ok && st == apiv1.MemberActive && !sh.Paused && sh.Policy.Schedule.Allows(now)
}

// Probe reports the "shares" health check: degraded while any membership
// is rejected or unavailable.
func (n *Node) Probe(context.Context) apiv1.HealthCheck {
	var bad []string
	for _, r := range n.Reports() {
		if r.State == apiv1.MemberRejected || r.State == apiv1.MemberUnavailable {
			bad = append(bad, r.ShareID)
		}
	}
	if len(bad) == 0 {
		return apiv1.HealthCheck{Name: "shares", Status: apiv1.StatusOK}
	}
	return apiv1.HealthCheck{Name: "shares", Status: apiv1.StatusDegraded,
		Message: fmt.Sprintf("%d share folder(s) rejected or unavailable: %s", len(bad), strings.Join(bad, ", "))}
}

// Run re-evaluates memberships on every snapshot change and every Recheck.
func (n *Node) Run(ctx context.Context) error {
	every := n.Recheck
	if every <= 0 {
		every = DefaultRecheck
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		n.Evaluate()
		select {
		case <-ctx.Done():
			return nil
		case <-n.Snapshots.Changed():
		case <-t.C:
		}
	}
}

// Evaluate checks every membership now; it nudges a heartbeat when a
// state changed and wakes the inventory when roots changed.
func (n *Node) Evaluate() {
	n.mu.Lock()
	reportsChanged := n.evaluateLocked()
	n.mu.Unlock()
	if reportsChanged && n.Nudge != nil {
		n.Nudge()
	}
}

// check is the result of validating one membership folder.
type check struct {
	state  apiv1.MemberState
	msg    string
	real   string // resolved folder, for overlap checks
	access bool   // failure is about accessibility (may recover)
}

func (n *Node) evaluateLocked() bool {
	n.initLocked()
	n.evaluated = true
	var shares []apiv1.NodeShare
	snap, haveSnap := n.Snapshots.Snapshot()
	if haveSnap && snap.Node.Membership == apiv1.MembershipApproved {
		shares = slices.Clone(snap.Shares) // sorted below; never reorder the agent's copy
	}
	// Folders accepted before keep precedence over new ones, so a new
	// overlapping membership can never displace a working share.
	slices.SortStableFunc(shares, func(a, b apiv1.NodeShare) int {
		_, pa := n.accepted[a.ShareID]
		_, pb := n.accepted[b.ShareID]
		switch {
		case pa && !pb:
			return -1
		case pb && !pa:
			return 1
		}
		return strings.Compare(a.ShareID, b.ShareID)
	})

	type taken struct{ path, what string }
	var used []taken
	if n.DataDir != "" {
		used = append(used, taken{resolve(n.DataDir), "the Eridian data directory"})
	}
	// Card ST3: agent.roots is deprecated; the controller imports each
	// entry as a membership. A membership of the same share at the same
	// folder takes the entry over (no restart, index kept).
	static := make([]inventory.Root, 0, len(n.Static))
	for _, r := range n.Static {
		if !slices.ContainsFunc(shares, func(sh apiv1.NodeShare) bool {
			return sh.ShareID == r.ShareID && resolve(filepath.FromSlash(sh.Path)) == resolve(r.Path)
		}) {
			static = append(static, r)
		}
	}
	roots := slices.Clone(static)
	for _, r := range static {
		used = append(used, taken{resolve(r.Path), "agent.roots entry for " + r.ShareID})
	}
	var reports []apiv1.ShareReport
	all := map[string]apiv1.NodeShare{}
	states := map[string]apiv1.MemberState{}
	accepted := map[string]string{}
	for _, sh := range shares {
		all[sh.ShareID] = sh
		prev, wasAccepted := n.accepted[sh.ShareID]
		overlap := func(real string) *check {
			for _, u := range used {
				if pathsOverlap(real, u.path) {
					return &check{state: apiv1.MemberRejected, msg: fmt.Sprintf("folder %s overlaps %s (%s)", sh.Path, u.what, u.path)}
				}
			}
			return nil
		}
		var c check
		if i := slices.IndexFunc(static, func(r inventory.Root) bool { return r.ShareID == sh.ShareID }); i >= 0 {
			c = check{state: apiv1.MemberRejected, msg: "share is configured statically in agent.roots at " + static[i].Path}
		} else if o := overlap(resolveNear(filepath.FromSlash(sh.Path))); o != nil {
			// Checked before touching the filesystem, so a conflicting
			// folder is never created.
			c = *o
		} else {
			// A missing folder is created only for a membership never
			// accepted on this node at this path.
			c = n.checkFolder(sh, !wasAccepted || prev != sh.Path)
			if o := overlap(c.real); c.state == "" && o != nil {
				c = *o
			}
		}
		switch {
		case c.state == "":
			c.state = apiv1.MemberActive
			if sh.Paused {
				c.state = apiv1.MemberPaused
			}
		case c.access && wasAccepted && prev == sh.Path:
			// Accepted before, inaccessible now: keep the root so the
			// index survives; the inventory retries and never tombstones
			// an unavailable root.
			c.state = apiv1.MemberUnavailable
		}
		if c.state == apiv1.MemberActive || c.state == apiv1.MemberPaused || c.state == apiv1.MemberUnavailable {
			accepted[sh.ShareID] = sh.Path
			roots = append(roots, inventory.Root{ShareID: sh.ShareID, Path: sh.Path, Exclusions: slices.Clone(sh.Policy.Exclusions)})
			if c.real == "" {
				c.real = resolve(sh.Path)
			}
			used = append(used, taken{c.real, "share " + sh.ShareID})
		}
		states[sh.ShareID] = c.state
		rep := apiv1.ShareReport{ShareID: sh.ShareID, MemberRevision: sh.MemberRevision, State: c.state, Message: c.msg}
		// Card ST2: whether the folder lies on a writable mount for this
		// process (systemd ReadWritePaths); the console warns otherwise.
		if w, root, known := writableAt(filepath.FromSlash(sh.Path)); known {
			rep.Writable, rep.WritableRoot = &w, root
		}
		reports = append(reports, rep)
		if c.state != n.states[sh.ShareID] {
			n.log().Info("share folder state", "share", sh.ShareID, "path", sh.Path, "state", c.state, "detail", c.msg)
		}
	}
	slices.SortFunc(reports, func(a, b apiv1.ShareReport) int { return strings.Compare(a.ShareID, b.ShareID) })
	slices.SortFunc(roots, func(a, b inventory.Root) int { return strings.Compare(a.ShareID, b.ShareID) })

	reportsChanged := !slices.EqualFunc(reports, n.reports, func(a, b apiv1.ShareReport) bool { return reflect.DeepEqual(a, b) })
	rootsChanged := !slices.EqualFunc(roots, n.roots, func(a, b inventory.Root) bool {
		return a.ShareID == b.ShareID && a.Path == b.Path && slices.Equal(a.Exclusions, b.Exclusions)
	})
	if !haveSnap {
		// No snapshot (unreadable persisted copy, first boot): keep what
		// was accepted, so a vanished folder is never recreated empty
		// once the controller's snapshot arrives.
		accepted = n.accepted
	}
	if !maps.Equal(accepted, n.accepted) {
		n.accepted = accepted
		n.saveLocked()
	}
	n.reports, n.shares, n.states = reports, all, states
	if rootsChanged {
		n.roots = roots
		close(n.changed)
		n.changed = make(chan struct{})
	}
	return reportsChanged
}

// checkFolder validates sh's folder on this host; an empty state means it
// passed (overlaps are checked by the caller). create allows making the
// missing folder itself (receiving roles only).
func (n *Node) checkFolder(sh apiv1.NodeShare, create bool) check {
	reject := func(access bool, format string, args ...any) check {
		return check{state: apiv1.MemberRejected, msg: fmt.Sprintf(format, args...), access: access}
	}
	clean, err := apiv1.CleanLocalPath(runtime.GOOS, sh.Path)
	if err != nil || clean != sh.Path {
		return reject(false, "folder %q is not a valid %s path", sh.Path, runtime.GOOS)
	}
	p := filepath.FromSlash(sh.Path)
	fi, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) && create && sh.Role.Receives() {
		// Create the folder itself, never missing parents: a typo or an
		// unmounted volume must not grow a new tree.
		if perr := os.Mkdir(p, 0o750); perr == nil {
			n.log().Info("share folder created", "share", sh.ShareID, "path", p)
		}
		fi, err = os.Stat(p)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist) && !create:
		return reject(true, "folder %s has disappeared (unmounted volume?); it is not recreated", p)
	case errors.Is(err, fs.ErrNotExist):
		return reject(true, "folder %s does not exist (parent folder missing, or role %s never creates it)", p, sh.Role)
	case err != nil:
		return reject(true, "folder %s is inaccessible: %v", p, cause(err))
	case !fi.IsDir():
		return reject(false, "%s is not a folder", p)
	}
	f, err := os.Open(p)
	if err == nil {
		_, err = f.Readdirnames(1)
		f.Close()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return reject(true, "folder %s cannot be listed: %v", p, cause(err))
	}
	if sh.Role.Receives() {
		tf, err := os.CreateTemp(p, inventory.PartialPrefix+"probe-*")
		if err != nil {
			return reject(true, "folder %s is not writable (role %s receives changes): %v", p, sh.Role, cause(err))
		}
		name := tf.Name()
		tf.Close()
		os.Remove(name)
	}
	return check{real: resolve(p)}
}

// cause drops the path from file errors (the message names it already).
func cause(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// resolveNear resolves symlinks in the longest existing ancestor of p and
// appends the rest, so a folder that does not exist yet compares like one
// that does.
func resolveNear(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(p, rest)
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// resolve returns p with symlinks resolved when possible.
func resolve(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// pathsOverlap reports whether a and b are the same folder or nested.
func pathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		a, b = strings.ToLower(a), strings.ToLower(b)
	}
	within := func(p, dir string) bool {
		return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
	}
	return within(a, b) || within(b, a)
}

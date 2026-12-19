// Package nodeactions runs the agent-side automation actions (card 37b)
// the controller delivers in a node's cluster snapshot: redial, alternate
// path and throttle on one sending peer's link, and a full inventory
// rescan. Each action runs once; its outcome is persisted and reported in
// every heartbeat until the action leaves the snapshot. Timed effects
// (alternate path, throttle) still running when the agent restarts are
// applied again.
package nodeactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	apiv1 "meridian/api/v1"
)

// StateFile holds the outcomes and running effects, inside
// <data_dir>/node.
const StateFile = "actions.json"

// SnapshotSource is the node's applied cluster state (control.Agent).
type SnapshotSource interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
	Changed() <-chan struct{}
}

// Handlers carry out the actions; each returns a short outcome message.
// A nil handler fails its kind ("not run by this node").
type Handlers struct {
	Redial        func(peer string) (string, error)
	AlternatePath func(peer string, until time.Time) (string, error)
	Throttle      func(peer string, rate uint64, until time.Time) (string, error)
	Rescan        func() (string, error)
}

// Runner is the "agent.actions" lifecycle service.
type Runner struct {
	Snapshots SnapshotSource
	// StatePath persists outcomes and effects (<data_dir>/node/actions.json).
	StatePath string
	Handlers  Handlers
	// Ready are closed once the handlers can work (replicator, inventory);
	// actions wait for them.
	Ready []<-chan struct{}
	// Nudge asks for a heartbeat now (control.Agent.Nudge). Optional.
	Nudge func()
	Log   *slog.Logger
	Now   func() time.Time

	mu      sync.Mutex
	results map[string]apiv1.NodeActionResult
	effects []Effect
}

// Effect is a timed action still in force.
type Effect struct {
	ID    string               `json:"id"`
	Kind  apiv1.NodeActionKind `json:"kind"`
	Peer  string               `json:"peer_node_id"`
	Rate  uint64               `json:"rate_bytes_per_second,omitempty"`
	Until time.Time            `json:"until"`
}

type stateDoc struct {
	Results map[string]apiv1.NodeActionResult `json:"results"`
	Effects []Effect                          `json:"effects,omitempty"`
}

// Name implements lifecycle.Service.
func (r *Runner) Name() string { return "agent.actions" }

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Results are the outcomes of the actions in the applied snapshot, for
// the next heartbeat (control.Agent.NodeActionResults).
func (r *Runner) Results() []apiv1.NodeActionResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]apiv1.NodeActionResult, 0, len(r.results))
	for _, res := range r.results {
		out = append(out, res)
	}
	slices.SortFunc(out, func(a, b apiv1.NodeActionResult) int { return strings.Compare(a.ID, b.ID) })
	if len(out) > apiv1.MaxReportedActionResults {
		out = out[:apiv1.MaxReportedActionResults]
	}
	return out
}

// Effects lists the timed effects in force (diagnostics, tests).
func (r *Runner) Effects() []Effect {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.effects)
}

// Run implements lifecycle.Service.
func (r *Runner) Run(ctx context.Context) error {
	if r.Log == nil {
		r.Log = slog.New(slog.DiscardHandler)
	}
	r.load()
	for _, ch := range r.Ready {
		select {
		case <-ch:
		case <-ctx.Done():
			return nil
		}
	}
	r.reapply()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		changed := r.Snapshots.Changed()
		r.Step()
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-tick.C:
		}
	}
}

// Step runs the snapshot's new actions, forgets outcomes of actions that
// left it and drops expired effects.
func (r *Runner) Step() {
	snap, ok := r.Snapshots.Snapshot()
	if !ok {
		return
	}
	now := r.now()
	r.mu.Lock()
	if r.results == nil {
		r.results = map[string]apiv1.NodeActionResult{}
	}
	var todo []apiv1.NodeAction
	live := map[string]bool{}
	for _, a := range snap.Actions {
		live[a.ID] = true
		if _, done := r.results[a.ID]; !done {
			todo = append(todo, a)
		}
	}
	dirty := false
	for id := range r.results {
		if !live[id] {
			delete(r.results, id)
			dirty = true
		}
	}
	n := len(r.effects)
	r.effects = slices.DeleteFunc(r.effects, func(e Effect) bool { return !now.Before(e.Until) })
	dirty = dirty || n != len(r.effects)
	r.mu.Unlock()
	for _, a := range todo {
		res, eff := r.run(a, now)
		r.mu.Lock()
		r.results[a.ID] = res
		if eff != nil {
			// A newer effect of the same kind on the same peer replaces it.
			r.effects = slices.DeleteFunc(r.effects, func(e Effect) bool { return e.Kind == eff.Kind && e.Peer == eff.Peer })
			r.effects = append(r.effects, *eff)
		}
		r.mu.Unlock()
		dirty = true
	}
	if !dirty {
		return
	}
	if err := r.save(); err != nil {
		r.Log.Warn("cannot persist node action outcomes", "err", err)
	}
	if len(todo) > 0 && r.Nudge != nil {
		r.Nudge()
	}
}

// run carries out one action.
func (r *Runner) run(a apiv1.NodeAction, now time.Time) (apiv1.NodeActionResult, *Effect) {
	res := apiv1.NodeActionResult{ID: a.ID, State: apiv1.ActionDone, At: now.UTC()}
	fail := func(msg string) (apiv1.NodeActionResult, *Effect) {
		res.State, res.Message = apiv1.ActionFailed, clip(msg)
		r.Log.Warn("node action failed", "id", a.ID, "kind", a.Kind, "peer", a.PeerNodeID, "err", msg)
		return res, nil
	}
	if !now.Before(a.ExpiresAt) {
		return fail("expired before the node ran it")
	}
	if err := a.Validate(); err != nil {
		return fail("invalid action: " + err.Error())
	}
	h := r.Handlers
	until := now.Add(time.Duration(a.DurationSeconds) * time.Second)
	var (
		msg string
		err error
		eff *Effect
	)
	missing := errors.New("this node does not run " + string(a.Kind) + " (no agent role)")
	switch a.Kind {
	case apiv1.NodeRedial:
		if err = missing; h.Redial != nil {
			msg, err = h.Redial(a.PeerNodeID)
		}
	case apiv1.NodeAlternatePath:
		if err = missing; h.AlternatePath != nil {
			msg, err = h.AlternatePath(a.PeerNodeID, until)
			eff = &Effect{ID: a.ID, Kind: a.Kind, Peer: a.PeerNodeID, Until: until}
		}
	case apiv1.NodeThrottle:
		if err = missing; h.Throttle != nil {
			msg, err = h.Throttle(a.PeerNodeID, a.RateBytesPerSecond, until)
			eff = &Effect{ID: a.ID, Kind: a.Kind, Peer: a.PeerNodeID, Rate: a.RateBytesPerSecond, Until: until}
		}
	case apiv1.NodeRescan:
		if err = missing; h.Rescan != nil {
			msg, err = h.Rescan()
		}
	default:
		err = fmt.Errorf("unknown node action kind %q", a.Kind)
	}
	if err != nil {
		return fail(err.Error())
	}
	res.Message = clip(msg)
	r.Log.Info("node action done", "id", a.ID, "kind", a.Kind, "peer", a.PeerNodeID, "result", res.Message)
	return res, eff
}

// reapply puts timed effects still in force back after a restart.
func (r *Runner) reapply() {
	now := r.now()
	r.mu.Lock()
	effs := slices.Clone(r.effects)
	r.mu.Unlock()
	for _, e := range effs {
		if !now.Before(e.Until) {
			continue
		}
		var err error
		switch e.Kind {
		case apiv1.NodeAlternatePath:
			if r.Handlers.AlternatePath != nil {
				_, err = r.Handlers.AlternatePath(e.Peer, e.Until)
			}
		case apiv1.NodeThrottle:
			if r.Handlers.Throttle != nil {
				_, err = r.Handlers.Throttle(e.Peer, e.Rate, e.Until)
			}
		}
		if err != nil {
			r.Log.Warn("cannot re-apply node action effect", "id", e.ID, "kind", e.Kind, "peer", e.Peer, "err", err)
		} else {
			r.Log.Info("node action effect re-applied", "id", e.ID, "kind", e.Kind, "peer", e.Peer, "until", e.Until)
		}
	}
}

func (r *Runner) load() {
	if r.Log == nil {
		r.Log = slog.New(slog.DiscardHandler)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.results = map[string]apiv1.NodeActionResult{}
	if r.StatePath == "" {
		return
	}
	b, err := os.ReadFile(r.StatePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			r.Log.Warn("cannot read node action state; starting empty", "err", err)
		}
		return
	}
	var doc stateDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		r.Log.Warn("discarding unreadable node action state", "err", err)
		return
	}
	for id, res := range doc.Results {
		if apiv1.ValidateID(id, apiv1.PrefixNodeAction) == nil {
			r.results[id] = res
		}
	}
	r.effects = doc.Effects
}

func (r *Runner) save() error {
	if r.StatePath == "" {
		return nil
	}
	r.mu.Lock()
	b, err := json.Marshal(stateDoc{Results: r.results, Effects: r.effects})
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.StatePath), 0o700); err != nil {
		return err
	}
	tmp := r.StatePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.StatePath)
}

// clip bounds an outcome message to what a heartbeat accepts, dropping
// control characters.
func clip(s string) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, strings.ToValidUTF8(s, "?"))
	if len(s) > 500 {
		s = s[:500]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

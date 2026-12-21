package nodesettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/listenslot"
)

// Node listener files inside <data_dir>/node (card ST5).
const (
	// ListenersFile holds the listener addresses committed after a trial,
	// so a restart binds them instead of the configuration file's.
	ListenersFile = "listeners.json"
	// ListenOverrideFile is the break-glass file: a JSON object of
	// listener key (listen.agent, ... or the file key agent.listen, ...)
	// to host:port. It always wins over the controller's settings.
	ListenOverrideFile = "listen_override"
)

// Listener is one node listener the settings may move.
type Listener struct {
	Service *listenslot.Service
	// Moved runs after a change was committed (heartbeat listener and
	// peer address reports).
	Moved func(addr string)
}

// Listeners applies the node listener keys (apiv1.NodeKeyListen*) as
// trials: the new address is bound next to the old one and kept only once
// a client connected to it (the controller probes it) before
// listen.trial_seconds pass; otherwise it is closed again and reported
// reverted. A new address that cannot be bound is reported failed and
// the old one keeps serving. HTTP/3 (UDP) cannot observe a connection
// without a valid certificate, so it is kept once bound for the trial
// time.
type Listeners struct {
	Dir  string
	Log  *slog.Logger
	Poll time.Duration // default 200ms
	// Trial maps listen.trial_seconds to the trial's duration (tests;
	// nil: seconds).
	Trial func(seconds int64) time.Duration

	mu        sync.Mutex
	items     map[string]*Listener
	committed map[string]string
	override  map[string]string
	running   map[string]*running
	failed    map[string]string
	reports   map[string]apiv1.NodeListenTrialReport
}

type running struct {
	to     string
	cancel context.CancelFunc
}

// NewListeners loads the committed addresses and the override file of
// dir (<data_dir>/node).
func NewListeners(dir string, log *slog.Logger) *Listeners {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	l := &Listeners{Dir: dir, Log: log, items: map[string]*Listener{}, committed: map[string]string{}, override: map[string]string{},
		running: map[string]*running{}, failed: map[string]string{}, reports: map[string]apiv1.NodeListenTrialReport{}}
	if b, err := os.ReadFile(filepath.Join(dir, ListenersFile)); err == nil {
		if err := json.Unmarshal(b, &l.committed); err != nil {
			log.Warn("ignoring unreadable committed listener addresses", "file", ListenersFile, "err", err)
			l.committed = map[string]string{}
		}
	}
	ov, err := ReadListenOverride(filepath.Join(dir, ListenOverrideFile))
	if err != nil {
		log.Error("ignoring unreadable listen_override file", "err", err)
	}
	if ov != nil {
		l.override = ov
		log.Warn("listen_override file is in effect: its addresses win over the controller's settings", "path", filepath.Join(dir, ListenOverrideFile))
	}
	return l
}

// ReadListenOverride reads a node listen_override file (nil when absent):
// keys are listener keys or their configuration-file keys.
func ReadListenOverride(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var raw map[string]string
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w (want a JSON object of listener key to host:port)", path, err)
	}
	out := map[string]string{}
	byFile := map[string]string{}
	for k, f := range apiv1.NodeListenKeys {
		byFile[f] = k
	}
	for k, v := range raw {
		if fk, ok := byFile[k]; ok {
			k = fk
		}
		if !apiv1.IsNodeListenKey(k) {
			return nil, fmt.Errorf("%s: unknown listener key %q", path, k)
		}
		if err := apiv1.ValidateListenAddress(v, true); err != nil {
			return nil, fmt.Errorf("%s: %s: %v", path, k, err)
		}
		out[k] = v
	}
	return out, nil
}

// Add registers a listener: it binds, in order, the override file's
// address, the last committed one, or the configuration file's.
func (l *Listeners) Add(it *Listener) {
	key := it.Service.Key
	l.mu.Lock()
	l.items[key] = it
	l.mu.Unlock()
	it.Service.Addr = func() string { return l.Initial(key, it.Service.File) }
}

// Initial is the address a listener binds at start.
func (l *Listeners) Initial(key, file string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.override[key]; a != "" {
		return a
	}
	if a := l.committed[key]; a != "" {
		return a
	}
	return file
}

func (l *Listeners) report(r apiv1.NodeListenTrialReport) {
	r.At = time.Now().UTC().Truncate(time.Second)
	l.mu.Lock()
	l.reports[r.Key] = r
	l.mu.Unlock()
}

// Reports are the listener changes for the next heartbeat: trials in
// progress and outcomes of the last 15 minutes.
func (l *Listeners) Reports() []apiv1.NodeListenTrialReport {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := time.Now().Add(-15 * time.Minute)
	var out []apiv1.NodeListenTrialReport
	for k, r := range l.reports {
		if r.State != apiv1.NodeListenTrial && r.State != apiv1.NodeListenOverride && r.At.Before(cut) {
			delete(l.reports, k)
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if len(out) > apiv1.MaxListenTrialReports {
		out = out[:apiv1.MaxListenTrialReports]
	}
	return out
}

// Apply moves listeners to the delivered addresses (nil: the file's).
func (l *Listeners) Apply(ctx context.Context, d *apiv1.NodeSettingsDelivery) {
	trialSecs := int64(apiv1.DefaultListenTrialSeconds)
	if n, ok := d.Int(apiv1.NodeKeyListenTrial); ok && n > 0 {
		trialSecs = n
	}
	l.mu.Lock()
	keys := make([]string, 0, len(l.items))
	for k := range l.items {
		keys = append(keys, k)
	}
	l.mu.Unlock()
	sort.Strings(keys)
	for _, key := range keys {
		l.mu.Lock()
		it := l.items[key]
		target := it.Service.File
		if s, ok := d.String(key); ok && s != "" {
			target = s
		}
		ov := l.override[key]
		r := l.running[key]
		failed := l.failed[key]
		l.mu.Unlock()
		if ov != "" {
			if target != ov {
				l.report(apiv1.NodeListenTrialReport{Key: key, From: ov, To: target, State: apiv1.NodeListenOverride,
					Message: "listen_override file sets " + ov + "; the setting is not applied"})
			}
			continue
		}
		if r != nil {
			if r.to == target {
				continue
			}
			r.cancel() // superseded: its new address closes
		}
		if target == "" {
			// No address to move to (an idle listener with neither a file
			// value nor a setting): it keeps what it has.
			continue
		}
		cur := it.Service.Slot.Primary()
		if cur == "" {
			cur = l.Initial(key, it.Service.File)
		}
		if target == cur || target == failed {
			continue
		}
		rctx, cancel := context.WithCancel(ctx)
		l.mu.Lock()
		l.running[key] = &running{to: target, cancel: cancel}
		delete(l.failed, key)
		l.mu.Unlock()
		dur := time.Duration(trialSecs) * time.Second
		if l.Trial != nil {
			dur = l.Trial(trialSecs)
		}
		go l.try(rctx, key, it, target, dur)
	}
}

// try runs one trial of key moving to to.
func (l *Listeners) try(ctx context.Context, key string, it *Listener, to string, trial time.Duration) {
	slot := it.Service.Slot
	done := func(failedAddr string) {
		l.mu.Lock()
		if r := l.running[key]; r != nil && r.to == to {
			delete(l.running, key)
		}
		if failedAddr != "" {
			l.failed[key] = failedAddr
		}
		l.mu.Unlock()
	}
	select {
	case <-slot.Started():
	case <-ctx.Done():
		done("")
		return
	}
	from := slot.Primary()
	if from == to {
		done("")
		return
	}
	if _, err := slot.Add(to); err != nil {
		l.Log.Warn("new listener address cannot be bound; keeping the old one", "listener", key, "from", from, "to", to, "err", err)
		l.report(apiv1.NodeListenTrialReport{Key: key, From: from, To: to, State: apiv1.NodeListenFailed, Message: cleanMsg(err.Error())})
		done(to)
		return
	}
	start := time.Now()
	if from == "" {
		// An idle listener (no address before, e.g. edge HTTPS turned on
		// from the console) has nothing to fall back to: reverting would
		// only switch it off again, and no client may come until DNS and a
		// certificate point at it. Bound is good enough.
		l.commit(key, it, from, to, "first address of an idle listener (nothing to fall back to)")
		done("")
		return
	}
	deadline := start.Add(trial).UTC().Truncate(time.Second)
	l.Log.Info("listener trial started: old address stays until a client reaches the new one", "listener", key, "from", from, "to", to,
		"deadline", deadline)
	l.report(apiv1.NodeListenTrialReport{Key: key, From: from, To: to, State: apiv1.NodeListenTrial, Deadline: &deadline,
		Message: "waiting for a client on " + to})
	poll := l.Poll
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	timer := time.NewTimer(trial)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			slot.Remove(to)
			l.report(apiv1.NodeListenTrialReport{Key: key, From: from, To: to, State: apiv1.NodeListenReverted,
				Message: "superseded by a newer setting or shutdown"})
			done("")
			return
		case <-tick.C:
			if seen := slot.Seen(to); !seen.IsZero() && !seen.Before(start) {
				l.commit(key, it, from, to, "a client connected to "+to)
				done("")
				return
			}
		case <-timer.C:
			if it.Service.UDP {
				l.commit(key, it, from, to, "bound for the trial time (UDP: no client check)")
				done("")
				return
			}
			slot.Remove(to)
			msg := fmt.Sprintf("no client reached %s within %s; kept %s", to, trial, from)
			l.Log.Warn("listener trial reverted", "listener", key, "from", from, "to", to)
			l.report(apiv1.NodeListenTrialReport{Key: key, From: from, To: to, State: apiv1.NodeListenReverted, Message: msg})
			done(to)
			return
		}
	}
}

func (l *Listeners) commit(key string, it *Listener, from, to, why string) {
	slot := it.Service.Slot
	slot.SetPrimary(to)
	slot.Remove(from)
	l.mu.Lock()
	if to == it.Service.File {
		delete(l.committed, key)
	} else {
		l.committed[key] = to
	}
	b, _ := json.MarshalIndent(l.committed, "", "  ")
	l.mu.Unlock()
	if err := writeAtomic(filepath.Join(l.Dir, ListenersFile), append(b, '\n')); err != nil {
		l.Log.Warn("could not persist the listener address; a restart binds the previous one", "listener", key, "err", err)
	}
	l.Log.Info("listener moved", "listener", key, "from", from, "to", to, "why", why)
	l.report(apiv1.NodeListenTrialReport{Key: key, From: from, To: to, State: apiv1.NodeListenCommitted, Message: why})
	if it.Moved != nil {
		it.Moved(to)
	}
}

func cleanMsg(s string) string {
	if len(s) > 400 {
		s = s[:400]
	}
	out := []rune{}
	for _, r := range s {
		if r >= 0x20 && r != 0x7f {
			out = append(out, r)
		}
	}
	return string(out)
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".listeners-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

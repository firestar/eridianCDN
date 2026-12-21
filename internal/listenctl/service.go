// Package listenctl manages the controller's listen addresses from the
// console, the API and MCP (card ST5): controller.listen,
// controller.node_listen, controller.public_url and the URL nodes use for
// the node listener. The configuration file only seeds them (imported
// once into resource "settings" ID apiv1.ListenSettingsID).
//
// A change never locks the operator out:
//
//   - it is validated first (syntax, bind test on this host, port
//     conflicts, nodes online that must follow);
//   - it is applied as a trial: the new listeners open next to the old
//     ones, nodes are told the new URL first (ClusterSnapshot.controller,
//     polls woken like "retry reachable"), and the old listeners stay
//     until the change is confirmed ("keep changes?"), which is allowed
//     only once a client reconnected on every new listener — the console
//     on the new API listener, every node online at the start on the new
//     node listener. Without confirmation in time the trial reverts by
//     itself; a restart drops it too (only confirmed values are stored);
//   - the break-glass file <data_dir>/controller/listen_override always
//     wins, and `eridian settings reset` (Reset) restores the file's values
//     while the controller is stopped.
//
// Node listener changes (node settings listen.*) are applied on the node
// (internal/nodesettings); the controller probes the new address when a
// node reports a trial (Observed) so an idle listener still sees a client.
package listenctl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/listenslot"
	"eridian/internal/store"
)

// OverrideFile is the break-glass file inside <data_dir>/controller: a
// JSON object with any of listen, node_listen, public_url, node_url. Its
// values always win over the stored ones.
const OverrideFile = "listen_override"

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time
	// Dir is <data_dir>/controller (OverrideFile lives there).
	Dir string
	// File are the configuration file's values (the seed).
	File apiv1.ListenValues
	// API and Nodes are the controller's listeners (Nodes nil without a
	// node listener).
	API, Nodes *listenslot.Slot
	// Changed rebuilds node snapshots (control.Service.Notify).
	Changed func()
	// Online lists the nodes online now (control.Service.OnlineNodes).
	Online func() []string
	// Wake wakes online nodes' polls so they fetch the new controller URL
	// at once (control.Service.RetryReachable).
	Wake func(ctx context.Context)
	// Auth switches cookie/origin checks to a new public URL and signs
	// users out; nil in tests.
	Auth *auth.Service
	// PublicURL receives every change of the effective public URL.
	PublicURL []func(string)
	// Probe dials a node's new listener address (default: TCP connect).
	Probe func(ctx context.Context, addr string) error
	// TrialDuration maps timeout_seconds to the trial's duration (tests;
	// nil: seconds).
	TrialDuration func(seconds int) time.Duration
	// ProbePeers lists the online nodes whose agents run listen probes
	// (control.Service.ListenProbePeers); a sample of them dials every
	// node listener trial too (ST5 follow-up). nil: controller probe only.
	ProbePeers func() []string
	// Reach gives a node's reachability endpoint and explicit addresses
	// (card PD3, control.Service): the controller probes trials at the
	// address it reaches the role at, and only peers that can reach the
	// node probe it. nil: the connection's source host, every peer.
	Reach func(id string) (apiv1.LinkEndpoint, []apiv1.ReachAddress, bool)
	// WakeNodes answers nodes' parked polls at once so probe requests go
	// out (control.Service.WakeNodes, the "retry reachable" wake path).
	WakeNodes func(ids []string)
	// Known lists the approved nodes (control.Service.KnownNodes): after a
	// confirmed node_listen change the previous node listener stays open
	// until each polled on the new one or an operator closes it (ST5
	// follow-up). nil: it closes at confirmation.
	Known func() []string
}

// Service is the controller listen settings.
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger

	mu     sync.Mutex
	rec    record
	rev    uint64
	loaded bool
	ready  chan struct{}
	trial  *trial
	last   *apiv1.ListenHistoryEntry
	// node listener trials reported by nodes, by node ID.
	nodeTrials map[string][]apiv1.NodeListenTrialReport
	probes     map[string]string // node|key|to -> probe outcome
	// peer are the peer probes of node listener trials by probe ID.
	peer map[string]*peerProbe
	// retireSeen are the nodes that polled on the new node listener while
	// the previous one is retiring (in memory: after a restart nodes are
	// seen again with their next poll).
	retireSeen map[string]bool
}

// peerProbeTimeout is how long a peer probe waits for an answer.
const peerProbeTimeout = time.Minute

type peerProbe struct {
	id, subject, target, peer, addr string
	state, message                  string
	issued, at                      time.Time
}

type record struct {
	Current apiv1.ListenValues         `json:"current"`
	History []apiv1.ListenHistoryEntry `json:"history"`
	// Pushed: nodes were told the endpoint once; keep telling them so a
	// later return to the file's values reaches them too.
	Pushed bool `json:"pushed,omitempty"`
	// Retiring is the previous node listener kept open after a confirmed
	// node_listen change, RetireTo the new one (ST5 follow-up).
	Retiring *apiv1.ListenRetiring `json:"retiring,omitempty"`
	RetireTo string                `json:"retire_to,omitempty"`
}

type trial struct {
	apiv1.ListenTrial
	online  map[string]bool // nodes online at the start
	seen    map[string]bool // nodes polling on the new node listener
	timer   *time.Timer
	actorID string
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Probe == nil {
		opts.Probe = func(ctx context.Context, addr string) error {
			c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return err
			}
			return c.Close()
		}
	}
	return &Service{src: src, opts: opts, log: opts.Logger, ready: make(chan struct{}),
		nodeTrials: map[string][]apiv1.NodeListenTrialReport{}, probes: map[string]string{},
		peer: map[string]*peerProbe{}, retireSeen: map[string]bool{}}
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.listen" }

// Ready is closed once the stored values are loaded (listeners bind
// Effective after it).
func (s *Service) Ready() <-chan struct{} { return s.ready }

// Run loads the stored values once the store is open and waits for
// shutdown. A trial in progress at shutdown is dropped (reverted).
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	if err := s.Load(ctx); err != nil {
		s.log.Error("loading listen settings failed; configuration file values stay in effect", "err", err)
	}
	s.mu.Lock()
	select {
	case <-s.ready:
	default:
		close(s.ready)
	}
	s.mu.Unlock()
	s.reopenRetiring(ctx)
	// A pending server removed from the fleet never polls again: recheck
	// the retiring listener now and then so it still closes by itself.
	tick := time.NewTicker(time.Minute)
	for done := false; !done; {
		select {
		case <-tick.C:
			s.checkRetiring(ctx)
		case <-ctx.Done():
			done = true
		}
	}
	tick.Stop()
	s.mu.Lock()
	if s.trial != nil {
		s.trial.timer.Stop()
		s.log.Warn("listen change was not confirmed before shutdown; it is dropped", "trial", s.trial.ID)
	}
	s.mu.Unlock()
	return nil
}

func (s *Service) store() (*store.Store, error) {
	select {
	case <-s.src.Ready():
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := s.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

func read(r *store.ReadTx) (record, uint64, bool, error) {
	var rec record
	res, err := r.Get(apiv1.ResourceSettings, apiv1.ListenSettingsID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return rec, 0, false, nil
	}
	if err != nil {
		return rec, 0, false, err
	}
	if err := json.Unmarshal(res.Data, &rec); err != nil {
		return rec, 0, false, apiv1.Wrap(apiv1.CodeInternal, err, "decode listen settings")
	}
	return rec, res.Revision, true, nil
}

var importActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: apiv1.SettingsImportActor}

// Load reads the stored values, importing the file's on first start.
func (s *Service) Load(ctx context.Context) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	var (
		rec record
		rev uint64
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		var ok bool
		var err error
		if rec, rev, ok, err = read(&tx.ReadTx); err != nil || ok {
			return err
		}
		rec = record{Current: s.opts.File, History: []apiv1.ListenHistoryEntry{{Values: s.opts.File, Outcome: "imported",
			Reason: "configuration file seed", At: tx.Now().UTC(), By: "system:" + apiv1.SettingsImportActor}}}
		data, _ := json.Marshal(rec)
		r, err := tx.Create(apiv1.ResourceSettings, apiv1.ListenSettingsID, data, store.Change{Actor: importActor,
			Summary: "listen settings imported from the configuration file"})
		rev = r.Number
		return err
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.rec, s.rev, s.loaded = rec, rev, true
	eff := s.effectiveLocked()
	s.mu.Unlock()
	if eff.PublicURL != s.opts.File.PublicURL {
		s.publish(eff.PublicURL)
	}
	if ov, _ := s.Override(); ov != nil {
		s.log.Warn("listen_override file is in effect: its values win over the console's", "path", s.OverridePath(), "fields", ov.Fields())
	}
	return nil
}

// OverridePath is the break-glass file's path.
func (s *Service) OverridePath() string { return filepath.Join(s.opts.Dir, OverrideFile) }

// Override reads the break-glass file (nil: none). A malformed file is
// reported and ignored.
func (s *Service) Override() (*apiv1.ListenValues, error) {
	return ReadOverride(s.OverridePath())
}

// ReadOverride reads a listen_override file (nil, nil when absent).
func ReadOverride(path string) (*apiv1.ListenValues, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var v apiv1.ListenValues
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%s: %w (want a JSON object with listen, node_listen, public_url, node_url)", path, err)
	}
	return &v, nil
}

// Effective are the values in effect: stored (or the file's before the
// first load) with the override file on top.
func (s *Service) Effective() apiv1.ListenValues {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveLocked()
}

func (s *Service) effectiveLocked() apiv1.ListenValues {
	v := s.opts.File
	if s.loaded {
		v = s.rec.Current
	}
	ov, err := s.Override()
	if err != nil {
		s.log.Error("ignoring unreadable listen_override file", "err", err)
	}
	if ov != nil {
		v = v.Over(*ov)
	}
	return v
}

// Endpoint is what nodes are told about the node listener
// (control.Options.Endpoint): during a trial the new URL first, then the
// old; nil while the values never left the file's.
func (s *Service) Endpoint() *apiv1.ControllerEndpoint {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var vs []apiv1.ListenValues
	switch {
	case s.trial != nil && nodeChange(s.trial.Changed):
		vs = []apiv1.ListenValues{s.trial.To, s.trial.From}
	case s.rec.Pushed:
		vs = []apiv1.ListenValues{s.effectiveLocked()}
	default:
		eff := s.effectiveLocked()
		if eff.NodeListen == s.opts.File.NodeListen && eff.NodeURL == "" {
			return nil
		}
		vs = []apiv1.ListenValues{eff}
	}
	ep := &apiv1.ControllerEndpoint{}
	for _, v := range vs {
		switch {
		case v.NodeListen == "":
		case v.NodeURL != "":
			if !slices.Contains(ep.URLs, strings.TrimSuffix(v.NodeURL, "/")) {
				ep.URLs = append(ep.URLs, strings.TrimSuffix(v.NodeURL, "/"))
			}
		default:
			if p := apiv1.PortOf(v.NodeListen); p > 0 && !slices.Contains(ep.Ports, p) {
				ep.Ports = append(ep.Ports, p)
			}
		}
	}
	if len(ep.URLs) == 0 && len(ep.Ports) == 0 {
		return nil
	}
	return ep
}

func nodeChange(changed []string) bool {
	return slices.Contains(changed, apiv1.ListenFieldNodeListen) || slices.Contains(changed, apiv1.ListenFieldNodeURL)
}

func reauthChange(changed []string) bool {
	return nodeChange(changed) || slices.Contains(changed, apiv1.ListenFieldPublicURL)
}

// Validate checks a change without applying it.
func (s *Service) Validate(ctx context.Context, ch apiv1.ListenChange) apiv1.ListenValidation {
	out := apiv1.ListenValidation{Schema: apiv1.SchemaListenValidation, Changed: []string{}, Checks: []apiv1.ListenCheck{}}
	add := func(c apiv1.ListenCheck) { out.Checks = append(out.Checks, c) }
	next := ch.Values
	if err := next.Validate(); err != nil {
		e := err.(*apiv1.Error)
		add(apiv1.ListenCheck{Name: "syntax", Field: e.Field, Message: e.Message})
	} else {
		add(apiv1.ListenCheck{Name: "syntax", OK: true, Message: "addresses and URLs are well formed"})
	}
	cur := s.Effective()
	out.Changed = next.Changed(cur)
	if out.Changed == nil {
		out.Changed = []string{}
	}
	if len(out.Changed) == 0 {
		add(apiv1.ListenCheck{Name: "change", Message: "nothing changed"})
	}
	if ov, err := s.Override(); err != nil {
		add(apiv1.ListenCheck{Name: "override", Message: "listen_override file is unreadable: " + err.Error()})
	} else if ov != nil {
		for _, f := range out.Changed {
			if slices.Contains(ov.Fields(), f) {
				add(apiv1.ListenCheck{Name: "override", Field: f, Message: fmt.Sprintf("%s is set by %s, which always wins; remove it there first", f, s.OverridePath())})
			}
		}
	}
	for _, f := range out.Changed {
		switch f {
		case apiv1.ListenFieldListen:
			if next.Listen == "" {
				continue
			}
			if err := s.opts.API.CheckBind(next.Listen, false); err != nil {
				add(apiv1.ListenCheck{Name: "bind", Field: f, Message: fmt.Sprintf("cannot listen on %s on this host: %v", next.Listen, err)})
			} else {
				add(apiv1.ListenCheck{Name: "bind", Field: f, OK: true, Message: next.Listen + " can be bound on this host"})
			}
		case apiv1.ListenFieldNodeListen:
			switch {
			case cur.NodeListen != "" && next.NodeListen == "":
				add(apiv1.ListenCheck{Name: "bind", Field: f, Message: "the node listener cannot be removed from the console: every node would be cut off"})
			case s.opts.Nodes == nil:
				add(apiv1.ListenCheck{Name: "bind", Field: f, Message: "this controller runs without a node listener; set controller.node_listen in the configuration file and restart"})
			default:
				if err := s.opts.Nodes.CheckBind(next.NodeListen, false); err != nil {
					add(apiv1.ListenCheck{Name: "bind", Field: f, Message: fmt.Sprintf("cannot listen on %s on this host: %v", next.NodeListen, err)})
				} else {
					add(apiv1.ListenCheck{Name: "bind", Field: f, OK: true, Message: next.NodeListen + " can be bound on this host"})
				}
			}
		case apiv1.ListenFieldPublicURL:
			add(apiv1.ListenCheck{Name: "public_url", Field: f, OK: true, Warning: true,
				Message: "cookie and origin checks, setup links and the OAuth issuer move to the new URL; every console user signs in again"})
		}
	}
	if next.Listen != "" && next.NodeListen != "" && apiv1.PortOf(next.Listen) == apiv1.PortOf(next.NodeListen) && apiv1.SameBindHost(next.Listen, next.NodeListen) {
		add(apiv1.ListenCheck{Name: "port_conflict", Field: apiv1.ListenFieldNodeListen, Message: "the API and node listeners would share a port"})
	} else if len(out.Changed) > 0 {
		add(apiv1.ListenCheck{Name: "port_conflict", OK: true, Message: "API and node listeners use different ports"})
	}
	if nodeChange(out.Changed) {
		online := s.online()
		msg := fmt.Sprintf("%d online server(s) get the new controller URL first; confirming waits until each reconnected on it", len(online))
		switch {
		case slices.Contains(out.Changed, apiv1.ListenFieldNodeListen) && s.opts.Known != nil:
			msg += "; the old node listener stays open after confirmation until every server offline now reconnected and moved to the new one (or you close it)"
		case slices.Contains(out.Changed, apiv1.ListenFieldNodeListen):
			msg += "; servers offline now keep the old URL and need controller_url updated (or a listen_override) once the old listener closes"
		default:
			msg += "; servers offline now keep using the old URL until they reconnect, so keep it resolving to this controller until they did"
		}
		add(apiv1.ListenCheck{Name: "nodes_reachable", OK: true, Warning: true, Message: msg})
		if r := s.retiring(); r != nil {
			add(apiv1.ListenCheck{Name: "previous_listener", Field: apiv1.ListenFieldNodeListen,
				Message: fmt.Sprintf("the previous node listener %s is still open for %d server(s) that have not moved yet; wait for them or close it first", r.NodeListen, len(r.Pending))})
		}
	}
	out.Reauth = reauthChange(out.Changed)
	out.OK = true
	for _, c := range out.Checks {
		if !c.OK {
			out.OK = false
		}
	}
	return out
}

func (s *Service) online() []string {
	if s.opts.Online == nil {
		return nil
	}
	return s.opts.Online()
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "lt_" + hex.EncodeToString(b[:])
}

// Apply validates ch and starts a trial. consoleHost is the Host the
// request came to and tls whether it came over TLS (for the confirm URL).
func (s *Service) Apply(ctx context.Context, actor apiv1.Actor, ch apiv1.ListenChange, consoleHost string, tls bool) (apiv1.ListenSettings, error) {
	if err := ch.Validate(); err != nil {
		return apiv1.ListenSettings{}, err
	}
	v := s.Validate(ctx, ch)
	if !v.OK {
		for _, c := range v.Checks {
			if !c.OK {
				return apiv1.ListenSettings{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s", c.Message).WithField("values." + c.Field).
					WithDetail("check", c.Name)
			}
		}
	}
	if _, err := s.store(); err != nil {
		return apiv1.ListenSettings{}, err
	}
	timeout := ch.TimeoutSeconds
	if timeout == 0 {
		timeout = apiv1.DefaultListenTrialSeconds
	}
	s.mu.Lock()
	if s.trial != nil {
		s.mu.Unlock()
		return apiv1.ListenSettings{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "a listen change is being tried: keep or revert it first").
			WithDetail("trial_id", s.trial.ID)
	}
	from := s.effectiveLocked()
	to := ch.Values
	s.mu.Unlock()
	var opened []func()
	undo := func() {
		for _, f := range opened {
			f()
		}
	}
	if to.Listen != from.Listen {
		if _, err := s.opts.API.Add(to.Listen); err != nil {
			return apiv1.ListenSettings{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "cannot open %s: %v", to.Listen, err).WithField("values.listen")
		}
		opened = append(opened, func() { s.opts.API.Remove(to.Listen) })
	}
	if to.NodeListen != from.NodeListen {
		if _, err := s.opts.Nodes.Add(to.NodeListen); err != nil {
			undo()
			return apiv1.ListenSettings{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "cannot open %s: %v", to.NodeListen, err).WithField("values.node_listen")
		}
		opened = append(opened, func() { s.opts.Nodes.Remove(to.NodeListen) })
	}
	now := s.opts.Now().UTC().Truncate(time.Second)
	t := &trial{ListenTrial: apiv1.ListenTrial{ID: newID(), From: from, To: to, Changed: v.Changed, StartedAt: now,
		Deadline: now.Add(time.Duration(timeout) * time.Second), StartedBy: actorName(actor)},
		online: map[string]bool{}, seen: map[string]bool{}, actorID: actor.ID}
	t.ConfirmURL = confirmURL(from, to, consoleHost, tls)
	if nodeChange(v.Changed) {
		for _, id := range s.online() {
			t.online[id] = true
		}
	}
	t.NodesOnline = len(t.online)
	s.mu.Lock()
	if s.trial != nil { // lost a race with another apply
		s.mu.Unlock()
		undo()
		return apiv1.ListenSettings{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "a listen change is being tried: keep or revert it first")
	}
	s.trial = t
	if publicURLTrial(t) && s.opts.Auth != nil {
		s.opts.Auth.SetTrialPublicURL(t.To.PublicURL)
	}
	id := t.ID
	dur := time.Duration(timeout) * time.Second
	if s.opts.TrialDuration != nil {
		dur = s.opts.TrialDuration(timeout)
	}
	t.timer = time.AfterFunc(dur, func() {
		_, err := s.revert(context.Background(), apiv1.Actor{Kind: apiv1.ActorSystem, ID: "listen_trial"}, id,
			fmt.Sprintf("not confirmed within %ds", timeout))
		if err != nil && apiv1.CodeOf(err) != apiv1.CodeNotFound {
			s.log.Error("automatic listen revert failed", "trial", id, "err", err)
		}
	})
	s.mu.Unlock()
	s.audit(ctx, actor, "settings.listen_trial_started", map[string]any{"trial_id": id, "changed": v.Changed, "from": from, "to": to,
		"timeout_seconds": timeout})
	s.log.Info("listen change applied as a trial; old listeners stay until it is confirmed", "trial", id, "changed", v.Changed,
		"deadline", t.Deadline)
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	if nodeChange(v.Changed) && s.opts.Wake != nil {
		go s.opts.Wake(context.WithoutCancel(ctx))
	}
	return s.Get(ctx)
}

func actorName(a apiv1.Actor) string {
	if a.Kind == apiv1.ActorSystem {
		return "system:" + a.ID
	}
	return a.ID
}

// publicURLTrial: the trial sets a new public URL, which must be proven
// from a browser on it before it is kept.
func publicURLTrial(t *trial) bool {
	return slices.Contains(t.Changed, apiv1.ListenFieldPublicURL) && auth.OriginOf(t.To.PublicURL) != ""
}

// confirmURL is where the console confirms: the new public URL, or the
// new API listener on the host the operator used.
func confirmURL(from, to apiv1.ListenValues, host string, tls bool) string {
	scheme := "http"
	if tls {
		scheme = "https"
	}
	path := "/settings#listen"
	if to.PublicURL != "" && to.PublicURL != from.PublicURL {
		return strings.TrimSuffix(to.PublicURL, "/") + path
	}
	if to.Listen != from.Listen {
		h := host
		if hh, _, err := net.SplitHostPort(host); err == nil {
			h = hh
		}
		if h == "" {
			h, _, _ = net.SplitHostPort(to.Listen)
		}
		if h == "" {
			h = "localhost"
		}
		return scheme + "://" + net.JoinHostPort(h, strconv.Itoa(apiv1.PortOf(to.Listen))) + path
	}
	return ""
}

// status fills t's progress fields. Callers hold s.mu.
func (s *Service) statusLocked(t *trial) apiv1.ListenTrial {
	out := t.ListenTrial
	out.Changed = slices.Clone(t.Changed)
	out.Waiting = nil
	if slices.Contains(t.Changed, apiv1.ListenFieldListen) {
		out.APIReconnected = !s.opts.API.Seen(t.To.Listen).IsZero()
	}
	if publicURLTrial(t) {
		out.Waiting = append(out.Waiting, "confirmation from the console opened on the new public URL "+t.ConfirmURL)
	} else if slices.Contains(t.Changed, apiv1.ListenFieldListen) {
		out.Waiting = append(out.Waiting, "confirmation from the console on "+t.ConfirmURL)
	}
	if nodeChange(t.Changed) {
		n := 0
		var missing []string
		for id := range t.online {
			if t.seen[id] {
				n++
			} else {
				missing = append(missing, id)
			}
		}
		sort.Strings(missing)
		out.NodesReconnected = n
		if len(missing) > 0 {
			if len(missing) > 5 {
				missing = append(missing[:5], fmt.Sprintf("and %d more", len(missing)-5))
			}
			out.Waiting = append(out.Waiting, "servers reconnecting on the new node listener: "+strings.Join(missing, ", "))
		}
	}
	out.Ready = out.NodesReconnected == out.NodesOnline
	return out
}

// Confirm keeps the pending trial. local is the address the request
// arrived on: when the API listener changes it must be the new one.
// origin is the request's Origin header: when public_url changes to a URL
// it must be that URL's origin, so only a browser that opened the console
// on the new URL (and kept its session cookie there) can keep it — an
// operator on the old address, MCP or an API client cannot (card ST5 gap:
// a mistyped public_url would switch cookie and origin checks to a URL
// nobody can reach and lock the console out).
func (s *Service) Confirm(ctx context.Context, actor apiv1.Actor, id string, local net.Addr, origin string) (apiv1.ListenSettings, error) {
	s.mu.Lock()
	t := s.trial
	if t == nil || t.ID != id {
		s.mu.Unlock()
		return apiv1.ListenSettings{}, apiv1.Errorf(apiv1.CodeNotFound, "listen trial %s is not pending (it may have reverted)", id).WithField("trial_id")
	}
	st := s.statusLocked(t)
	if slices.Contains(t.Changed, apiv1.ListenFieldListen) {
		b := s.opts.API.Bound(t.To.Listen)
		if b == nil || local == nil || portOfAddr(local) != portOfAddr(b) {
			s.mu.Unlock()
			return apiv1.ListenSettings{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
				"confirm from the new address (%s) to prove it is reachable", t.ConfirmURL).WithDetail("reason", "confirm_on_new_listener")
		}
	}
	if publicURLTrial(t) && !strings.EqualFold(strings.TrimSuffix(origin, "/"), auth.OriginOf(t.To.PublicURL)) {
		s.mu.Unlock()
		return apiv1.ListenSettings{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"keep a public URL change from the console opened on it (%s), signed in there: that proves browsers reach it and keep their session", t.ConfirmURL).
			WithDetail("reason", "confirm_on_new_public_url")
	}
	if !st.Ready {
		s.mu.Unlock()
		return apiv1.ListenSettings{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "not every client reconnected yet: %s", strings.Join(st.Waiting, "; ")).
			WithDetail("reason", "waiting")
	}
	t.timer.Stop()
	s.trial = nil
	s.mu.Unlock()
	// ST5 follow-up: servers that were offline during the trial still know
	// only the old node listener; it stays open until each polled on the
	// new one (or an operator closes it).
	var pending []string
	moved := t.To.NodeListen != t.From.NodeListen && t.From.NodeListen != "" && s.opts.Nodes != nil
	if moved && s.opts.Known != nil {
		for _, id := range s.opts.Known() {
			if !t.seen[id] {
				pending = append(pending, id)
			}
		}
	}
	now := s.opts.Now().UTC().Truncate(time.Second)
	entry := apiv1.ListenHistoryEntry{Values: t.To, Outcome: apiv1.ListenTrialConfirmed, At: now, By: actorName(actor)}
	if err := s.write(ctx, actor, "listen settings changed: "+strings.Join(t.Changed, ", "), func(rec *record) {
		// Fields the override file sets keep their stored value.
		rec.Current = mergeStored(rec.Current, t.To, t.Changed)
		rec.Pushed = rec.Pushed || nodeChange(t.Changed)
		rec.History = prepend(rec.History, entry)
		if len(pending) > 0 {
			rec.Retiring = &apiv1.ListenRetiring{TrialID: t.ID, NodeListen: t.From.NodeListen, Since: now, Pending: pending}
			rec.RetireTo = t.To.NodeListen
		}
	}); err != nil {
		// Nothing stored: put the trial back so it can be retried or reverts.
		s.mu.Lock()
		if s.trial == nil {
			s.trial = t
			t.timer.Reset(time.Until(t.Deadline))
		}
		s.mu.Unlock()
		return apiv1.ListenSettings{}, err
	}
	s.mu.Lock()
	s.last = &entry
	s.mu.Unlock()
	if t.To.Listen != t.From.Listen {
		s.opts.API.SetPrimary(t.To.Listen)
		old := t.From.Listen
		time.AfterFunc(2*time.Second, func() { s.opts.API.Remove(old) })
	}
	if moved {
		s.opts.Nodes.SetPrimary(t.To.NodeListen)
		if len(pending) == 0 {
			s.opts.Nodes.Remove(t.From.NodeListen)
		} else {
			s.mu.Lock()
			s.retireSeen = maps.Clone(t.seen)
			s.mu.Unlock()
			s.log.Warn("previous node listener stays open until every server moved to the new one", "addr", t.From.NodeListen,
				"servers", len(pending))
		}
	}
	if slices.Contains(t.Changed, apiv1.ListenFieldPublicURL) {
		s.publish(t.To.PublicURL)
	}
	s.audit(ctx, actor, "settings.listen_confirmed", map[string]any{"trial_id": t.ID, "changed": t.Changed, "values": t.To})
	if reauthChange(t.Changed) && s.opts.Auth != nil {
		if n, err := s.opts.Auth.RevokeAllSessions(ctx, actor, "listen settings changed: sign in again"); err != nil {
			s.log.Error("could not sign users out after a listen change", "err", err)
		} else {
			s.log.Info("console users signed out after a listen change", "sessions", n)
		}
	}
	s.log.Info("listen change confirmed; old listeners closed", "trial", t.ID, "changed", t.Changed)
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	return s.Get(ctx)
}

func mergeStored(stored, to apiv1.ListenValues, changed []string) apiv1.ListenValues {
	for _, f := range changed {
		switch f {
		case apiv1.ListenFieldListen:
			stored.Listen = to.Listen
		case apiv1.ListenFieldNodeListen:
			stored.NodeListen = to.NodeListen
		case apiv1.ListenFieldPublicURL:
			stored.PublicURL = to.PublicURL
		case apiv1.ListenFieldNodeURL:
			stored.NodeURL = to.NodeURL
		}
	}
	return stored
}

func prepend(h []apiv1.ListenHistoryEntry, e apiv1.ListenHistoryEntry) []apiv1.ListenHistoryEntry {
	out := append([]apiv1.ListenHistoryEntry{e}, h...)
	if len(out) > apiv1.MaxListenHistory {
		out = out[:apiv1.MaxListenHistory]
	}
	return out
}

func portOfAddr(a net.Addr) int {
	if t, ok := a.(*net.TCPAddr); ok {
		return t.Port
	}
	return apiv1.PortOf(a.String())
}

// Revert drops the pending trial: the new listeners close, nodes are told
// the old URL again.
func (s *Service) Revert(ctx context.Context, actor apiv1.Actor, id, reason string) (apiv1.ListenSettings, error) {
	if _, err := s.revert(ctx, actor, id, reason); err != nil {
		return apiv1.ListenSettings{}, err
	}
	return s.Get(ctx)
}

func (s *Service) revert(ctx context.Context, actor apiv1.Actor, id, reason string) (*trial, error) {
	s.mu.Lock()
	t := s.trial
	if t == nil || t.ID != id {
		s.mu.Unlock()
		return nil, apiv1.Errorf(apiv1.CodeNotFound, "listen trial %s is not pending", id).WithField("trial_id")
	}
	t.timer.Stop()
	s.trial = nil
	entry := apiv1.ListenHistoryEntry{Values: t.To, Outcome: apiv1.ListenTrialReverted, Reason: reason,
		At: s.opts.Now().UTC().Truncate(time.Second), By: actorName(actor)}
	s.mu.Unlock()
	if publicURLTrial(t) && s.opts.Auth != nil {
		s.opts.Auth.SetTrialPublicURL("")
	}
	if t.To.Listen != t.From.Listen {
		s.opts.API.Remove(t.To.Listen)
	}
	if t.To.NodeListen != t.From.NodeListen && s.opts.Nodes != nil {
		s.opts.Nodes.Remove(t.To.NodeListen)
	}
	if err := s.write(ctx, actor, "listen change reverted: "+reason, func(rec *record) {
		// Nodes were told [new, old]: keep pushing the old endpoint so
		// they drop the closed new URL from their candidates.
		rec.Pushed = rec.Pushed || nodeChange(t.Changed)
		rec.History = prepend(rec.History, entry)
	}); err != nil {
		s.log.Warn("could not record the listen revert", "err", err)
	}
	// The outcome shows once the history has it.
	s.mu.Lock()
	s.last = &entry
	s.mu.Unlock()
	s.audit(ctx, actor, "settings.listen_reverted", map[string]any{"trial_id": t.ID, "changed": t.Changed, "reason": reason})
	s.log.Warn("listen change reverted; previous listeners stay", "trial", t.ID, "reason", reason)
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
	return t, nil
}

func (s *Service) publish(u string) {
	if s.opts.Auth != nil && u != "" {
		s.opts.Auth.SetPublicURL(u)
	}
	for _, f := range s.opts.PublicURL {
		f(u)
	}
}

// PublicURL is the effective public URL.
func (s *Service) PublicURL() string { return s.Effective().PublicURL }

func (s *Service) write(ctx context.Context, actor apiv1.Actor, summary string, change func(*record)) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	var (
		rec record
		rev uint64
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, r, ok, err := read(&tx.ReadTx)
		if err != nil {
			return err
		}
		if !ok {
			cur = record{Current: s.opts.File}
		}
		change(&cur)
		data, _ := json.Marshal(cur)
		var res apiv1.Revision
		if ok {
			res, err = tx.Update(apiv1.ResourceSettings, apiv1.ListenSettingsID, r, data, store.Change{Actor: actor, Summary: summary})
		} else {
			res, err = tx.Create(apiv1.ResourceSettings, apiv1.ListenSettingsID, data, store.Change{Actor: actor, Summary: summary})
		}
		rec, rev = cur, res.Number
		return err
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.rec, s.rev, s.loaded = rec, rev, true
	s.mu.Unlock()
	return nil
}

func (s *Service) audit(ctx context.Context, actor apiv1.Actor, typ string, data map[string]any) {
	st, err := s.store()
	if err != nil {
		return
	}
	b, _ := json.Marshal(data)
	ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
		Subject: apiv1.Subject{Kind: apiv1.ResourceSettings, ID: apiv1.ListenSettingsID}, Data: b}
	if err := st.Update(ctx, func(tx *store.Tx) error { _, err := tx.Append(ev); return err }); err != nil {
		s.log.Warn("could not audit listen change", "type", typ, "err", err)
	}
}

// Get returns the view.
func (s *Service) Get(ctx context.Context) (apiv1.ListenSettings, error) {
	ov, ovErr := s.Override()
	known := s.known()
	s.mu.Lock()
	defer s.mu.Unlock()
	v := apiv1.ListenSettings{Schema: apiv1.SchemaListenSettings, Revision: s.rev, Current: s.opts.File, File: s.opts.File,
		OverridePath: s.OverridePath(), Overridden: []string{}, History: []apiv1.ListenHistoryEntry{},
		DefaultTimeoutSeconds: apiv1.DefaultListenTrialSeconds, NodeTrials: []apiv1.NodeListenTrialStatus{}}
	if s.loaded {
		v.Current = s.rec.Current
		v.History = slices.Clone(s.rec.History)
	}
	v.Effective = v.Current
	if ovErr == nil && ov != nil {
		v.Override = ov
		v.Overridden = ov.Fields()
		v.Effective = v.Current.Over(*ov)
	}
	if s.trial != nil {
		st := s.statusLocked(s.trial)
		v.Pending = &st
	}
	v.Bound.API = s.opts.API.Addrs()
	v.Bound.Nodes = []string{}
	if s.opts.Nodes != nil {
		v.Bound.Nodes = s.opts.Nodes.Addrs()
	}
	if v.Bound.API == nil {
		v.Bound.API = []string{}
	}
	v.LastOutcome = s.last
	s.mu.Unlock()
	v.NodeEndpoint = s.Endpoint()
	s.mu.Lock()
	ids := make([]string, 0, len(s.nodeTrials))
	for id := range s.nodeTrials {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		for _, r := range s.nodeTrials[id] {
			k := id + "|" + r.Key + "|" + r.To
			v.NodeTrials = append(v.NodeTrials, apiv1.NodeListenTrialStatus{NodeID: id, NodeListenTrialReport: r,
				Probe: s.probes[k], PeerProbes: s.peerProbesLocked(k)})
		}
	}
	sort.SliceStable(v.NodeTrials, func(i, j int) bool { return v.NodeTrials[i].At.After(v.NodeTrials[j].At) })
	v.Retiring = s.retiringLocked(known)
	return v, nil
}

// Observed is called with every node heartbeat (control.Options.Observed)
// on the node listener: it counts nodes reconnecting on a new node
// listener (during a trial, and while the previous one is retiring),
// probes node listener trials from the controller and asks a sample of
// other servers to probe them too, and records their answers.
func (s *Service) Observed(ctx context.Context, n apiv1.NodeIdentity, hb apiv1.Heartbeat, remote string) {
	if s == nil {
		return
	}
	local, _ := ctx.Value(http.LocalAddrContextKey).(net.Addr)
	// Peers that can probe, read before s.mu (control's lock).
	var peers []string
	if s.opts.ProbePeers != nil && slices.ContainsFunc(hb.ListenTrials, func(r apiv1.NodeListenTrialReport) bool {
		return r.State == apiv1.NodeListenTrial
	}) {
		peers = slices.DeleteFunc(s.opts.ProbePeers(), func(id string) bool { return id == n.ID })
	}
	now := s.opts.Now().UTC()
	s.mu.Lock()
	if t := s.trial; t != nil && local != nil && nodeChange(t.Changed) && s.opts.Nodes != nil {
		if b := s.opts.Nodes.Bound(t.To.NodeListen); b != nil && portOfAddr(b) == portOfAddr(local) && !t.seen[n.ID] {
			t.seen[n.ID] = true
			s.log.Info("node reconnected on the new node listener", "node_id", n.ID, "trial", t.ID)
		}
	}
	// The previous node listener is retiring: a poll on the new one means
	// the node moved.
	moved := false
	if r := s.rec.Retiring; r != nil && local != nil && s.opts.Nodes != nil && !s.retireSeen[n.ID] {
		if b := s.opts.Nodes.Bound(s.rec.RetireTo); b != nil && portOfAddr(b) == portOfAddr(local) {
			s.retireSeen[n.ID], moved = true, true
			s.log.Info("node moved to the new node listener", "node_id", n.ID, "previous", r.NodeListen)
		}
	}
	// Peer probe answers.
	for _, res := range hb.ListenProbeResults {
		if p := s.peer[res.ID]; p != nil && p.peer == n.ID && p.state == apiv1.ListenProbePending {
			p.state, p.message, p.at = apiv1.ListenProbeUnreachable, res.Message, now
			if res.OK {
				p.state = apiv1.ListenProbeReachable
			}
		}
	}
	if len(hb.ListenTrials) == 0 {
		if _, ok := s.nodeTrials[n.ID]; ok {
			delete(s.nodeTrials, n.ID)
			s.pruneLocked(n.ID, nil)
		}
		s.mu.Unlock()
		if moved {
			s.checkRetiring(ctx)
		}
		return
	}
	s.nodeTrials[n.ID] = slices.Clone(hb.ListenTrials)
	s.pruneLocked(n.ID, hb.ListenTrials)
	rhost, _, _ := net.SplitHostPort(remote)
	// Peers reach the node at its peer address's host when it has one.
	phost := rhost
	if h, _, err := net.SplitHostPort(hb.PeerAddress); err == nil && h != "" {
		phost = h
	}
	var probe []apiv1.NodeListenTrialReport
	var woken []string
	for _, r := range hb.ListenTrials {
		k := n.ID + "|" + r.Key + "|" + r.To
		if r.State != apiv1.NodeListenTrial || r.Key == apiv1.NodeKeyListenEdgeQUIC {
			continue
		}
		if _, done := s.probes[k]; !done {
			s.probes[k] = "probing"
			probe = append(probe, r)
		}
		// Peers are sampled once per trial, as soon as any can probe.
		if s.hasPeerProbesLocked(k) || len(peers) == 0 {
			continue
		}
		// Card PD3: only peers that can reach the node probe it, each at
		// the host it reaches the role at.
		sampled := 0
		for _, i := range mrand.Perm(len(peers)) {
			if sampled >= apiv1.ListenPeerSample {
				break
			}
			host, ok := s.probeHost(peers[i], n.ID, r.Key, phost)
			if !ok {
				continue
			}
			addr := probeAddr(r.To, host)
			if apiv1.ValidatePeerAddress(addr, false) != nil {
				continue
			}
			sampled++
			id := strings.Replace(newID(), "lt_", apiv1.PrefixListenProbe+"_", 1)
			s.peer[id] = &peerProbe{id: id, subject: k, target: n.ID, peer: peers[i], addr: addr,
				state: apiv1.ListenProbePending, issued: now}
			if !slices.Contains(woken, peers[i]) {
				woken = append(woken, peers[i])
			}
		}
	}
	s.mu.Unlock()
	if moved {
		s.checkRetiring(ctx)
	}
	if len(woken) > 0 {
		s.log.Info("asking other servers to probe a node listener trial", "node_id", n.ID, "peers", woken)
		if s.opts.WakeNodes != nil {
			s.opts.WakeNodes(woken)
		}
	}
	for _, r := range probe {
		// Card PD3: the controller probes at the address it reaches the
		// role at (explicit LAN address first), else the source host.
		host, _ := s.probeHost("", n.ID, r.Key, rhost)
		if host == "" {
			host = rhost
		}
		addr := probeAddr(r.To, host)
		k := n.ID + "|" + r.Key + "|" + r.To
		go func() {
			pctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			res := "reachable from the controller (" + addr + ")"
			if err := s.opts.Probe(pctx, addr); err != nil {
				res = "not reachable from the controller (" + addr + "): " + err.Error()
			}
			s.mu.Lock()
			s.probes[k] = res
			s.mu.Unlock()
		}()
	}
}

// probeAddr resolves a listen address with an unspecified host to the
// address the node connected from.
func probeAddr(listen, remoteHost string) string {
	h, p, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if ip := net.ParseIP(h); h == "" || (ip != nil && ip.IsUnspecified()) {
		h = remoteHost
	}
	return net.JoinHostPort(h, p)
}

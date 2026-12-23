// Package nodesettings is the node side of card ST3: "node.settings"
// applies the node settings the controller delivers
// (ClusterSnapshot.node_settings) without a restart, and for edges keeps
// the stored origin credentials their services use in memory, fetched
// over the control connection, and uploads file credentials an operator
// asked to import. It also builds the configuration-file report sent with
// heartbeats (file values are seeds the controller imports once).
package nodesettings

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/netip"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/logx"
)

// Snapshots is the applied cluster snapshot (control.Agent).
type Snapshots interface {
	Snapshot() (apiv1.ClusterSnapshot, bool)
	Changed() <-chan struct{}
}

// Credentials is the controller side of stored origin credentials
// (control.Agent).
type Credentials interface {
	FetchOriginCredentials(ctx context.Context, ids []string) (apiv1.OriginCredentialBundle, error)
	UploadOriginCredential(ctx context.Context, up apiv1.OriginCredentialUpload) error
}

// Proxy is the edge's proxy (publish.Proxy).
type Proxy interface {
	SetCacheMax(n int64) error
	SetAllow(allow []netip.Prefix, override bool) error
	SetStoredCredentials(ms []apiv1.OriginCredentialMaterial)
	FileCredential(name string) (apiv1.OriginKeys, error)
}

// Applier is the "node.settings" service. Every target is optional.
type Applier struct {
	Snapshots Snapshots
	Log       *slog.Logger
	// Logs switches log.level/log.format.
	Logs *logx.Switch
	// Shutdown holds shutdown_timeout_seconds in effect (0: the file's).
	Shutdown *atomic.Int64
	// PeerAddress sets agent.advertise (control.Agent.SetPeerAddress);
	// FilePeerAddress is the file's (restored when the key is unset). Once
	// running, change it with SetFilePeerAddress (a moved peer listener).
	PeerAddress     func(string)
	FilePeerAddress string
	// Edge targets.
	Proxy     Proxy
	HTTPSPort func(int)   // publish.Edge.SetPublicHTTPSPort
	Capacity  func(int64) // routing.EdgeServer.SetCapacity
	// URLKeys receives the signing keys of signed URLs (contract v47),
	// fetched from URLKeySource; nil: none are fetched.
	URLKeys      *URLKeys
	URLKeySource URLKeySource
	Credentials  Credentials
	// RetryEvery bounds credential fetch retries (default 15s).
	RetryEvery time.Duration
	// Listeners move node listeners (card ST5); nil: none.
	Listeners *Listeners

	mu       sync.Mutex
	held     map[string]uint64 // stored credential ID -> revision held
	uploaded map[string]bool   // upload names done for this boot
	applied  string            // last applied values hash
}

// Name implements lifecycle.Service.
func (a *Applier) Name() string { return "node.settings" }

// SetFilePeerAddress changes the peer address used while agent.advertise
// is unset (the peer listener moved, card ST5 / PD3 gap 2).
func (a *Applier) SetFilePeerAddress(addr string) {
	a.mu.Lock()
	a.FilePeerAddress = addr
	a.mu.Unlock()
}

func (a *Applier) log() *slog.Logger {
	if a.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return a.Log
}

// Run applies every snapshot change until ctx ends.
func (a *Applier) Run(ctx context.Context) error {
	retry := a.RetryEvery
	if retry <= 0 {
		retry = 15 * time.Second
	}
	for {
		ch := a.Snapshots.Changed()
		pending := a.Sync(ctx)
		var tick <-chan time.Time
		var t *time.Timer
		if pending {
			t = time.NewTimer(retry)
			tick = t.C
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ch:
		case <-tick:
		}
		if t != nil {
			t.Stop()
		}
	}
}

// Sync applies the current snapshot once; it reports whether something
// is still pending (credential fetch or upload to retry).
func (a *Applier) Sync(ctx context.Context) bool {
	snap, ok := a.Snapshots.Snapshot()
	var d *apiv1.NodeSettingsDelivery
	approved := ok && snap.Node.Membership == apiv1.MembershipApproved
	if approved && snap.NodeSettings != nil && snap.NodeSettings.Validate() == nil {
		d = snap.NodeSettings
	}
	a.apply(d)
	// Card ST5: listener addresses move as trials (only with an approved
	// snapshot: never back to the file's while the controller is unknown).
	if a.Listeners != nil && approved {
		a.Listeners.Apply(ctx, d)
	}
	if !approved {
		a.syncCredentials(ctx, nil)
		a.syncURLKeys(ctx, nil)
		return false
	}
	pending := a.syncURLKeys(ctx, snap.URLKeys)
	pending = a.syncCredentials(ctx, snap.OriginCredentials) || pending
	pending = a.uploads(ctx, snap.CredentialUploads) || pending
	return pending
}

// apply makes d's values effective (nil: every key back to the file).
func (a *Applier) apply(d *apiv1.NodeSettingsDelivery) {
	h := d.Hash()
	if h == "" {
		h = "-" // nothing delivered: the file's values
	}
	a.mu.Lock()
	same := a.applied == h
	a.mu.Unlock()
	if same {
		return
	}
	if a.Logs != nil {
		lv, _ := d.String(apiv1.NodeKeyLogLevel)
		f, _ := d.String(apiv1.NodeKeyLogFormat)
		a.Logs.Set(lv, f)
	}
	if a.Shutdown != nil {
		n, _ := d.Int(apiv1.NodeKeyShutdownTimeout)
		a.Shutdown.Store(n)
	}
	if a.PeerAddress != nil {
		if s, ok := d.String(apiv1.NodeKeyAdvertise); ok && s != "" {
			a.PeerAddress(s)
		} else {
			a.mu.Lock()
			fp := a.FilePeerAddress
			a.mu.Unlock()
			a.PeerAddress(fp)
		}
	}
	if a.Proxy != nil {
		n, _ := d.Int(apiv1.NodeKeyCacheMax)
		if err := a.Proxy.SetCacheMax(n); err != nil {
			a.log().Warn("proxy cache size not applied", "err", err)
		}
		nets, ok := d.Strings(apiv1.NodeKeyOriginNetworks)
		allow, err := apiv1.ParseOriginNetworks(nets)
		if err != nil {
			ok = false
		}
		if err := a.Proxy.SetAllow(allow, ok); err != nil {
			a.log().Warn("origin networks not applied", "err", err)
		}
	}
	if a.HTTPSPort != nil {
		n, _ := d.Int(apiv1.NodeKeyHTTPSPort)
		a.HTTPSPort(int(n))
	}
	if a.Capacity != nil {
		n, _ := d.Int(apiv1.NodeKeyCapacity)
		a.Capacity(n)
	}
	a.mu.Lock()
	if h == "" {
		h = "-"
	}
	a.applied = h
	a.mu.Unlock()
	keys := []string{}
	if d != nil {
		for k := range d.Values {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	a.log().Info("node settings applied", "keys", keys)
}

// syncCredentials fetches stored origin credentials the snapshot
// references that are not held at their revision, and drops the rest.
func (a *Applier) syncCredentials(ctx context.Context, refs []apiv1.NodeOriginCredential) bool {
	if a.Proxy == nil {
		return false
	}
	want := map[string]uint64{}
	for _, r := range refs {
		want[r.ID] = r.Revision
	}
	a.mu.Lock()
	same := len(want) == len(a.held)
	for id, rev := range want {
		same = same && a.held[id] == rev
	}
	a.mu.Unlock()
	if same {
		return false
	}
	if len(want) == 0 {
		a.Proxy.SetStoredCredentials(nil)
		a.mu.Lock()
		a.held = nil
		a.mu.Unlock()
		a.log().Info("stored origin credentials released")
		return false
	}
	if a.Credentials == nil {
		return false
	}
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	b, err := a.Credentials.FetchOriginCredentials(ctx, ids)
	if err != nil {
		a.log().Warn("stored origin credentials not fetched; retrying", "err", err)
		return true
	}
	held := map[string]uint64{}
	var ms []apiv1.OriginCredentialMaterial
	for _, m := range b.Credentials {
		if rev, ok := want[m.ID]; ok && m.OriginKeys.Valid() {
			ms = append(ms, m)
			held[m.ID] = max(rev, m.Revision)
		}
	}
	a.Proxy.SetStoredCredentials(ms)
	a.mu.Lock()
	a.held = held
	a.mu.Unlock()
	a.log().Info("stored origin credentials held in memory", "count", len(ms), "missing", len(b.Missing))
	return len(held) < len(want)
}

// uploads sends file credentials the snapshot asks for, once per boot.
func (a *Applier) uploads(ctx context.Context, names []string) bool {
	if a.Proxy == nil || a.Credentials == nil {
		return false
	}
	pending := false
	for _, n := range names {
		a.mu.Lock()
		done := a.uploaded[n]
		a.mu.Unlock()
		if done {
			continue
		}
		k, err := a.Proxy.FileCredential(n)
		if err != nil {
			a.log().Warn("origin credential import: cannot read file credential", "name", n, "err", err)
			continue
		}
		if err := a.Credentials.UploadOriginCredential(ctx, apiv1.OriginCredentialUpload{Name: n, OriginKeys: k}); err != nil {
			a.log().Warn("origin credential import: upload failed", "name", n, "err", err)
			pending = true
			continue
		}
		a.mu.Lock()
		if a.uploaded == nil {
			a.uploaded = map[string]bool{}
		}
		a.uploaded[n] = true
		a.mu.Unlock()
		a.log().Info("origin credential uploaded for import", "name", n)
	}
	return pending
}

// Report builds the configuration-file report (card ST3) of cfg: the node
// keys the file sets (catalog keys), legacy agent.roots, local
// certificate files and origin credential names. certNames lists the DNS
// names local certificate files cover (nil: unknown).
func Report(cfg *config.Config, certNames func() []string) *apiv1.NodeConfigReport {
	r := &apiv1.NodeConfigReport{FileSettings: map[string]json.RawMessage{}}
	put := func(k string, v any) {
		if b, err := json.Marshal(v); err == nil {
			r.FileSettings[k] = b
		}
	}
	if cfg.Log.Level != "" && cfg.Log.Level != config.DefaultLogLevel {
		put(apiv1.NodeKeyLogLevel, cfg.Log.Level)
	}
	if cfg.Log.Format != "" && cfg.Log.Format != config.DefaultLogFormat {
		put(apiv1.NodeKeyLogFormat, cfg.Log.Format)
	}
	if t := time.Duration(cfg.ShutdownTimeout); t > 0 && t != config.DefaultShutdownTimeout {
		put(apiv1.NodeKeyShutdownTimeout, int64(t/time.Second))
	}
	if ag := cfg.Agent; ag != nil && ag.Advertise != "" && (cfg.Has(apiv1.RoleAgent) || cfg.Has(apiv1.RoleLookup)) {
		put(apiv1.NodeKeyAdvertise, ag.Advertise) // card PD3 gap: lookup-only peer listener too
	}
	if ag := cfg.Agent; ag != nil && cfg.Has(apiv1.RoleAgent) {
		if d := time.Duration(ag.ScanInterval); d > 0 && d != config.DefaultScanInterval {
			put(apiv1.NodeKeyScanIntervalMins, apiv1.FileScanMinutes(d))
		}
		if t := ag.Transfer; t != nil {
			if t.Concurrency > 0 {
				put(apiv1.NodeKeyConcurrency, t.Concurrency)
			}
			if t.MinFreeBytes > 0 {
				put(apiv1.NodeKeyMinFree, t.MinFreeBytes)
			}
		}
		for _, root := range ag.Roots {
			if len(r.Roots) < 64 {
				r.Roots = append(r.Roots, apiv1.LegacyRoot{ShareID: root.ShareID, Path: root.Path})
			}
		}
	}
	// Card ST5: listener addresses are seeds too.
	for key, v := range FileListeners(cfg) {
		put(key, v)
	}
	certFiles := 0
	if e := cfg.Edge; e != nil && cfg.Has(apiv1.RoleEdge) {
		if e.CapacityBytesPerSecond > 0 {
			put(apiv1.NodeKeyCapacity, e.CapacityBytesPerSecond)
		}
		if e.CacheMaxBytes > 0 {
			put(apiv1.NodeKeyCacheMax, e.CacheMaxBytes)
		}
		if e.PublicHTTPSPort > 0 {
			put(apiv1.NodeKeyHTTPSPort, e.PublicHTTPSPort)
		}
		if len(e.AllowOriginNetworks) > 0 {
			put(apiv1.NodeKeyOriginNetworks, e.AllowOriginNetworks)
		}
		certFiles += len(e.Certificates)
		for _, c := range e.OriginCredentials {
			if !slices.Contains(r.OriginCredentialNames, c.Name) && len(r.OriginCredentialNames) < 64 {
				r.OriginCredentialNames = append(r.OriginCredentialNames, c.Name)
			}
		}
		sort.Strings(r.OriginCredentialNames)
	}
	if l := cfg.Lookup; l != nil && cfg.Has(apiv1.RoleLookup) {
		certFiles += len(l.Certificates)
	}
	r.CertificateFiles = certFiles
	if certFiles > 0 && certNames != nil {
		names := certNames()
		sort.Strings(names)
		if len(names) > 32 {
			names = names[:32]
		}
		r.CertificateNames = names
	}
	// Drop values the catalog refuses (the file was validated with wider
	// bounds) so the report stays valid.
	for k, v := range r.FileSettings {
		if _, typed := map[string]bool{apiv1.NodeKeyScanIntervalMins: true}[k]; typed {
			continue
		}
		if _, err := apiv1.CheckNodeValue(k, v); err != nil {
			delete(r.FileSettings, k)
		}
	}
	return r
}

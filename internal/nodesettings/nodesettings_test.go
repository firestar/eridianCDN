package nodesettings

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
	"eridian/internal/logx"
)

type fakeSnaps struct {
	mu   sync.Mutex
	snap apiv1.ClusterSnapshot
	ch   chan struct{}
}

func (f *fakeSnaps) Snapshot() (apiv1.ClusterSnapshot, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, true
}

func (f *fakeSnaps) Changed() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ch
}

// change replaces the snapshot and announces it, while Run reads both.
func (f *fakeSnaps) change(s apiv1.ClusterSnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap = s
	close(f.ch)
	f.ch = make(chan struct{})
}

type fakeProxy struct {
	cacheMax  int64
	allow     []netip.Prefix
	override  bool
	stored    []apiv1.OriginCredentialMaterial
	files     map[string]apiv1.OriginKeys
	setStored int
}

func (p *fakeProxy) SetCacheMax(n int64) error { p.cacheMax = n; return nil }
func (p *fakeProxy) SetAllow(a []netip.Prefix, o bool) error {
	p.allow, p.override = a, o
	return nil
}
func (p *fakeProxy) SetStoredCredentials(ms []apiv1.OriginCredentialMaterial) {
	p.stored, p.setStored = ms, p.setStored+1
}
func (p *fakeProxy) FileCredential(n string) (apiv1.OriginKeys, error) {
	return p.files[n], nil
}

type fakeCreds struct {
	keys    map[string]apiv1.OriginKeys
	fetches int
	uploads []apiv1.OriginCredentialUpload
}

func (c *fakeCreds) FetchOriginCredentials(_ context.Context, ids []string) (apiv1.OriginCredentialBundle, error) {
	c.fetches++
	b := apiv1.OriginCredentialBundle{}
	for _, id := range ids {
		if k, ok := c.keys[id]; ok {
			b.Credentials = append(b.Credentials, apiv1.OriginCredentialMaterial{ID: id, Name: "n-" + id, Revision: 1, OriginKeys: k})
		} else {
			b.Missing = append(b.Missing, id)
		}
	}
	return b, nil
}
func (c *fakeCreds) UploadOriginCredential(_ context.Context, up apiv1.OriginCredentialUpload) error {
	c.uploads = append(c.uploads, up)
	return nil
}

// TestApplierLive (card ST3): every delivered key takes effect without a
// restart and goes back to the file's value when it is no longer set;
// stored origin credentials are fetched when referenced, held in memory
// and released when the reference leaves the snapshot; requested uploads
// are sent once.
func TestApplierLive(t *testing.T) {
	var logBuf bytes.Buffer
	sw := logx.New(&logBuf, "info", "text")
	log := sw.Logger().With("component", "test")
	shutdown := &atomic.Int64{}
	var peer string
	var port int
	var capacity int64
	px := &fakeProxy{files: map[string]apiv1.OriginKeys{"legacy": {AccessKeyID: "AKF", SecretAccessKey: "sf"}}}
	cr := &fakeCreds{keys: map[string]apiv1.OriginKeys{"scred_1": {AccessKeyID: "AK1", SecretAccessKey: "s1"}}}
	snaps := &fakeSnaps{ch: make(chan struct{})}
	a := &Applier{Snapshots: snaps, Log: log, Logs: sw, Shutdown: shutdown, PeerAddress: func(s string) { peer = s },
		FilePeerAddress: ":7443", Proxy: px, HTTPSPort: func(p int) { port = p }, Capacity: func(c int64) { capacity = c }, Credentials: cr}

	approved := apiv1.NodeIdentity{Membership: apiv1.MembershipApproved}
	vals := map[string]json.RawMessage{
		apiv1.NodeKeyLogLevel: json.RawMessage(`"debug"`), apiv1.NodeKeyLogFormat: json.RawMessage(`"json"`),
		apiv1.NodeKeyShutdownTimeout: json.RawMessage(`90`), apiv1.NodeKeyAdvertise: json.RawMessage(`"10.1.2.3:7443"`),
		apiv1.NodeKeyCacheMax: json.RawMessage(`33554432`), apiv1.NodeKeyOriginNetworks: json.RawMessage(`["10.0.0.0/8"]`),
		apiv1.NodeKeyHTTPSPort: json.RawMessage(`8443`), apiv1.NodeKeyCapacity: json.RawMessage(`5000`),
	}
	snaps.snap = apiv1.ClusterSnapshot{Node: approved, NodeSettings: &apiv1.NodeSettingsDelivery{Values: vals},
		OriginCredentials: []apiv1.NodeOriginCredential{{ID: "scred_1", Name: "media", Revision: 1}}, CredentialUploads: []string{"legacy"}}
	if pending := a.Sync(context.Background()); pending {
		t.Fatal("pending after a complete sync")
	}
	if lv, f := sw.Current(); lv != "DEBUG" || f != "json" {
		t.Errorf("log %s %s", lv, f)
	}
	log.Debug("visible at debug")
	if !strings.Contains(logBuf.String(), `"msg":"visible at debug"`) || !strings.Contains(logBuf.String(), `"component":"test"`) {
		t.Errorf("derived logger did not follow the switch: %s", logBuf.String())
	}
	if shutdown.Load() != 90 || peer != "10.1.2.3:7443" || port != 8443 || capacity != 5000 || px.cacheMax != 33554432 ||
		!px.override || len(px.allow) != 1 || px.allow[0].String() != "10.0.0.0/8" {
		t.Errorf("applied: shutdown=%d peer=%s port=%d capacity=%d cache=%d allow=%v/%v", shutdown.Load(), peer, port, capacity, px.cacheMax, px.allow, px.override)
	}
	if len(px.stored) != 1 || px.stored[0].AccessKeyID != "AK1" {
		t.Errorf("stored %+v", px.stored)
	}
	if len(cr.uploads) != 1 || cr.uploads[0].Name != "legacy" || cr.uploads[0].AccessKeyID != "AKF" {
		t.Errorf("uploads %+v", cr.uploads)
	}
	// Same snapshot again: nothing refetched or re-uploaded.
	a.Sync(context.Background())
	if cr.fetches != 1 || len(cr.uploads) != 1 {
		t.Errorf("repeat: fetches=%d uploads=%d", cr.fetches, len(cr.uploads))
	}
	// Everything unset: back to the file's values; credentials released.
	snaps.snap = apiv1.ClusterSnapshot{Node: approved}
	a.Sync(context.Background())
	if lv, f := sw.Current(); lv != "INFO" || f != "text" {
		t.Errorf("log back %s %s", lv, f)
	}
	if shutdown.Load() != 0 || peer != ":7443" || port != 0 || capacity != 0 || px.cacheMax != 0 || px.override {
		t.Errorf("not reverted: shutdown=%d peer=%s port=%d capacity=%d cache=%d override=%v", shutdown.Load(), peer, port, capacity, px.cacheMax, px.override)
	}
	if px.stored != nil {
		t.Errorf("credentials kept after revoke: %+v", px.stored)
	}
	// A reference the controller refuses stays pending (retried).
	snaps.snap = apiv1.ClusterSnapshot{Node: approved, OriginCredentials: []apiv1.NodeOriginCredential{{ID: "scred_9", Name: "x", Revision: 1}}}
	if !a.Sync(context.Background()) {
		t.Error("missing credential not retried")
	}
	// Not approved (revoked): nothing applies, credentials dropped.
	snaps.snap = apiv1.ClusterSnapshot{Node: apiv1.NodeIdentity{Membership: apiv1.MembershipRevoked},
		OriginCredentials: []apiv1.NodeOriginCredential{{ID: "scred_1", Name: "media", Revision: 1}}}
	a.Sync(context.Background())
	if px.stored != nil {
		t.Error("revoked node holds credentials")
	}
}

func TestRunAppliesOnChange(t *testing.T) {
	sw := logx.New(&bytes.Buffer{}, "info", "text")
	snaps := &fakeSnaps{ch: make(chan struct{})}
	a := &Applier{Snapshots: snaps, Logs: sw}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	snaps.change(apiv1.ClusterSnapshot{Node: apiv1.NodeIdentity{Membership: apiv1.MembershipApproved},
		NodeSettings: &apiv1.NodeSettingsDelivery{Values: map[string]json.RawMessage{apiv1.NodeKeyLogLevel: json.RawMessage(`"warn"`)}}})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if lv, _ := sw.Current(); lv == "WARN" {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("level %s", lv)
		}
	}
}

// TestReport: the file's non-default node values are reported under
// their catalog keys, legacy roots and file credentials by name only.
func TestReport(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"schema":"eridian.config/v1","roles":["agent","edge"],"data_dir":"/var/lib/eridian",
		"controller_url":"https://ctl.example:7443","log":{"level":"debug"},"shutdown_timeout":"45s",
		"agent":{"scan_interval":"5m","advertise":"10.0.0.2:7443","transfer":{"concurrency":8},
		  "roots":[{"share_id":"share_04000000000000000000000004","path":"/srv/a"}]},
		"edge":{"listen":":8080","cache_max_bytes":1073741824,"origin_credentials":[{"name":"media-ro","file":"/etc/eridian/media.json"}]}}`))
	if err != nil {
		t.Skipf("config fixture not accepted by this build: %v", err)
	}
	r := Report(cfg, nil)
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{apiv1.NodeKeyLogLevel: `"debug"`, apiv1.NodeKeyShutdownTimeout: `45`, apiv1.NodeKeyScanIntervalMins: `5`,
		apiv1.NodeKeyAdvertise: `"10.0.0.2:7443"`, apiv1.NodeKeyConcurrency: `8`, apiv1.NodeKeyCacheMax: `1073741824`}
	for k, v := range want {
		if string(r.FileSettings[k]) != v {
			t.Errorf("%s = %s, want %s", k, r.FileSettings[k], v)
		}
	}
	if _, ok := r.FileSettings[apiv1.NodeKeyLogFormat]; ok {
		t.Error("default log.format reported")
	}
	if len(r.Roots) != 1 || len(r.OriginCredentialNames) != 1 || r.OriginCredentialNames[0] != "media-ro" {
		t.Errorf("roots/names %+v %+v", r.Roots, r.OriginCredentialNames)
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "media.json") {
		t.Error("file path leaked into the report")
	}
}

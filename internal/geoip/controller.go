package geoip

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

// systemActor attributes database records to the controller itself.
var systemActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "geoip"}

// Controller defaults.
const (
	DefaultRefresh  = 7 * 24 * time.Hour
	defaultTick     = time.Minute
	retryAfterError = time.Hour
	downloadTimeout = 30 * time.Minute
)

// ControllerOptions configure the controller's database service.
type ControllerOptions struct {
	// Dir holds the database files (<data_dir>/controller/geoip).
	Dir string
	// Enabled, URLTemplate and Refresh read the live cluster settings
	// geoip.enabled, geoip.url_template and geoip.refresh_interval; nil:
	// on, DB-IP City Lite, weekly.
	Enabled     func() bool
	URLTemplate func() string
	Refresh     func() time.Duration
	// HTTPClient downloads (nil: a client honoring HTTPS_PROXY and
	// friends, like the controller's other downloads).
	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
	// Tick is how often the need for a refresh is checked (default 1m).
	Tick time.Duration
	// Alerts receives geoip_missing and geoip_stale (ops.Service; nil:
	// none).
	Alerts Alerts
}

// Alerts is the ops inbox (ops.Service).
type Alerts interface {
	RaiseAlert(ctx context.Context, a apiv1.Alert) error
	ResolveAlert(ctx context.Context, key, reason string) error
}

// Controller downloads and refreshes the IP geolocation database of
// global zones and country rules (service "controller.geoip", contracts v44
// and v47). It works only while geoip.enabled is on and something needs the
// database: a global zone, or a service or draft with country rules. A new
// file is gunzipped, hashed, opened and checked before it replaces the
// current one, so a failed or bad download keeps the last good copy. The
// record (resource geoip/current) names the file; control.Service
// delivers its digest to the nodes that need it, which fetch it from
// the node listener (control.Service nodeGeoIPRoutes, Options.GeoIPFile =
// File).
type Controller struct {
	src  auth.StoreSource
	opts ControllerOptions
	log  *slog.Logger
	kick chan struct{}

	mu      sync.Mutex
	running bool
	force   atomic.Bool // a refresh was requested (RequestRefresh)
	// alerted is the alert kind last raised ("": none) and alertKnown
	// whether it was evaluated since start (guarded by mu).
	alerted    string
	alertKnown bool

	countries countries // see controller_country.go
}

// NewController returns the service over src.
func NewController(src auth.StoreSource, opts ControllerOptions) *Controller {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Tick <= 0 {
		opts.Tick = defaultTick
	}
	return &Controller{src: src, opts: opts, log: opts.Logger, kick: make(chan struct{}, 1)}
}

// SetAlerts sets the ops inbox (before Run; it is built after this
// service).
func (c *Controller) SetAlerts(a Alerts) { c.opts.Alerts = a }

// FromSettings reads geoip.enabled, geoip.url_template and
// geoip.refresh_interval live through value (clustersettings.Service.Value).
func (o *ControllerOptions) FromSettings(value func(key string) (json.RawMessage, string)) {
	o.Enabled = func() bool {
		raw, _ := value("geoip.enabled")
		var on bool
		if json.Unmarshal(raw, &on) != nil {
			return true
		}
		return on
	}
	o.URLTemplate = func() string {
		raw, _ := value("geoip.url_template")
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	o.Refresh = func() time.Duration {
		raw, _ := value("geoip.refresh_interval")
		d, _ := apiv1.ParseSettingDuration(raw)
		return d
	}
}

// Name implements lifecycle.Service.
func (c *Controller) Name() string { return "controller.geoip" }

func (c *Controller) now() time.Time {
	if c.opts.Now != nil {
		return c.opts.Now()
	}
	return time.Now()
}

func (c *Controller) enabled() bool { return c.opts.Enabled == nil || c.opts.Enabled() }

func (c *Controller) template() string {
	if c.opts.URLTemplate != nil {
		if t := strings.TrimSpace(c.opts.URLTemplate()); t != "" {
			return t
		}
	}
	return apiv1.DefaultGeoIPURLTemplate
}

func (c *Controller) refreshEvery() time.Duration {
	if c.opts.Refresh != nil {
		if d := c.opts.Refresh(); d > 0 {
			return d
		}
	}
	return DefaultRefresh
}

func (c *Controller) client() *http.Client {
	if c.opts.HTTPClient != nil {
		return c.opts.HTTPClient
	}
	return &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
}

func (c *Controller) store() (*store.Store, error) {
	select {
	case <-c.src.Ready():
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	st := c.src.Store()
	if st == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, nil
}

// File is the path of database sum when the controller holds it ("" when
// not): control.Options.GeoIPFile.
func (c *Controller) File(sum string) string {
	if !apiv1.ValidSHA256Hex(sum) || c.opts.Dir == "" {
		return ""
	}
	p := filepath.Join(c.opts.Dir, sum+".mmdb")
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// Kick asks Run to check now (a new global zone or draft, a settings change, a
// refresh request).
func (c *Controller) Kick() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// Run refreshes the database when needed until ctx ends.
func (c *Controller) Run(ctx context.Context) error {
	select {
	case <-c.src.Ready():
	case <-ctx.Done():
		return nil
	}
	t := time.NewTicker(c.opts.Tick)
	defer t.Stop()
	for {
		if err := c.step(ctx, c.force.Swap(false)); err != nil && ctx.Err() == nil {
			c.log.Warn("IP geolocation database refresh failed; keeping the last good copy", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-c.kick:
		}
	}
}

// RequestRefresh asks Run to download now, even before the refresh
// interval is over (POST /api/v1/geoip/refresh).
func (c *Controller) RequestRefresh() {
	c.force.Store(true)
	c.Kick()
}

// uses says what needs the database.
type uses struct{ zones, countries bool }

func (u uses) any() bool { return u.zones || u.countries }

// find reports whether some resource of kind matches.
func find(r *store.ReadTx, kind apiv1.ResourceKind, match func(data []byte) bool) (bool, error) {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return false, err
		}
		for _, res := range page {
			if match(res.Data) {
				return true, nil
			}
		}
		if len(page) < 1000 {
			return false, nil
		}
		after = page[len(page)-1].ID
	}
}

// state reads the record and what needs the database.
func (c *Controller) state(ctx context.Context) (apiv1.GeoIPRecord, uses, error) {
	var rec apiv1.GeoIPRecord
	var needed uses
	st, err := c.store()
	if err != nil {
		return rec, needed, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID)
		switch {
		case err == nil:
			_ = json.Unmarshal(res.Data, &rec)
		case apiv1.CodeOf(err) != apiv1.CodeNotFound:
			return err
		}
		if needed.zones, err = find(r, apiv1.ResourceZone, func(b []byte) bool {
			var z apiv1.ZoneRoute
			return json.Unmarshal(b, &z) == nil && z.Global()
		}); err != nil {
			return err
		}
		type rules struct {
			Access *apiv1.AccessRules `json:"access"`
		}
		if needed.countries, err = find(r, apiv1.ResourceService, func(b []byte) bool {
			var sv rules
			return json.Unmarshal(b, &sv) == nil && sv.Access.Countries()
		}); err != nil || needed.countries {
			return err
		}
		// Drafts, too: servers load the database before the publication.
		needed.countries, err = find(r, apiv1.ResourceServiceDraft, func(b []byte) bool {
			var d struct {
				Spec rules `json:"spec"`
			}
			return json.Unmarshal(b, &d) == nil && d.Spec.Access.Countries()
		})
		return err
	})
	return rec, needed, err
}

// due reports whether rec needs a refresh now.
func (c *Controller) due(rec apiv1.GeoIPRecord) bool {
	if rec.SHA256 == "" || c.File(rec.SHA256) == "" {
		if rec.CheckedAt != nil && rec.Error != "" && c.now().Sub(*rec.CheckedAt) < retryAfterError {
			return false
		}
		return true
	}
	if rec.CheckedAt == nil {
		return true
	}
	wait := c.refreshEvery()
	if rec.Error != "" {
		wait = min(wait, retryAfterError)
	}
	return c.now().Sub(*rec.CheckedAt) >= wait
}

func (c *Controller) step(ctx context.Context, force bool) error {
	rec, needed, err := c.state(ctx)
	if err != nil {
		return err
	}
	if c.enabled() && needed.any() && (force || c.due(rec)) {
		err = c.Refresh(ctx)
		if r2, n2, serr := c.state(ctx); serr == nil {
			rec, needed = r2, n2
		}
	}
	c.alert(ctx, c.status(rec, needed), needed)
	return err
}

// alert raises geoip_missing or geoip_stale while the database is needed
// and missing or older than 60 days, and resolves them otherwise. Only
// changes reach the ops inbox.
func (c *Controller) alert(ctx context.Context, s apiv1.GeoIPStatus, needed uses) {
	if c.opts.Alerts == nil {
		return
	}
	want := ""
	msg := ""
	switch s.State {
	case apiv1.GeoIPMissing:
		want = apiv1.AlertGeoIPMissing
		if needed.zones {
			msg = "Global zones have no IP geolocation database: lookups route every client from their own site."
		}
		if needed.countries {
			msg = strings.TrimSpace(msg + " Services with country rules have no IP geolocation database: servers that hold no older copy refuse their requests (503).")
		}
		if s.Error != "" {
			msg += " Last download error: " + s.Error
		}
	case apiv1.GeoIPStale:
		want, msg = apiv1.AlertGeoIPStale, fmt.Sprintf("The IP geolocation database is %d days old (refreshes failing?).", s.AgeDays)
		if s.Error != "" {
			msg += " Last error: " + s.Error
		}
	}
	c.mu.Lock()
	same := c.alertKnown && c.alerted == want
	c.mu.Unlock()
	if same {
		return
	}
	var errs []error
	for _, kind := range []string{apiv1.AlertGeoIPMissing, apiv1.AlertGeoIPStale} {
		if kind == want {
			errs = append(errs, c.opts.Alerts.RaiseAlert(ctx, apiv1.Alert{Key: kind, Source: apiv1.AlertSourceGeoIP,
				Condition: apiv1.AutomationCondition(kind), Severity: apiv1.AlertWarning,
				Subject: apiv1.Subject{Kind: apiv1.ResourceGeoIP, ID: apiv1.GeoIPRecordID}, Message: msg}))
		} else {
			errs = append(errs, c.opts.Alerts.ResolveAlert(ctx, kind, "IP geolocation database current"))
		}
	}
	if err := errors.Join(errs...); err != nil {
		c.log.Warn("geolocation alert not recorded", "err", err)
		return
	}
	c.mu.Lock()
	c.alerted, c.alertKnown = want, true
	c.mu.Unlock()
}

// Refresh downloads the database now (the current month's file, else the
// previous month's) and records the outcome.
func (c *Controller) Refresh(ctx context.Context) error {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return nil
	}
	c.running = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = false
		c.mu.Unlock()
	}()
	rec, _, err := c.state(ctx)
	if err != nil {
		return err
	}
	now := c.now().UTC()
	nowT := now.Truncate(time.Second)
	rec.CheckedAt = &nowT
	next, err := c.fetch(ctx, now)
	if err != nil {
		rec.Error = err.Error()
		if werr := c.write(ctx, rec, "IP geolocation database refresh failed: "+rec.Error); werr != nil {
			return werr
		}
		return err
	}
	rec.Error = ""
	summary := "IP geolocation database checked: unchanged"
	if next.SHA256 != rec.SHA256 {
		prev := rec.SHA256
		next.CheckedAt, next.DownloadedAt = &nowT, &nowT
		rec = next
		summary = "IP geolocation database " + rec.Version + " downloaded"
		c.cleanup(rec.SHA256, prev)
		c.log.Info("IP geolocation database downloaded", "version", rec.Version, "bytes", rec.Size, "sha256", rec.SHA256)
	}
	return c.write(ctx, rec, summary)
}

// fetch downloads and verifies the newest available file.
func (c *Controller) fetch(ctx context.Context, now time.Time) (apiv1.GeoIPRecord, error) {
	if c.opts.Dir == "" {
		return apiv1.GeoIPRecord{}, errors.New("no data directory for the geolocation database")
	}
	if err := os.MkdirAll(c.opts.Dir, 0o700); err != nil {
		return apiv1.GeoIPRecord{}, err
	}
	tpl := c.template()
	var lastErr error
	tried := map[string]bool{}
	for _, t := range []time.Time{now, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)} {
		u := apiv1.GeoIPURL(tpl, t)
		if tried[u] {
			continue
		}
		tried[u] = true
		rec, err := c.download(ctx, u)
		if err == nil {
			if strings.Contains(tpl, "{year}") {
				rec.Version = t.UTC().Format("2006-01")
			}
			return rec, nil
		}
		lastErr = err
		if !errors.Is(err, errNotPublished) {
			break
		}
	}
	return apiv1.GeoIPRecord{}, lastErr
}

var errNotPublished = errors.New("not published")

// download gets u into a temporary file (gunzipping .gz or gzip
// content), checks it opens as a City database and renames it to
// <sha256>.mmdb.
func (c *Controller) download(ctx context.Context, u string) (apiv1.GeoIPRecord, error) {
	var rec apiv1.GeoIPRecord
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://127.0.0.1") && !strings.HasPrefix(u, "http://localhost") {
		return rec, fmt.Errorf("%s: the database URL must use https", u)
	}
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return rec, err
	}
	req.Header.Set("User-Agent", "Eridian geoip")
	res, err := c.client().Do(req)
	if err != nil {
		return rec, fmt.Errorf("%s is unreachable from the controller: %w", u, err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return rec, fmt.Errorf("%s: %w yet (HTTP 404)", u, errNotPublished)
	case res.StatusCode != http.StatusOK:
		return rec, fmt.Errorf("%s answered HTTP %d", u, res.StatusCode)
	}
	tmp, err := os.CreateTemp(c.opts.Dir, "download-*.tmp")
	if err != nil {
		return rec, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after the rename
	var body io.Reader = res.Body
	peek := make([]byte, 2)
	n, _ := io.ReadFull(res.Body, peek)
	body = io.MultiReader(bytes.NewReader(peek[:n]), res.Body)
	if n == 2 && peek[0] == 0x1f && peek[1] == 0x8b {
		zr, err := gzip.NewReader(body)
		if err != nil {
			tmp.Close()
			return rec, fmt.Errorf("%s: not a gzip file: %w", u, err)
		}
		defer zr.Close()
		body = zr
	}
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, apiv1.MaxGeoIPBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return rec, fmt.Errorf("%s: download: %w", u, err)
	}
	if size > apiv1.MaxGeoIPBytes {
		return rec, fmt.Errorf("%s: larger than %d bytes", u, apiv1.MaxGeoIPBytes)
	}
	db, err := Open(tmpName)
	if err != nil {
		return rec, fmt.Errorf("%s: %w", u, err)
	}
	meta := db.Metadata()
	_ = db.Close()
	if !strings.Contains(strings.ToLower(meta.DatabaseType), "city") {
		return rec, fmt.Errorf("%s: database type %q is not a City database", u, meta.DatabaseType)
	}
	rec.SHA256, rec.Size, rec.SourceURL = hex.EncodeToString(h.Sum(nil)), size, u
	if b := meta.BuiltAt(); !b.IsZero() {
		rec.BuiltAt = &b
		rec.Version = b.Format("2006-01-02")
	}
	if err := os.Rename(tmpName, filepath.Join(c.opts.Dir, rec.SHA256+".mmdb")); err != nil {
		return rec, err
	}
	return rec, nil
}

// cleanup keeps the new file and the previous one (lookups move over
// with their next snapshot) and removes the rest.
func (c *Controller) cleanup(keep ...string) {
	entries, err := os.ReadDir(c.opts.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		sum, ok := strings.CutSuffix(name, ".mmdb")
		if !ok {
			if strings.HasSuffix(name, ".tmp") {
				_ = os.Remove(filepath.Join(c.opts.Dir, name))
			}
			continue
		}
		hold := false
		for _, k := range keep {
			hold = hold || (k != "" && k == sum)
		}
		if !hold {
			_ = os.Remove(filepath.Join(c.opts.Dir, name))
		}
	}
}

func (c *Controller) write(ctx context.Context, rec apiv1.GeoIPRecord, summary string) error {
	st, err := c.store()
	if err != nil {
		return err
	}
	data, _ := json.Marshal(rec)
	return st.Update(ctx, func(tx *store.Tx) error {
		ch := store.Change{Actor: systemActor, Summary: summary}
		cur, err := tx.Get(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID)
		switch {
		case err == nil:
			if bytes.Equal(cur.Data, data) {
				return nil
			}
			_, err = tx.Update(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID, cur.Revision, data, ch)
			return err
		case apiv1.CodeOf(err) == apiv1.CodeNotFound:
			_, err = tx.Recreate(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID, data, ch)
			return err
		}
		return err
	})
}

// Status is GET /api/v1/geoip.
func (c *Controller) Status(ctx context.Context) (apiv1.GeoIPStatus, error) {
	rec, needed, err := c.state(ctx)
	if err != nil {
		return apiv1.GeoIPStatus{}, err
	}
	return c.status(rec, needed), nil
}

func (c *Controller) status(rec apiv1.GeoIPRecord, needed uses) apiv1.GeoIPStatus {
	s := apiv1.GeoIPStatus{Schema: apiv1.SchemaGeoIPStatus, Enabled: c.enabled(), Needed: needed.any(), GeoIPRecord: rec,
		Attribution: apiv1.GeoIPAttribution}
	age := time.Duration(0)
	switch {
	case rec.BuiltAt != nil:
		age = c.now().Sub(*rec.BuiltAt)
	case rec.DownloadedAt != nil:
		age = c.now().Sub(*rec.DownloadedAt)
	}
	if rec.SHA256 != "" {
		s.AgeDays = int(age / (24 * time.Hour))
	}
	switch {
	case !s.Enabled:
		s.State = apiv1.GeoIPDisabled
	case !needed.any():
		s.State = apiv1.GeoIPNotNeeded
	case rec.SHA256 == "" || c.File(rec.SHA256) == "":
		s.State = apiv1.GeoIPMissing
	case age > apiv1.GeoIPStaleAfter:
		s.State = apiv1.GeoIPStale
	default:
		s.State = apiv1.GeoIPOK
	}
	if s.Enabled && needed.any() {
		next := c.now()
		if rec.CheckedAt != nil {
			wait := c.refreshEvery()
			if rec.Error != "" {
				wait = min(wait, retryAfterError)
			}
			if n := rec.CheckedAt.Add(wait); n.After(next) {
				next = n
			}
		}
		next = next.UTC().Truncate(time.Second)
		s.NextCheck = &next
	}
	return s
}

// Routes registers the status API on the controller's /api/ mux:
//
//	GET  /api/v1/geoip          cluster.read  eridian.geoip_status/v1
//	POST /api/v1/geoip/refresh  cluster.edit  eridian.geoip_refresh/v1 -> 202 eridian.geoip_status/v1
//
// A refresh runs in the background; poll the status for its outcome.
func (c *Controller) Routes(mux *http.ServeMux, a *auth.Service) {
	handle := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
		return a.Require(perm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if err := f(w, r); err != nil {
				httpapi.WriteError(w, err)
			}
		}))
	}
	mux.Handle("GET /api/v1/geoip", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		s, err := c.Status(r.Context())
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, s)
		return nil
	}))
	mux.Handle("POST /api/v1/geoip/refresh", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
		if err != nil {
			return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large")
		}
		var req apiv1.GeoIPRefresh
		if err := apiv1.Decode(body, apiv1.SchemaGeoIPRefresh, &req); err != nil {
			return err
		}
		s, err := c.StartRefresh(r.Context())
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusAccepted, s)
		return nil
	}))
}

// StartRefresh requests a download now (also when the database is not
// needed or disabled: those are refused) and returns the current status.
func (c *Controller) StartRefresh(ctx context.Context) (apiv1.GeoIPStatus, error) {
	s, err := c.Status(ctx)
	if err != nil {
		return s, err
	}
	switch {
	case !s.Enabled:
		return s, apiv1.NewError(apiv1.CodeFailedPrecondition, "IP geolocation is off (setting geoip.enabled)")
	case !s.Needed:
		return s, apiv1.NewError(apiv1.CodeFailedPrecondition, "no global zone and no service or draft with country rules exists, so the controller keeps no geolocation database")
	}
	c.RequestRefresh()
	return s, nil
}

package certs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
	"eridian/internal/tenancy"
)

// Defaults for Options.
const (
	DefaultTick         = time.Minute
	DefaultRetryBase    = time.Minute
	DefaultRetryMax     = 12 * time.Hour
	DefaultPropagation  = 60 * time.Second
	DefaultRollbackHold = 24 * time.Hour
	// attemptTimeout bounds one ACME issuance.
	attemptTimeout = 10 * time.Minute
)

// Acks reports snapshot delivery (control.Service.Acknowledged): among
// online nodes whose desired snapshot satisfies has, how many applied it.
type Acks interface {
	Acknowledged(has func(*apiv1.ClusterSnapshot) bool) (want, acked int)
}

// ACME configures managed issuance (controller.acme).
type ACME struct {
	DirectoryURL string
	Email        string
	// HTTPClient talks to the ACME server (custom roots for a private CA).
	HTTPClient *http.Client
}

// Options configure the Service.
type Options struct {
	Logger *slog.Logger
	// Changed is called after every committed write (control.Service.Notify).
	Changed func()
	// Key returns the 32-byte key that encrypts private keys at rest
	// (enroll.CA.DeriveKey(KeyLabel)).
	Key func() ([]byte, error)
	// ACME enables managed certificates; nil leaves them pending with an
	// explanation.
	ACME *ACME
	// LiveACME returns the current ACME settings (card ST2 runtime
	// settings; nil result: off). When set it replaces ACME.
	LiveACME func() *ACME
	// Acks lets issuance wait until edges have the HTTP-01 challenge. When
	// it also implements EdgeLister, readiness names the edges.
	Acks Acks
	// DNS publishes DNS-01 records (card PD5); SetDNS sets it later.
	DNS DNS
	Now func() time.Time
	// Tick is how often due renewals are checked (default 1m).
	Tick time.Duration
	// RetryBase and RetryMax bound the backoff after failed attempts
	// (doubling from RetryBase, default 1m, up to RetryMax, default 12h).
	RetryBase, RetryMax time.Duration
	// Propagation bounds the wait for edges to acknowledge a challenge
	// (default 60s).
	Propagation time.Duration
	// RollbackHold postpones automatic renewal after a rollback (default
	// 24h) so the restored version is not replaced at once.
	RollbackHold time.Duration
}

// Service manages certificates on the controller: the API, managed
// issuance and renewal, and the TLS material delivered in snapshots. It
// implements lifecycle.Service ("controller.certificates").
type Service struct {
	src    auth.StoreSource
	opts   Options
	log    *slog.Logger
	seal   *sealer
	kick   chan struct{}
	mu     sync.Mutex
	keys   map[string]string // decrypted key PEM by record ID + fingerprint
	dnsSvc DNS
	// retrying is set while a delivery rebuild is scheduled.
	retrying atomic.Bool
}

// deliveryRetry is the delay before snapshots are built again after a
// certificate key could not be opened for a transient reason (a variable
// for tests).
var deliveryRetry = 5 * time.Second

// retryDelivery schedules one snapshot rebuild (Options.Changed) after
// deliveryRetry; repeated calls before it runs share it.
func (s *Service) retryDelivery() {
	if s.opts.Changed == nil || !s.retrying.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(deliveryRetry, func() {
		s.retrying.Store(false)
		s.opts.Changed()
	})
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Tick <= 0 {
		opts.Tick = DefaultTick
	}
	if opts.RetryBase <= 0 {
		opts.RetryBase = DefaultRetryBase
	}
	if opts.RetryMax <= 0 {
		opts.RetryMax = DefaultRetryMax
	}
	if opts.Propagation <= 0 {
		opts.Propagation = DefaultPropagation
	}
	if opts.RollbackHold <= 0 {
		opts.RollbackHold = DefaultRollbackHold
	}
	return &Service{src: src, opts: opts, log: opts.Logger, seal: &sealer{key: opts.Key},
		kick: make(chan struct{}, 1), keys: map[string]string{}}
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.certificates" }

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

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

func (s *Service) changed() {
	if s.opts.Changed != nil {
		s.opts.Changed()
	}
}

// Kick runs the issuer now.
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// listAll pages through every live resource of kind.
func listAll(r *store.ReadTx, kind apiv1.ResourceKind, fn func(store.Resource) error) error {
	after := ""
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			if err := fn(res); err != nil {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func decodeCert(res store.Resource) (apiv1.Certificate, error) {
	var c apiv1.Certificate
	if err := json.Unmarshal(res.Data, &c); err != nil {
		return c, apiv1.Wrap(apiv1.CodeInternal, err, "decode certificate")
	}
	c.Revision = res.Revision
	return c, nil
}

func loadCert(r *store.ReadTx, id string) (apiv1.Certificate, error) {
	res, err := r.Get(apiv1.ResourceCertificate, id)
	if err != nil {
		return apiv1.Certificate{}, err
	}
	return decodeCert(res)
}

// present is c as the API shows it at now: an active version past
// not_after reads as expired.
func present(c apiv1.Certificate, now time.Time) apiv1.Certificate {
	if c.Current != nil && !now.Before(c.Current.NotAfter) {
		c.State = apiv1.CertificateExpired
	}
	return c
}

// stored is c as written: expired is derived on read, never stored.
func stored(c apiv1.Certificate) apiv1.Certificate {
	if c.State == apiv1.CertificateExpired {
		c.State = apiv1.CertificateActive
	}
	return c
}

// keyRecord is one version's chain and encrypted private key
// (resource certificate_key, ID keyID(certificate, version)).
type keyRecord struct {
	CertificateID string `json:"certificate_id"`
	Version       int    `json:"version"`
	Fingerprint   string `json:"fingerprint"`
	ChainPEM      string `json:"chain_pem"`
	SealedKey     []byte `json:"sealed_key"`
}

func keyID(id string, v int) string { return fmt.Sprintf("%s.%d", id, v) }

func (s *Service) putKey(tx *store.Tx, actor apiv1.Actor, id string, v *apiv1.CertificateVersion, m *material) error {
	rid := keyID(id, v.Version)
	sealed, err := s.seal.seal([]byte(m.keyPEM), rid)
	if err != nil {
		return err
	}
	_, err = tx.Create(apiv1.ResourceCertificateKey, rid, mustJSON(keyRecord{CertificateID: id, Version: v.Version,
		Fingerprint: v.Fingerprint, ChainPEM: m.chainPEM, SealedKey: sealed}), store.Change{Actor: actor, Summary: "certificate key stored"})
	return err
}

func dropKey(tx *store.Tx, actor apiv1.Actor, id string, v *apiv1.CertificateVersion) error {
	if v == nil {
		return nil
	}
	res, err := tx.Get(apiv1.ResourceCertificateKey, keyID(id, v.Version))
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Delete(apiv1.ResourceCertificateKey, res.ID, res.Revision, store.Change{Actor: actor, Summary: "certificate key removed"})
	return err
}

func eventData(c apiv1.Certificate, extra map[string]any) json.RawMessage {
	d := map[string]any{"name": c.Name, "source": c.Source, "domains": c.Domains, "customer_id": c.CustomerID, "state": c.State}
	if c.Current != nil {
		d["version"], d["fingerprint"], d["not_after"] = c.Current.Version, c.Current.Fingerprint, c.Current.NotAfter
	}
	for k, v := range extra {
		d[k] = v
	}
	return mustJSON(d)
}

// names are the DNS names c covers for services: the ordered domains of
// a managed certificate (its versions are issued for exactly those), the
// active version's names of an imported one.
func names(c *apiv1.Certificate) []string {
	if c.Source == apiv1.CertificateImported && c.Current != nil {
		return c.Current.DNSNames
	}
	return c.Domains
}

func decodeService(res store.Resource) (apiv1.Service, error) {
	var sv apiv1.Service
	if err := json.Unmarshal(res.Data, &sv); err != nil {
		return sv, apiv1.Wrap(apiv1.CodeInternal, err, "decode service")
	}
	sv.Revision = res.Revision
	return sv, nil
}

// checkUse verifies sv may use certificate c: same owner, every domain
// covered.
func checkUse(c *apiv1.Certificate, sv *apiv1.Service) error {
	if c.CustomerID != sv.CustomerID {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate %s and service %s have different owners", c.ID, sv.ID).
			WithField("tls.certificate_id").WithDetail("service_id", sv.ID)
	}
	ns := names(c)
	for _, d := range sv.Domains {
		if !apiv1.CertificateCovers(ns, d) {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate %s does not cover %s, used by service %s", c.ID, d, sv.ID).
				WithField("tls.certificate_id").WithDetail("service_id", sv.ID)
		}
	}
	return nil
}

// checkUsers verifies every service using c still may.
func checkUsers(r *store.ReadTx, c *apiv1.Certificate) error {
	return listAll(r, apiv1.ResourceService, func(res store.Resource) error {
		sv, err := decodeService(res)
		if err != nil || sv.TLS == nil || sv.TLS.CertificateID != c.ID {
			return err
		}
		return checkUse(c, &sv)
	})
}

// CheckService is the service write check (publish.Options.Certificates):
// a referenced certificate must exist, belong to the service's owner and
// cover every service domain.
func CheckService(r *store.ReadTx, sv *apiv1.Service) error {
	if sv.TLS == nil || sv.TLS.CertificateID == "" {
		return nil
	}
	c, err := loadCert(r, sv.TLS.CertificateID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate %s does not exist", sv.TLS.CertificateID).WithField("tls.certificate_id")
	}
	if err != nil {
		return err
	}
	return checkUse(&c, sv)
}

// checkName returns the check that refuses a name another certificate
// already uses. The refusal names that certificate (message and detail
// certificate_id) only to a caller of ctx who may read it, as
// publish.checkConflicts does. A call without a principal is the controller
// itself and reads everything.
func checkName(ctx context.Context) func(*store.ReadTx, *apiv1.Certificate) error {
	if _, ok := auth.PrincipalFrom(ctx); !ok {
		return nameCheck(func(string) bool { return true })
	}
	return nameCheck(auth.ScopeFrom(ctx).Has)
}

// nameCheck is checkName for a caller described by may (customer ID of a
// certificate, "" = unowned -> whether the caller may read it).
func nameCheck(may func(customerID string) bool) func(*store.ReadTx, *apiv1.Certificate) error {
	return func(r *store.ReadTx, c *apiv1.Certificate) error {
		return listAll(r, apiv1.ResourceCertificate, func(res store.Resource) error {
			o, err := decodeCert(res)
			if err != nil || o.ID == c.ID || !strings.EqualFold(o.Name, c.Name) {
				return err
			}
			if !may(o.CustomerID) {
				return apiv1.Errorf(apiv1.CodeAlreadyExists, "certificate name %q is already used by another certificate", c.Name).WithField("name")
			}
			return apiv1.Errorf(apiv1.CodeAlreadyExists, "certificate name %q is already used by %s", c.Name, o.ID).
				WithField("name").WithDetail("certificate_id", o.ID)
		})
	}
}

// CreateCertificate adds a managed certificate (issued in the background)
// or imports one.
func (s *Service) CreateCertificate(ctx context.Context, actor apiv1.Actor, req apiv1.CertificateRequest) (apiv1.Certificate, error) {
	req.NormalizeDomains()
	if err := req.Validate(); err != nil {
		return apiv1.Certificate{}, err
	}
	req.NormalizeChallenges()
	st, err := s.store()
	if err != nil {
		return apiv1.Certificate{}, err
	}
	now := s.now()
	c := apiv1.Certificate{Schema: apiv1.SchemaCertificate, ID: apiv1.NewID(apiv1.PrefixCertificate), Name: req.Name,
		Source: req.Source, CustomerID: req.CustomerID, Revision: 1}
	var m *material
	if req.Source == apiv1.CertificateManaged {
		c.Domains, c.State, c.Renewal = slices.Clone(req.Domains), apiv1.CertificatePending, &apiv1.CertificateRenewal{}
		c.Challenges = slices.Clone(req.Challenges)
	} else {
		if req.CertificatePEM == "" {
			return apiv1.Certificate{}, apiv1.NewError(apiv1.CodeInvalidArgument, "certificate_pem and private_key_pem required").WithField("certificate_pem")
		}
		if m, err = parseMaterial([]byte(req.CertificatePEM), []byte(req.PrivateKeyPEM), now); err != nil {
			return apiv1.Certificate{}, err
		}
		c.Current, c.State = m.version(1, now, false), apiv1.CertificateActive
		c.Domains = slices.Clone(c.Current.DNSNames)
	}
	if err := c.Validate(); err != nil {
		return apiv1.Certificate{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if err := checkName(ctx)(&tx.ReadTx, &c); err != nil {
			return err
		}
		if err := tenancy.CheckDomains(&tx.ReadTx, c.CustomerID, c.Domains); err != nil {
			return auth.HideCustomerID(ctx, err)
		}
		if err := checkProviders(&tx.ReadTx, &c); err != nil {
			return err
		}
		summary := "managed certificate added"
		if m != nil {
			summary = "certificate imported"
			if err := s.putKey(tx, actor, c.ID, c.Current, m); err != nil {
				return err
			}
		}
		_, err := tx.Create(apiv1.ResourceCertificate, c.ID, mustJSON(c), store.Change{Actor: actor, Summary: summary, EventData: eventData(c, nil)})
		return err
	})
	if err != nil {
		return apiv1.Certificate{}, err
	}
	s.changed()
	if c.Source == apiv1.CertificateManaged {
		s.Kick()
	}
	return present(c, now), nil
}

// GetCertificate returns certificate id.
func (s *Service) GetCertificate(ctx context.Context, id string) (c apiv1.Certificate, err error) {
	if err := validID(id); err != nil {
		return c, err
	}
	st, err := s.store()
	if err != nil {
		return c, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		c, err = loadCert(r, id)
		return err
	})
	return present(c, s.now()), err
}

// ListCertificates pages certificates by ID; keep filters (nil: all).
func (s *Service) ListCertificates(ctx context.Context, after string, limit int, keep func(*apiv1.Certificate) bool) ([]apiv1.Certificate, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := []apiv1.Certificate{}
	err = st.View(ctx, func(r *store.ReadTx) error {
		for {
			page, err := r.List(apiv1.ResourceCertificate, after, 1000)
			if err != nil {
				return err
			}
			for _, res := range page {
				c, err := decodeCert(res)
				if err != nil {
					return err
				}
				if keep == nil || keep(&c) {
					if out = append(out, present(c, now)); len(out) == limit {
						return nil
					}
				}
			}
			if len(page) < 1000 {
				return nil
			}
			after = page[len(page)-1].ID
		}
	})
	return out, err
}

func validID(id string) error {
	if err := apiv1.ValidateID(id, apiv1.PrefixCertificate); err != nil {
		return err.(*apiv1.Error).WithField("id")
	}
	return nil
}

// mutate applies fn to certificate id at revision expected (0: any) in one
// transaction; fn returns the summary and event extras, or "" for no
// change. Writes are re-validated, owner domains and users re-checked.
func (s *Service) mutate(ctx context.Context, actor apiv1.Actor, id string, expected uint64,
	fn func(tx *store.Tx, c *apiv1.Certificate, now time.Time) (string, map[string]any, error)) (apiv1.Certificate, error) {
	if err := validID(id); err != nil {
		return apiv1.Certificate{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Certificate{}, err
	}
	now := s.now()
	var c apiv1.Certificate
	changed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadCert(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if expected != 0 {
			if err := apiv1.CheckRevision(apiv1.ResourceCertificate, id, expected, cur.Revision); err != nil {
				return err
			}
		}
		// Deep copy: fn mutates nested versions and renewal state.
		c = apiv1.Certificate{}
		_ = json.Unmarshal(mustJSON(cur), &c)
		summary, extra, err := fn(tx, &c, now)
		if err != nil || summary == "" {
			c = cur
			return err
		}
		c = stored(c)
		if bytes.Equal(mustJSON(c), mustJSON(stored(cur))) {
			c = cur
			return nil
		}
		c.Revision = cur.Revision + 1
		if err := c.Validate(); err != nil {
			return err
		}
		// Renewal bookkeeping (failure, backoff, renewal request) changes
		// nothing the checks depend on; skipping them lets the issuer record
		// a failure (and back off) even when the owner lost a domain claim.
		if !bookkeeping(c, stored(cur)) {
			if err := checkName(ctx)(&tx.ReadTx, &c); err != nil {
				return err
			}
			if err := tenancy.CheckDomains(&tx.ReadTx, c.CustomerID, c.Domains); err != nil {
				return auth.HideCustomerID(ctx, err)
			}
			if err := checkUsers(&tx.ReadTx, &c); err != nil {
				return err
			}
			if err := checkProviders(&tx.ReadTx, &c); err != nil {
				return err
			}
		}
		changed = true
		_, err = tx.Update(apiv1.ResourceCertificate, id, cur.Revision, mustJSON(c), store.Change{Actor: actor, Summary: summary,
			EventData: eventData(c, extra)})
		return err
	})
	if err != nil {
		return apiv1.Certificate{}, err
	}
	if changed {
		s.changed()
	}
	return present(c, now), nil
}

// bookkeeping reports whether a and b differ only in renewal state,
// lifecycle state and revision.
func bookkeeping(a, b apiv1.Certificate) bool {
	a.Renewal, a.State, a.Revision = b.Renewal, b.State, b.Revision
	return bytes.Equal(mustJSON(a), mustJSON(b))
}

// UpdateCertificate replaces certificate id at revision expected: name,
// owner, a managed certificate's domains (a new version is issued; the
// current one serves until then), or a new imported version (validated
// before activation; the replaced version becomes Previous).
func (s *Service) UpdateCertificate(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.CertificateRequest) (apiv1.Certificate, error) {
	if expected == 0 {
		return apiv1.Certificate{}, apiv1.CheckRevision(apiv1.ResourceCertificate, id, 0, 0)
	}
	req.NormalizeDomains()
	if err := req.Validate(); err != nil {
		return apiv1.Certificate{}, err
	}
	req.NormalizeChallenges()
	retry := false
	var m *material
	c, err := s.mutate(ctx, actor, id, expected, func(tx *store.Tx, c *apiv1.Certificate, now time.Time) (string, map[string]any, error) {
		if c.Source != req.Source {
			return "", nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate %s is %s; its source cannot change", c.ID, c.Source).WithField("source")
		}
		summary := "certificate updated"
		c.Name, c.CustomerID = req.Name, req.CustomerID
		if c.Source == apiv1.CertificateManaged {
			if !slices.Equal(c.Challenges, req.Challenges) {
				c.Challenges = slices.Clone(req.Challenges)
				summary = "certificate challenges changed"
				if c.Current == nil {
					// Not issued yet: try the new challenges now instead
					// of waiting out the backoff of the old ones.
					c.Renewal.NextAttemptAt, retry = nil, true
				}
			}
			if !slices.Equal(c.Domains, req.Domains) {
				c.Domains = slices.Clone(req.Domains)
				c.Renewal.Requested, c.Renewal.NextAttemptAt, retry = true, nil, true
				summary = "certificate domains changed"
			}
			return summary, nil, nil
		}
		if req.CertificatePEM == "" {
			return summary, nil, nil
		}
		var err error
		if m, err = parseMaterial([]byte(req.CertificatePEM), []byte(req.PrivateKeyPEM), now); err != nil {
			return "", nil, err
		}
		v := m.version(c.Current.Version+1, now, false)
		if v.Fingerprint == c.Current.Fingerprint {
			return summary, nil, nil
		}
		if err := dropKey(tx, actor, c.ID, c.Previous); err != nil {
			return "", nil, err
		}
		if err := s.putKey(tx, actor, c.ID, v, m); err != nil {
			return "", nil, err
		}
		c.Previous, c.Current, c.Domains, c.State = c.Current, v, slices.Clone(v.DNSNames), apiv1.CertificateActive
		return "certificate version installed", map[string]any{"previous_version": c.Previous.Version}, nil
	})
	if err == nil && retry {
		s.Kick()
	}
	return c, err
}

// RollbackCertificate makes the previous version current again (and the
// current one previous). The previous version must still be valid and
// cover every service using the certificate. A managed certificate is not
// renewed automatically for RollbackHold.
func (s *Service) RollbackCertificate(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.Certificate, error) {
	if expected == 0 {
		return apiv1.Certificate{}, apiv1.CheckRevision(apiv1.ResourceCertificate, id, 0, 0)
	}
	return s.mutate(ctx, actor, id, expected, func(tx *store.Tx, c *apiv1.Certificate, now time.Time) (string, map[string]any, error) {
		if c.Previous == nil {
			return "", nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate %s has no previous version to roll back to", c.ID)
		}
		if !now.Before(c.Previous.NotAfter) {
			return "", nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "previous version %d expired at %s", c.Previous.Version,
				c.Previous.NotAfter.Format(time.RFC3339))
		}
		from := c.Current.Version
		c.Current, c.Previous = c.Previous, c.Current
		c.State = apiv1.CertificateActive
		if c.Source == apiv1.CertificateImported {
			c.Domains = slices.Clone(c.Current.DNSNames)
		} else {
			hold := now.Add(s.opts.RollbackHold)
			c.Renewal.NextAttemptAt, c.Renewal.Requested = &hold, false
		}
		return "certificate rolled back", map[string]any{"from_version": from, "to_version": c.Current.Version}, nil
	})
}

// RenewCertificate asks for a new version of managed certificate id at the
// next issuer pass (now), even if the current one is not due.
func (s *Service) RenewCertificate(ctx context.Context, actor apiv1.Actor, id string) (apiv1.Certificate, error) {
	c, err := s.mutate(ctx, actor, id, 0, func(tx *store.Tx, c *apiv1.Certificate, now time.Time) (string, map[string]any, error) {
		if c.Source != apiv1.CertificateManaged {
			return "", nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "certificate %s is imported: upload a new version with PUT", c.ID)
		}
		c.Renewal.Requested, c.Renewal.NextAttemptAt = true, nil
		return "certificate renewal requested", nil, nil
	})
	if err == nil {
		s.Kick()
	}
	return c, err
}

// DeleteCertificate removes certificate id and its keys; refused while a
// service uses it.
func (s *Service) DeleteCertificate(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	if err := validID(id); err != nil {
		return err
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		c, err := loadCert(&tx.ReadTx, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceCertificate, id, expected, c.Revision); err != nil {
			return err
		}
		if err := listAll(&tx.ReadTx, apiv1.ResourceService, func(res store.Resource) error {
			sv, err := decodeService(res)
			if err == nil && sv.TLS != nil && sv.TLS.CertificateID == id {
				return apiv1.Errorf(apiv1.CodeFailedPrecondition, "service %s uses certificate %s", sv.ID, id).WithDetail("service_id", sv.ID)
			}
			return err
		}); err != nil {
			return err
		}
		for _, v := range []*apiv1.CertificateVersion{c.Current, c.Previous} {
			if err := dropKey(tx, actor, id, v); err != nil {
				return err
			}
		}
		if err := dropChallenges(tx, actor, id); err != nil {
			return err
		}
		_, err = tx.Delete(apiv1.ResourceCertificate, id, c.Revision, store.Change{Actor: actor, Summary: "certificate deleted", EventData: eventData(c, nil)})
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

// ---- snapshot delivery ----

// Delivery is the TLS material snapshots are built from: active versions
// with decrypted keys, and pending challenges by domain.
type Delivery struct {
	certs map[string]apiv1.NodeCertificate
	chals map[string][]apiv1.NodeChallenge
}

// ReadDelivery reads the material in the snapshot transaction r. A
// certificate whose key cannot be decrypted is left out (logged), so edges
// fail closed for it instead of the snapshot failing.
func (s *Service) ReadDelivery(r *store.ReadTx) (*Delivery, error) {
	d := &Delivery{certs: map[string]apiv1.NodeCertificate{}, chals: map[string][]apiv1.NodeChallenge{}}
	err := listAll(r, apiv1.ResourceCertificate, func(res store.Resource) error {
		c, err := decodeCert(res)
		if err != nil || c.Current == nil {
			return err
		}
		kr, err := r.Get(apiv1.ResourceCertificateKey, keyID(c.ID, c.Current.Version))
		if err != nil {
			s.log.Error("certificate key record missing; not delivered", "certificate", c.ID, "version", c.Current.Version, "err", err)
			return nil
		}
		var rec keyRecord
		if err := json.Unmarshal(kr.Data, &rec); err != nil || rec.Fingerprint != c.Current.Fingerprint {
			s.log.Error("certificate key record does not match; not delivered", "certificate", c.ID)
			return nil
		}
		key, err := s.openKey(kr.ID, rec)
		if err != nil {
			s.log.Error("certificate key cannot be decrypted; not delivered", "certificate", c.ID, "err", err)
			if apiv1.CodeOf(err) == apiv1.CodeUnavailable {
				// Transient (the CA is still loading): build again shortly so
				// edges do not stay without the certificate until the next
				// unrelated change.
				s.retryDelivery()
			}
			return nil
		}
		d.certs[c.ID] = apiv1.NodeCertificate{CertificateID: c.ID, Version: c.Current.Version, Fingerprint: c.Current.Fingerprint,
			CertificatePEM: rec.ChainPEM, PrivateKeyPEM: key}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = listAll(r, apiv1.ResourceACMEChallenge, func(res store.Resource) error {
		var ch challengeRecord
		if err := json.Unmarshal(res.Data, &ch); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "decode challenge")
		}
		if ch.Type == apiv1.ChallengeDNS01 {
			return nil // published in DNS, not by edges
		}
		d.chals[ch.Domain] = append(d.chals[ch.Domain], apiv1.NodeChallenge{Domain: ch.Domain, Token: ch.Token, KeyAuthorization: ch.KeyAuthorization})
		return nil
	})
	return d, err
}

func (s *Service) openKey(rid string, rec keyRecord) (string, error) {
	ck := rid + "/" + rec.Fingerprint
	s.mu.Lock()
	k, ok := s.keys[ck]
	s.mu.Unlock()
	if ok {
		return k, nil
	}
	plain, err := s.seal.open(rec.SealedKey, rid)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.keys[ck] = string(plain)
	s.mu.Unlock()
	return string(plain), nil
}

// For returns the certificates the services use and the challenges for
// their domains, sorted (stable snapshot hashes). nil d: none.
func (d *Delivery) For(svcs []apiv1.NodeService) ([]apiv1.NodeCertificate, []apiv1.NodeChallenge) {
	if d == nil {
		return nil, nil
	}
	var (
		certs []apiv1.NodeCertificate
		chals []apiv1.NodeChallenge
		seenC = map[string]bool{}
		seenD = map[string]bool{}
	)
	for _, sv := range svcs {
		if sv.TLS != nil && sv.TLS.CertificateID != "" && !seenC[sv.TLS.CertificateID] {
			seenC[sv.TLS.CertificateID] = true
			if c, ok := d.certs[sv.TLS.CertificateID]; ok {
				certs = append(certs, c)
			}
		}
		for _, dom := range sv.Domains {
			if !seenD[dom] {
				seenD[dom] = true
				chals = append(chals, d.chals[dom]...)
			}
		}
	}
	slices.SortFunc(certs, func(a, b apiv1.NodeCertificate) int { return strings.Compare(a.CertificateID, b.CertificateID) })
	slices.SortFunc(chals, func(a, b apiv1.NodeChallenge) int { return strings.Compare(a.Token, b.Token) })
	if len(chals) > apiv1.MaxNodeChallenges {
		chals = chals[:apiv1.MaxNodeChallenges]
	}
	return certs, chals
}

// ForRoutes adds to certs (For's result) the certificates of the zone
// routes delivered to a lookup (card 13b, NodeRoute.certificate_id), so
// its HTTPS listener can present them for zone hostnames. The result
// stays sorted and without duplicates. nil d: certs unchanged.
func (d *Delivery) ForRoutes(certs []apiv1.NodeCertificate, routes []apiv1.NodeRoute) []apiv1.NodeCertificate {
	if d == nil {
		return certs
	}
	seen := map[string]bool{}
	for _, c := range certs {
		seen[c.CertificateID] = true
	}
	added := false
	for _, r := range routes {
		if r.CertificateID == "" || seen[r.CertificateID] {
			continue
		}
		seen[r.CertificateID] = true
		if c, ok := d.certs[r.CertificateID]; ok {
			certs, added = append(certs, c), true
		}
	}
	if added {
		slices.SortFunc(certs, func(a, b apiv1.NodeCertificate) int { return strings.Compare(a.CertificateID, b.CertificateID) })
	}
	return certs
}

// ChallengesForRoutes adds to chals (For's result) the challenges of the
// zone hostnames node n answers as a lookup. Only a node that also runs
// the edge role has the plain HTTP listener that answers them
// (routing.Colocated); any other node keeps chals unchanged. The result
// stays sorted, without duplicates and bounded.
func (d *Delivery) ChallengesForRoutes(chals []apiv1.NodeChallenge, n apiv1.NodeIdentity, routes []apiv1.NodeRoute) []apiv1.NodeChallenge {
	if d == nil || !slices.Contains(n.Roles, apiv1.RoleEdge) {
		return chals
	}
	seen := map[string]bool{}
	for _, c := range chals {
		seen[c.Token] = true
	}
	added := false
	for _, r := range routes {
		for _, c := range d.chals[r.Hostname] {
			if !seen[c.Token] {
				seen[c.Token] = true
				chals, added = append(chals, c), true
			}
		}
	}
	if added {
		slices.SortFunc(chals, func(a, b apiv1.NodeChallenge) int { return strings.Compare(a.Token, b.Token) })
		if len(chals) > apiv1.MaxNodeChallenges {
			chals = chals[:apiv1.MaxNodeChallenges]
		}
	}
	return chals
}

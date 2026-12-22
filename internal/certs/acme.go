package certs

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/acme"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
	"eridian/internal/tenancy"
)

// issuerActor attributes issuance writes to the controller.
var issuerActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "certificates"}

// accountID is the single ACME account record.
const accountID = "default"

// accountRecord is the controller's ACME account (resource acme_account).
type accountRecord struct {
	DirectoryURL string `json:"directory_url"`
	Email        string `json:"email,omitempty"`
	KID          string `json:"kid,omitempty"`
	SealedKey    []byte `json:"sealed_key"`
}

// challengeRecord is a pending challenge (resource acme_challenge, ID =
// token): HTTP-01 ones are delivered to the edges serving Domain; DNS-01
// ones (card PD5) are TXT values published through a DNS provider and
// kept here so an interrupted attempt is cleaned up at the next start.
type challengeRecord struct {
	Token            string    `json:"token"`
	Domain           string    `json:"domain"`
	KeyAuthorization string    `json:"key_authorization,omitempty"`
	CertificateID    string    `json:"certificate_id"`
	CreatedAt        time.Time `json:"created_at"`
	// Type is dns-01 for DNS records ("": http-01).
	Type          apiv1.ChallengeType `json:"type,omitempty"`
	DNSProviderID string              `json:"dns_provider_id,omitempty"`
	Value         string              `json:"value,omitempty"`
}

// Run issues and renews managed certificates until ctx ends: every Tick
// and on Kick, each managed certificate that is due (never issued,
// renewal requested, or past renew_after) and not backing off gets one
// attempt. Challenges left by an interrupted attempt are removed at start.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	if st, err := s.store(); err == nil {
		// DNS records of an interrupted attempt are removed first.
		s.cleanupDNS(ctx, s.storedDNS(ctx, st))
		if err := st.Update(ctx, func(tx *store.Tx) error { return dropChallenges(tx, issuerActor, "") }); err != nil {
			s.log.Warn("cannot remove stale ACME challenges", "err", err)
		}
	}
	t := time.NewTicker(s.opts.Tick)
	defer t.Stop()
	for {
		s.Pass(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-s.kick:
		}
	}
}

// due reports whether managed certificate c needs an attempt at now.
func due(c *apiv1.Certificate, now time.Time) bool {
	if c.Source != apiv1.CertificateManaged || c.Renewal == nil {
		return false
	}
	if c.Renewal.NextAttemptAt != nil && now.Before(*c.Renewal.NextAttemptAt) {
		return false
	}
	return c.Current == nil || c.Renewal.Requested || c.Current.RenewAfter == nil || !now.Before(*c.Current.RenewAfter)
}

// Pass makes one attempt for every due managed certificate (tests call it
// directly).
func (s *Service) Pass(ctx context.Context) {
	st, err := s.store()
	if err != nil {
		return
	}
	now := s.now()
	var todo []apiv1.Certificate
	if err := st.View(ctx, func(r *store.ReadTx) error {
		return listAll(r, apiv1.ResourceCertificate, func(res store.Resource) error {
			c, err := decodeCert(res)
			if err == nil && due(&c, now) {
				todo = append(todo, c)
			}
			return err
		})
	}); err != nil {
		s.log.Warn("cannot list certificates", "err", err)
		return
	}
	for _, c := range todo {
		if ctx.Err() != nil {
			return
		}
		s.attempt(ctx, c)
	}
}

// attempt issues a new version of c and records the outcome. A failure
// never touches the active version.
func (s *Service) attempt(ctx context.Context, c apiv1.Certificate) {
	actx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()
	st, serr := s.store()
	if serr != nil {
		return
	}
	// The owner must still claim every domain: otherwise the result could
	// not be installed, and ordering anyway would hit the CA every pass.
	if err := st.View(actx, func(r *store.ReadTx) error { return tenancy.CheckDomains(r, c.CustomerID, c.Domains) }); err != nil {
		if ctx.Err() == nil {
			s.fail(context.WithoutCancel(ctx), c.ID, err)
		}
		return
	}
	s.log.Info("issuing certificate", "certificate", c.ID, "domains", c.Domains, "renewal", c.Current != nil)
	var published []challengeRecord
	m, err := s.issue(actx, &c, &published)
	defer func() {
		s.cleanupDNS(context.WithoutCancel(ctx), published)
		if err := st.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error { return dropChallenges(tx, issuerActor, c.ID) }); err != nil {
			s.log.Warn("cannot remove ACME challenges", "certificate", c.ID, "err", err)
		}
		s.changed()
	}()
	if ctx.Err() != nil && err != nil {
		return // shutting down: retried at the next start
	}
	if err == nil {
		_, err = s.mutate(context.WithoutCancel(ctx), issuerActor, c.ID, 0, func(tx *store.Tx, cur *apiv1.Certificate, now time.Time) (string, map[string]any, error) {
			if !slices.Equal(cur.Domains, c.Domains) {
				// Domains changed during the attempt: discard, the next pass
				// issues for the new names.
				return "", nil, nil
			}
			n := 1
			if cur.Current != nil {
				n = cur.Current.Version + 1
			}
			if cur.Previous != nil && cur.Previous.Version >= n {
				n = cur.Previous.Version + 1
			}
			v := m.version(n, now, true)
			if err := dropKey(tx, issuerActor, cur.ID, cur.Previous); err != nil {
				return "", nil, err
			}
			if err := s.putKey(tx, issuerActor, cur.ID, v, m); err != nil {
				return "", nil, err
			}
			summary := "certificate issued"
			if cur.Current != nil {
				summary = "certificate renewed"
			}
			cur.Previous, cur.Current, cur.State = cur.Current, v, apiv1.CertificateActive
			t := now
			cur.Renewal = &apiv1.CertificateRenewal{LastAttemptAt: &t, LastSuccessAt: &t}
			return summary, nil, nil
		})
		if err == nil {
			s.log.Info("certificate installed", "certificate", c.ID)
			return
		}
	}
	s.fail(context.WithoutCancel(ctx), c.ID, err)
}

// fail records a failed attempt with exponential backoff; the active
// version (if any) keeps serving.
func (s *Service) fail(ctx context.Context, id string, cause error) {
	msg := truncate(strings.ToValidUTF8(cause.Error(), "?"), 512)
	s.log.Warn("certificate issuance failed; current version (if any) stays active", "certificate", id, "err", msg)
	_, err := s.mutate(ctx, issuerActor, id, 0, func(tx *store.Tx, c *apiv1.Certificate, now time.Time) (string, map[string]any, error) {
		if c.Renewal == nil {
			return "", nil, nil
		}
		r := *c.Renewal
		r.Failures++
		back := s.opts.RetryBase << min(r.Failures-1, 20)
		if back > s.opts.RetryMax || back <= 0 {
			back = s.opts.RetryMax
		}
		t, next := now, now.Add(back)
		r.LastAttemptAt, r.NextAttemptAt, r.LastError = &t, &next, msg
		c.Renewal = &r
		if c.Current == nil {
			c.State = apiv1.CertificateFailed
		}
		return "certificate issuance failed", map[string]any{"failures": r.Failures, "error": msg}, nil
	})
	if err != nil {
		s.log.Error("cannot record certificate failure", "certificate", id, "err", err)
	}
}

// issue runs one ACME order for c's domains, each with its challenge:
// HTTP-01 challenges are stored for the edges serving the domain and
// acknowledged; DNS-01 values are published through the domain's DNS
// provider and checked at the zone's nameservers (card PD5). Then every
// challenge is accepted. DNS records published are appended to published
// (the caller removes them). The resulting chain is validated like an
// import and must cover every domain.
func (s *Service) issue(ctx context.Context, c *apiv1.Certificate, published *[]challengeRecord) (*material, error) {
	if a := s.acmeConfig(); a == nil || a.DirectoryURL == "" {
		return nil, errors.New("ACME is not configured: set the directory URL and accept the terms in Settings > Managed certificates (ACME), or import a certificate")
	}
	client, err := s.client(ctx)
	if err != nil {
		return nil, fmt.Errorf("acme account: %w", err)
	}
	order, err := client.AuthorizeOrder(ctx, acme.DomainIDs(c.Domains...))
	if err != nil {
		return nil, fmt.Errorf("acme order: %w", err)
	}
	type pending struct {
		authz string
		chal  *acme.Challenge
	}
	var todo []pending
	var recs, dnsRecs []challengeRecord
	for _, u := range order.AuthzURLs {
		z, err := client.GetAuthorization(ctx, u)
		if err != nil {
			return nil, fmt.Errorf("acme authorization: %w", err)
		}
		if z.Status == acme.StatusValid {
			continue
		}
		dom := apiv1.NormalizeDomain(z.Identifier.Value)
		if z.Wildcard {
			dom = "*." + dom
		}
		if !slices.Contains(c.Domains, dom) {
			return nil, fmt.Errorf("acme: authorization for unexpected identifier %q", z.Identifier.Value)
		}
		cc := apiv1.ChallengeFor(c.Challenges, dom)
		var ch *acme.Challenge
		for _, x := range z.Challenges {
			if x.Type == string(cc.Type) {
				ch = x
			}
		}
		if ch == nil {
			return nil, fmt.Errorf("acme: the CA offered no %s challenge for %s", cc.Type, dom)
		}
		if !apiv1.ValidACMEToken(ch.Token) {
			return nil, fmt.Errorf("acme: malformed challenge token for %s", dom)
		}
		if cc.Type == apiv1.ChallengeDNS01 {
			if s.dns() == nil {
				return nil, errors.New("DNS-01 is not available on this controller")
			}
			v, err := client.DNS01ChallengeRecord(ch.Token)
			if err != nil {
				return nil, err
			}
			dnsRecs = append(dnsRecs, challengeRecord{Token: ch.Token, Domain: dom, CertificateID: c.ID, CreatedAt: s.now(),
				Type: apiv1.ChallengeDNS01, DNSProviderID: cc.DNSProviderID, Value: v})
		} else {
			ka, err := client.HTTP01ChallengeResponse(ch.Token)
			if err != nil {
				return nil, err
			}
			recs = append(recs, challengeRecord{Token: ch.Token, Domain: dom, KeyAuthorization: ka, CertificateID: c.ID, CreatedAt: s.now()})
		}
		todo = append(todo, pending{authz: z.URI, chal: ch})
	}
	if len(dnsRecs) > 0 {
		if err := s.presentDNS(ctx, dnsRecs, published); err != nil {
			return nil, err
		}
	}
	if len(recs) > 0 {
		if err := s.publishChallenges(ctx, recs); err != nil {
			return nil, err
		}
	}
	for _, p := range todo {
		if _, err := client.Accept(ctx, p.chal); err != nil {
			return nil, fmt.Errorf("acme accept challenge: %w", err)
		}
		if _, err := client.WaitAuthorization(ctx, p.authz); err != nil {
			return nil, fmt.Errorf("domain validation failed: %w", err)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: c.Domains[0]}, DNSNames: c.Domains}, key)
	if err != nil {
		return nil, err
	}
	if _, err := client.WaitOrder(ctx, order.URI); err != nil {
		return nil, fmt.Errorf("acme order not ready: %w", err)
	}
	der, _, err := client.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		return nil, fmt.Errorf("acme finalize: %w", err)
	}
	var chain []byte
	for _, b := range der {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b})...)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	m, err := parseMaterial(chain, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}), s.now())
	if err != nil {
		return nil, fmt.Errorf("issued certificate rejected: %w", err)
	}
	for _, d := range c.Domains {
		if !apiv1.CertificateCovers(m.leaf.DNSNames, d) {
			return nil, fmt.Errorf("issued certificate does not cover %s", d)
		}
	}
	return m, nil
}

// publishChallenges stores recs for delivery and waits until the online
// edges holding them acknowledged (bounded by Propagation). With no edge
// at all for a domain the attempt fails: the CA could not reach it.
func (s *Service) publishChallenges(ctx context.Context, recs []challengeRecord) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	if err := st.Update(ctx, func(tx *store.Tx) error {
		for _, r := range recs {
			if _, err := tx.Create(apiv1.ResourceACMEChallenge, r.Token, mustJSON(r), store.Change{Actor: issuerActor,
				Summary: "ACME challenge published", EventData: mustJSON(map[string]any{"domain": r.Domain, "certificate_id": r.CertificateID})}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	s.changed()
	if s.opts.Acks == nil {
		return nil
	}
	deadline := time.Now().Add(s.opts.Propagation)
	for _, r := range recs {
		has := func(sn *apiv1.ClusterSnapshot) bool {
			return slices.ContainsFunc(sn.Challenges, func(c apiv1.NodeChallenge) bool { return c.Token == r.Token })
		}
		for {
			want, acked := s.opts.Acks.Acknowledged(has)
			if want > 0 && acked == want {
				break
			}
			if time.Now().After(deadline) {
				if acked == 0 {
					return fmt.Errorf("no online edge serves %s: publish a service for the domain on edges with an HTTP listener (port 80 reachable by the CA); "+
						"for a zone hostname, a server that answers the zone needs the edge role as well as lookup; or use DNS-01", r.Domain)
				}
				s.log.Warn("not every edge acknowledged the ACME challenge; validating anyway", "domain", r.Domain, "edges", want, "acknowledged", acked)
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	return nil
}

// dropChallenges removes the challenges of certificate id ("" = all).
func dropChallenges(tx *store.Tx, actor apiv1.Actor, id string) error {
	var del []store.Resource
	if err := listAll(&tx.ReadTx, apiv1.ResourceACMEChallenge, func(res store.Resource) error {
		var r challengeRecord
		if err := json.Unmarshal(res.Data, &r); err != nil || id == "" || r.CertificateID == id {
			del = append(del, res)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, res := range del {
		if _, err := tx.Delete(apiv1.ResourceACMEChallenge, res.ID, res.Revision, store.Change{Actor: actor, Summary: "ACME challenge removed"}); err != nil {
			return err
		}
	}
	return nil
}

// client returns an ACME client with the controller's account, creating
// and registering the account on first use (terms accepted by
// configuration).
func (s *Service) client(ctx context.Context) (*acme.Client, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	cfg := s.acmeConfig()
	if cfg == nil {
		return nil, errors.New("ACME is not configured")
	}
	var rec accountRecord
	have := false
	if err := st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceACMEAccount, accountID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		have = true
		return json.Unmarshal(res.Data, &rec)
	}); err != nil {
		return nil, err
	}
	var key crypto.Signer
	if have && rec.DirectoryURL == cfg.DirectoryURL {
		plain, err := s.seal.open(rec.SealedKey, "acme_account/"+accountID)
		if err != nil {
			return nil, fmt.Errorf("decrypt account key: %w", err)
		}
		b, _ := pem.Decode(plain)
		if b == nil {
			return nil, errors.New("stored account key is not PEM")
		}
		if key, err = parseKey(b); err != nil {
			return nil, err
		}
	} else {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		key, rec = k, accountRecord{DirectoryURL: cfg.DirectoryURL, Email: cfg.Email}
	}
	client := &acme.Client{Key: key, DirectoryURL: cfg.DirectoryURL, HTTPClient: cfg.HTTPClient, UserAgent: "eridian"}
	if rec.KID != "" {
		client.KID = acme.KeyID(rec.KID)
		return client, nil
	}
	acct := &acme.Account{}
	if cfg.Email != "" {
		acct.Contact = []string{"mailto:" + cfg.Email}
	}
	a, err := client.Register(ctx, acct, acme.AcceptTOS)
	switch {
	case errors.Is(err, acme.ErrAccountAlreadyExists):
		if a, err = client.GetReg(ctx, ""); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	}
	rec.KID = a.URI
	sealed, err := s.seal.seal(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mustPKCS8(key)}), "acme_account/"+accountID)
	if err != nil {
		return nil, err
	}
	rec.SealedKey = sealed
	err = st.Update(ctx, func(tx *store.Tx) error {
		ch := store.Change{Actor: issuerActor, Summary: "ACME account registered", EventData: mustJSON(map[string]any{"directory_url": rec.DirectoryURL})}
		res, err := tx.Get(apiv1.ResourceACMEAccount, accountID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			_, err = tx.Create(apiv1.ResourceACMEAccount, accountID, mustJSON(rec), ch)
			return err
		}
		if err != nil {
			return err
		}
		_, err = tx.Update(apiv1.ResourceACMEAccount, accountID, res.Revision, mustJSON(rec), ch)
		return err
	})
	if err != nil {
		return nil, err
	}
	client.KID = acme.KeyID(rec.KID)
	return client, nil
}

// acmeConfig is the live ACME configuration (nil: off).
func (s *Service) acmeConfig() *ACME {
	if s.opts.LiveACME != nil {
		return s.opts.LiveACME()
	}
	return s.opts.ACME
}

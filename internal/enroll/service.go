package enroll

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// Defaults for Options.
const (
	DefaultCertTTL       = 30 * 24 * time.Hour
	DefaultRotationGrace = time.Hour
)

// Enrollment failure throttling per client address. Tokens carry 256 bits,
// so this only bounds audit noise and wasted work.
const (
	maxEnrollFailures   = 30
	enrollFailureWindow = 15 * time.Minute
)

// Options configure the controller-side Service.
type Options struct {
	Logger *slog.Logger
	// Now is the clock for certificates and invitation expiry. Use the
	// same clock as the store (tests).
	Now func() time.Time
	// CADir holds the cluster CA (ca.key 0600, ca.crt). Required.
	CADir string
	// CertTTL is the lifetime of node and controller certificates
	// (default 30 days). Nodes rotate once two thirds have elapsed.
	CertTTL time.Duration
	// RotationGrace keeps a superseded node certificate valid for this
	// long after rotation, so a node that lost the response can retry with
	// it (default 1h). Revocation ends it immediately.
	RotationGrace time.Duration
	// RejoinAfter and RejoinUntil open the window after a controller
	// restore (internal/backup, restore.json) in which a node may rejoin
	// with a certificate the restored database never saw: a valid
	// CA-issued client certificate for an approved node, issued after
	// RejoinAfter (the backup time) and newer than any certificate on
	// record for that node, is adopted instead of refused. Zero disables.
	RejoinAfter, RejoinUntil time.Time
}

// Service is the controller side of enrollment: invitations, node identity
// records, the cluster CA, certificate issue, rotation and revocation.
type Service struct {
	src   auth.StoreSource
	opts  Options
	log   *slog.Logger
	now   func() time.Time
	ready chan struct{}
	once  sync.Once
	ca    *CA

	mu      sync.Mutex
	srvCert *tls.Certificate

	fails *ipLimiter
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.CertTTL <= 0 {
		opts.CertTTL = DefaultCertTTL
	}
	if opts.RotationGrace <= 0 {
		opts.RotationGrace = DefaultRotationGrace
	}
	s := &Service{src: src, opts: opts, log: opts.Logger, ready: make(chan struct{})}
	s.now = func() time.Time { return opts.Now().UTC() }
	s.fails = newIPLimiter(s.now, maxEnrollFailures, enrollFailureWindow)
	return s
}

// Name implements lifecycle.Service.
func (s *Service) Name() string { return "controller.enroll" }

// Ready is closed once the store is open and the CA is loaded.
func (s *Service) Ready() <-chan struct{} { return s.ready }

// Run waits for the store, loads or creates the cluster CA, then idles until
// ctx ends.
func (s *Service) Run(ctx context.Context) error {
	select {
	case <-s.src.Ready():
	case <-ctx.Done():
		return nil
	}
	if err := s.Start(); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

// Start loads or creates the CA and marks the service ready. Run calls it;
// tests call it directly.
func (s *Service) Start() error {
	var err error
	s.once.Do(func() {
		var ca *CA
		ca, err = LoadOrCreateCA(s.opts.CADir, s.now())
		if err != nil {
			return
		}
		s.ca = ca
		s.log.Info("cluster CA ready", "ca_fingerprint", ca.Pin(), "dir", s.opts.CADir)
		close(s.ready)
	})
	return err
}

// CA returns the cluster CA, or unavailable while starting.
func (s *Service) CA() (*CA, error) {
	select {
	case <-s.ready:
		return s.ca, nil
	default:
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
}

func (s *Service) store() (*store.Store, *CA, error) {
	ca, err := s.CA()
	if err != nil {
		return nil, nil, err
	}
	st := s.src.Store()
	if st == nil {
		return nil, nil, apiv1.NewError(apiv1.CodeUnavailable, "controller is starting")
	}
	return st, ca, nil
}

// ServerTLSConfig is the node listener's TLS configuration: TLS 1.3, a
// controller certificate issued by the cluster CA (renewed in memory), and a
// mandatory client certificate that handlers verify themselves — a
// CA-signed node certificate, or before approval a self-signed one whose key
// is the node's enrolled identity.
func (s *Service) ServerTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		ClientAuth:     tls.RequireAnyClientCert,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return s.serverCertificate() },
	}
}

func (s *Service) serverCertificate() (*tls.Certificate, error) {
	ca, err := s.CA()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if c := s.srvCert; c != nil && now.Before(c.Leaf.NotAfter.Add(-s.opts.CertTTL/3)) {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	leaf, err := ca.issue(key.Public(), ControllerName, true, now, s.opts.CertTTL)
	if err != nil {
		return nil, err
	}
	s.srvCert = &tls.Certificate{Certificate: [][]byte{leaf.Raw, ca.Cert.Raw}, PrivateKey: key, Leaf: leaf}
	return s.srvCert, nil
}

// ---- audit helpers ----

// anonymous is the actor for rejected enrollments (no identity yet).
var anonymous = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "enroll.anonymous"}

func nodeActor(id string) apiv1.Actor { return apiv1.Actor{Kind: apiv1.ActorNode, ID: id} }

func event(typ string, actor apiv1.Actor, subject apiv1.Subject, data map[string]any) apiv1.Event {
	ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor, Subject: subject}
	if data != nil {
		ev.Data, _ = json.Marshal(data)
	}
	return ev
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// audit records an event in its own transaction; failures are logged so a
// rejection stays a rejection even if the audit write fails.
func (s *Service) audit(ctx context.Context, ev apiv1.Event) {
	st := s.src.Store()
	if st == nil {
		return
	}
	if _, err := st.Append(context.WithoutCancel(ctx), ev); err != nil {
		s.log.Error("audit write failed", "type", ev.Type, "err", err)
	}
}

// ---- invitations ----

type invitationRow struct {
	id, label, createdBy, nodeID string
	created, expires, used, rev  int64
}

const invitationCols = `id, label, created_by, created_at, expires_at, used_at, node_id, revoked_at`

func scanInvitation(sc interface{ Scan(...any) error }) (invitationRow, error) {
	var r invitationRow
	err := sc.Scan(&r.id, &r.label, &r.createdBy, &r.created, &r.expires, &r.used, &r.nodeID, &r.rev)
	return r, err
}

func (r invitationRow) doc(now time.Time) apiv1.Invitation {
	inv := apiv1.Invitation{
		Schema: apiv1.SchemaInvitation, ID: r.id, Label: r.label, CreatedBy: r.createdBy,
		CreatedAt: store.FromNanos(r.created), ExpiresAt: store.FromNanos(r.expires), NodeID: r.nodeID,
		State: apiv1.InvitationActive,
	}
	switch {
	case r.used != 0:
		t := store.FromNanos(r.used)
		inv.UsedAt, inv.State = &t, apiv1.InvitationUsed
	case r.rev != 0:
		inv.State = apiv1.InvitationRevoked
	case !now.Before(inv.ExpiresAt):
		inv.State = apiv1.InvitationExpired
	}
	if r.rev != 0 {
		t := store.FromNanos(r.rev)
		inv.RevokedAt = &t
	}
	return inv
}

// CreateInvitation issues a single-use invitation. The returned document is
// the only place the token appears.
func (s *Service) CreateInvitation(ctx context.Context, actor apiv1.Actor, req apiv1.InvitationRequest) (apiv1.Invitation, error) {
	if err := req.Validate(); err != nil {
		return apiv1.Invitation{}, err
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.Invitation{}, apiv1.NewError(apiv1.CodePermissionDenied, "invitations are created by users")
	}
	st, ca, err := s.store()
	if err != nil {
		return apiv1.Invitation{}, err
	}
	secret, err := newSecret()
	if err != nil {
		return apiv1.Invitation{}, err
	}
	id := apiv1.NewID(apiv1.PrefixInvite)
	var inv apiv1.Invitation
	err = st.Update(ctx, func(tx *store.Tx) error {
		now := tx.Now()
		row := invitationRow{id: id, label: req.Label, createdBy: actor.ID, created: store.Nanos(now), expires: store.Nanos(now.Add(req.TTL()))}
		if _, err := tx.Exec(`INSERT INTO enroll_invitations (id, token_hash, label, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
			row.id, secretHash(secret), row.label, row.createdBy, row.created, row.expires); err != nil {
			return err
		}
		inv = row.doc(now)
		_, err := tx.Append(event("invitation.created", actor, apiv1.Subject{Kind: apiv1.ResourceInvitation, ID: id},
			map[string]any{"label": req.Label, "expires_at": inv.ExpiresAt}))
		return err
	})
	if err != nil {
		return apiv1.Invitation{}, err
	}
	inv.Token = Token{Secret: secret, CAPin: ca.Pin()}.String()
	return inv, nil
}

// ListInvitations pages invitations by ID (keyset: after, limit ≤ 1000).
func (s *Service) ListInvitations(ctx context.Context, after string, limit int) ([]apiv1.Invitation, error) {
	st, _, err := s.store()
	if err != nil {
		return nil, err
	}
	limit = pageLimit(limit)
	var out []apiv1.Invitation
	err = st.View(ctx, func(r *store.ReadTx) error {
		rows, err := r.Query(`SELECT `+invitationCols+` FROM enroll_invitations WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		now := s.now()
		for rows.Next() {
			row, err := scanInvitation(rows)
			if err != nil {
				return store.DBError(ctx, err, "list invitations")
			}
			out = append(out, row.doc(now))
		}
		return store.DBError(ctx, rows.Err(), "list invitations")
	})
	return out, err
}

// GetInvitation returns one invitation (never its token).
func (s *Service) GetInvitation(ctx context.Context, id string) (apiv1.Invitation, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixInvite); err != nil {
		return apiv1.Invitation{}, err.(*apiv1.Error).WithField("id")
	}
	st, _, err := s.store()
	if err != nil {
		return apiv1.Invitation{}, err
	}
	var inv apiv1.Invitation
	err = st.View(ctx, func(r *store.ReadTx) error {
		row, err := scanInvitation(r.QueryRow(`SELECT `+invitationCols+` FROM enroll_invitations WHERE id = ?`, id))
		if err == sql.ErrNoRows {
			return apiv1.Errorf(apiv1.CodeNotFound, "invitation %s not found", id)
		}
		if err != nil {
			return store.DBError(ctx, err, "read invitation")
		}
		inv = row.doc(s.now())
		return nil
	})
	return inv, err
}

// CAPin returns the cluster CA fingerprint embedded in invitation tokens.
func (s *Service) CAPin() (string, error) {
	ca, err := s.CA()
	if err != nil {
		return "", err
	}
	return ca.Pin(), nil
}

// RevokeInvitation withdraws an unused invitation. Revoking twice is a
// no-op; a used invitation cannot be revoked (revoke the node instead).
func (s *Service) RevokeInvitation(ctx context.Context, actor apiv1.Actor, id string) (apiv1.Invitation, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixInvite); err != nil {
		return apiv1.Invitation{}, err.(*apiv1.Error).WithField("id")
	}
	st, _, err := s.store()
	if err != nil {
		return apiv1.Invitation{}, err
	}
	var inv apiv1.Invitation
	err = st.Update(ctx, func(tx *store.Tx) error {
		row, err := scanInvitation(tx.QueryRow(`SELECT `+invitationCols+` FROM enroll_invitations WHERE id = ?`, id))
		if err == sql.ErrNoRows {
			return apiv1.Errorf(apiv1.CodeNotFound, "invitation %s not found", id)
		}
		if err != nil {
			return store.DBError(ctx, err, "read invitation")
		}
		switch {
		case row.used != 0:
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "invitation was already used by %s; revoke the node instead", row.nodeID).
				WithDetail("node_id", row.nodeID)
		case row.rev != 0:
			inv = row.doc(tx.Now())
			return nil
		}
		row.rev = store.Nanos(tx.Now())
		if _, err := tx.Exec(`UPDATE enroll_invitations SET revoked_at = ? WHERE id = ?`, row.rev, id); err != nil {
			return err
		}
		inv = row.doc(tx.Now())
		_, err = tx.Append(event("invitation.revoked", actor, apiv1.Subject{Kind: apiv1.ResourceInvitation, ID: id}, nil))
		return err
	})
	return inv, err
}

// ---- nodes ----

func decodeNode(res store.Resource) (apiv1.NodeIdentity, error) {
	var n apiv1.NodeIdentity
	if err := json.Unmarshal(res.Data, &n); err != nil {
		return n, apiv1.Wrap(apiv1.CodeInternal, err, "decode node")
	}
	n.Revision = res.Revision
	return n, nil
}

func loadNode(r *store.ReadTx, id string) (apiv1.NodeIdentity, error) {
	res, err := r.Get(apiv1.ResourceNode, id)
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	return decodeNode(res)
}

// writeNode validates n and stores it at the next revision.
func writeNode(tx *store.Tx, n *apiv1.NodeIdentity, ch store.Change) error {
	expected := n.Revision
	n.Revision = expected + 1
	if err := n.Validate(); err != nil {
		return err
	}
	doc, err := json.Marshal(n)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "encode node")
	}
	if expected == 0 {
		_, err = tx.Create(apiv1.ResourceNode, n.ID, doc, ch)
	} else {
		_, err = tx.Update(apiv1.ResourceNode, n.ID, expected, doc, ch)
	}
	return err
}

// GetNode returns one node.
func (s *Service) GetNode(ctx context.Context, id string) (n apiv1.NodeIdentity, err error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixNode); err != nil {
		return n, err.(*apiv1.Error).WithField("id")
	}
	st, _, err := s.store()
	if err != nil {
		return n, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		n, err = loadNode(r, id)
		return err
	})
	return n, err
}

// ListNodes pages nodes by ID, optionally filtered by membership.
func (s *Service) ListNodes(ctx context.Context, after string, limit int, membership apiv1.MembershipState) ([]apiv1.NodeIdentity, error) {
	st, _, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.NodeIdentity
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.List(apiv1.ResourceNode, after, limit)
		if err != nil {
			return err
		}
		for _, x := range res {
			n, err := decodeNode(x)
			if err != nil {
				return err
			}
			if membership == "" || n.Membership == membership {
				out = append(out, n)
			}
		}
		return nil
	})
	return out, err
}

// Approve admits a pending node after the operator confirmed its key
// fingerprint. Delivery stays held: approval allows replication and cluster
// state, not serving.
func (s *Service) Approve(ctx context.Context, actor apiv1.Actor, id string, expected uint64, fingerprint string) (apiv1.NodeIdentity, error) {
	st, _, err := s.store()
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	var (
		n        apiv1.NodeIdentity
		mismatch bool
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		if n, err = loadNode(&tx.ReadTx, id); err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceNode, id, expected, n.Revision); err != nil {
			return err
		}
		if n.Membership != apiv1.MembershipPending {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node is %s; only pending nodes can be approved", n.Membership).
				WithDetail("membership", string(n.Membership))
		}
		if apiv1.NormalizeFingerprint(fingerprint) != n.Fingerprint {
			mismatch = true
			return apiv1.NewError(apiv1.CodeFailedPrecondition,
				"fingerprint does not match the key this node enrolled with; do not approve it until the identity is confirmed on the host").
				WithField("fingerprint")
		}
		n.Membership = apiv1.MembershipApproved
		if err := writeNode(tx, &n, store.Change{Actor: actor, Summary: "approved after fingerprint confirmation; delivery held",
			EventData: mustJSON(map[string]any{"fingerprint": n.Fingerprint})}); err != nil {
			return err
		}
		_, err := tx.Append(event("node.approved", actor, apiv1.Subject{Kind: apiv1.ResourceNode, ID: id},
			map[string]any{"fingerprint": n.Fingerprint, "delivery": n.Delivery}))
		return err
	})
	if mismatch {
		s.audit(ctx, event("node.approval_rejected", actor, apiv1.Subject{Kind: apiv1.ResourceNode, ID: id},
			map[string]any{"reason": "fingerprint_mismatch"}))
	}
	return n, err
}

// Revoke ends a node's membership: its certificates stop working at once,
// delivery is held, and its keys can never enroll again. Pending nodes can
// be revoked to reject an enrollment.
func (s *Service) Revoke(ctx context.Context, actor apiv1.Actor, id string, expected uint64) (apiv1.NodeIdentity, error) {
	st, _, err := s.store()
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	var n apiv1.NodeIdentity
	err = st.Update(ctx, func(tx *store.Tx) error {
		if n, err = loadNode(&tx.ReadTx, id); err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceNode, id, expected, n.Revision); err != nil {
			return err
		}
		if n.Membership == apiv1.MembershipRevoked || n.Membership == apiv1.MembershipDecommissioned {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node is already %s", n.Membership).
				WithDetail("membership", string(n.Membership))
		}
		prev := n.Membership
		n.Membership, n.Delivery = apiv1.MembershipRevoked, apiv1.DeliveryHeld
		if err := writeNode(tx, &n, store.Change{Actor: actor, Summary: "membership revoked; certificates revoked, delivery held"}); err != nil {
			return err
		}
		now := store.Nanos(tx.Now())
		certs, err := tx.Exec(`UPDATE enroll_certs SET revoked_at = ? WHERE node_id = ? AND revoked_at = 0`, now, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE enroll_keys SET retired_at = ? WHERE node_id = ? AND retired_at = 0`, now, id); err != nil {
			return err
		}
		_, err = tx.Append(event("node.revoked", actor, apiv1.Subject{Kind: apiv1.ResourceNode, ID: id},
			map[string]any{"previous_membership": prev, "certificates_revoked": certs}))
		return err
	})
	return n, err
}

// Decommission permanently removes a node: its certificates are revoked,
// its keys retired (they can never enroll again) and its peer address
// cleared. The node ID is never reused. Delivery must already be held, so
// a serving node is drained and held first; revoked nodes qualify as is.
func (s *Service) Decommission(ctx context.Context, actor apiv1.Actor, id string, expected uint64, reason string) (apiv1.NodeIdentity, error) {
	st, _, err := s.store()
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	var n apiv1.NodeIdentity
	err = st.Update(ctx, func(tx *store.Tx) error {
		if n, err = loadNode(&tx.ReadTx, id); err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceNode, id, expected, n.Revision); err != nil {
			return err
		}
		if n.Membership == apiv1.MembershipDecommissioned {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "node is already decommissioned").
				WithDetail("membership", string(n.Membership))
		}
		if n.Delivery != apiv1.DeliveryHeld {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "node delivery is %s; drain and hold it before decommissioning", n.Delivery).
				WithDetail("delivery", string(n.Delivery))
		}
		prev := n.Membership
		n.Membership, n.Maintenance, n.PeerAddress = apiv1.MembershipDecommissioned, false, ""
		if err := writeNode(tx, &n, store.Change{Actor: actor, Summary: "decommissioned; certificates revoked, keys retired"}); err != nil {
			return err
		}
		now := store.Nanos(tx.Now())
		certs, err := tx.Exec(`UPDATE enroll_certs SET revoked_at = ? WHERE node_id = ? AND revoked_at = 0`, now, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE enroll_keys SET retired_at = ? WHERE node_id = ? AND retired_at = 0`, now, id); err != nil {
			return err
		}
		_, err = tx.Append(event("node.decommissioned", actor, apiv1.Subject{Kind: apiv1.ResourceNode, ID: id},
			map[string]any{"previous_membership": prev, "certificates_revoked": certs, "reason": reason}))
		return err
	})
	return n, err
}

// ---- node-facing operations (mutual TLS) ----

// Peer is an authenticated node-listener caller.
type Peer struct {
	Node apiv1.NodeIdentity
	// Certified is true when the caller presented a valid, unrevoked
	// CA-issued certificate; false when it is identified by key only
	// (before approval, or after its certificate expired).
	Certified   bool
	Fingerprint string // of the presented key
}

type certRow struct {
	nodeID                     string
	notAfter, superseded, revd int64
}

// verifyCert checks leaf against the CA and the issued-certificate table.
func (s *Service) verifyCert(r *store.ReadTx, ca *CA, leaf *x509.Certificate) (string, bool, error) {
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: ca.Pool(), CurrentTime: s.now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return "", false, nil
	}
	var c certRow
	err := r.QueryRow(`SELECT node_id, not_after, superseded_at, revoked_at FROM enroll_certs WHERE serial = ?`, serialHex(leaf)).
		Scan(&c.nodeID, &c.notAfter, &c.superseded, &c.revd)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, store.DBError(r.Context(), err, "read certificate")
	}
	if c.revd != 0 || (c.superseded != 0 && s.now().After(store.FromNanos(c.superseded).Add(s.opts.RotationGrace))) {
		return "", false, nil
	}
	return c.nodeID, true, nil
}

// identify maps a presented client certificate to a node: by valid
// certificate first, otherwise by the enrolled key it carries.
func (s *Service) identify(r *store.ReadTx, ca *CA, leaf *x509.Certificate) (Peer, error) {
	fp, err := Fingerprint(leaf.PublicKey)
	if err != nil {
		return Peer{}, err
	}
	p := Peer{Fingerprint: fp}
	nodeID, ok, err := s.verifyCert(r, ca, leaf)
	if err != nil {
		return p, err
	}
	if ok {
		p.Certified = true
	} else {
		err := r.QueryRow(`SELECT node_id FROM enroll_keys WHERE fingerprint = ?`, fp).Scan(&nodeID)
		if err == sql.ErrNoRows {
			return p, apiv1.NewError(apiv1.CodeUnauthenticated, "unknown node key; enroll with an invitation first")
		}
		if err != nil {
			return p, store.DBError(r.Context(), err, "read node key")
		}
	}
	if p.Node, err = loadNode(r, nodeID); err != nil {
		return p, err
	}
	if !p.Certified && p.Node.Fingerprint != fp && p.Node.Membership == apiv1.MembershipApproved {
		return p, apiv1.NewError(apiv1.CodePermissionDenied, "this key was replaced by certificate rotation")
	}
	return p, nil
}

// AuthenticateNode returns the approved node behind a verified client
// certificate. Later node-listener endpoints (control stream, card 08) use
// it through RequireNode; revocation takes effect on the next call.
func (s *Service) AuthenticateNode(ctx context.Context, leaf *x509.Certificate) (apiv1.NodeIdentity, error) {
	st, ca, err := s.store()
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	if err := s.rejoin(ctx, st, ca, leaf); err != nil {
		return apiv1.NodeIdentity{}, err
	}
	var p Peer
	err = st.View(ctx, func(r *store.ReadTx) error {
		p, err = s.identify(r, ca, leaf)
		return err
	})
	if err != nil {
		return apiv1.NodeIdentity{}, err
	}
	if p.Node.Membership != apiv1.MembershipApproved {
		return apiv1.NodeIdentity{}, apiv1.Errorf(apiv1.CodePermissionDenied, "node is %s", p.Node.Membership).
			WithDetail("membership", string(p.Node.Membership))
	}
	if !p.Certified {
		return apiv1.NodeIdentity{}, apiv1.NewError(apiv1.CodeUnauthenticated, "a valid node certificate is required")
	}
	return p.Node, nil
}

func (s *Service) enrollment(ca *CA, n apiv1.NodeIdentity, cert *x509.Certificate) apiv1.Enrollment {
	e := apiv1.Enrollment{
		Schema: apiv1.SchemaEnrollment, NodeID: n.ID, Fingerprint: n.Fingerprint,
		Membership: n.Membership, Delivery: n.Delivery, CA: string(ca.PEM()),
	}
	if cert != nil {
		na := cert.NotAfter.UTC()
		ra := renewAfter(cert).UTC()
		e.Certificate, e.NotAfter, e.RenewAfter = certPEM(cert), &na, &ra
	}
	return e
}

// renewAfter is when two thirds of the certificate's lifetime have passed.
func renewAfter(c *x509.Certificate) time.Time {
	return c.NotBefore.Add(c.NotAfter.Sub(c.NotBefore) * 2 / 3)
}

// issueCert signs a node certificate for pub and supersedes the node's
// earlier certificates (they stay valid for RotationGrace).
func (s *Service) issueCert(tx *store.Tx, ca *CA, nodeID string, pub crypto.PublicKey, fp string) (*x509.Certificate, error) {
	now := tx.Now()
	cert, err := ca.issue(pub, nodeID, false, now, s.opts.CertTTL)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE enroll_certs SET superseded_at = ? WHERE node_id = ? AND superseded_at = 0 AND revoked_at = 0`,
		store.Nanos(now), nodeID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO enroll_certs (serial, node_id, fingerprint, not_before, not_after, issued_at) VALUES (?, ?, ?, ?, ?, ?)`,
		serialHex(cert), nodeID, fp, store.Nanos(cert.NotBefore), store.Nanos(cert.NotAfter), store.Nanos(now)); err != nil {
		return nil, err
	}
	_, err = tx.Append(event("node.certificate_issued", nodeActor(nodeID), apiv1.Subject{Kind: apiv1.ResourceNode, ID: nodeID},
		map[string]any{"serial": serialHex(cert), "fingerprint": fp, "not_after": cert.NotAfter.UTC()}))
	return cert, err
}

// Enroll registers a new node as pending with delivery held. pub is the key
// of the client certificate presented on the TLS connection. Repeating the
// same enrollment (same key and token, e.g. after a lost response) returns
// the existing record instead of failing.
func (s *Service) Enroll(ctx context.Context, pub crypto.PublicKey, req apiv1.EnrollRequest, clientIP string) (apiv1.Enrollment, bool, error) {
	if d := s.fails.blocked(clientIP); d > 0 {
		return apiv1.Enrollment{}, false, apiv1.NewError(apiv1.CodeResourceExhausted, "too many failed enrollment attempts; try again later").
			WithDetail("retry_after_seconds", retryAfter(d))
	}
	st, ca, err := s.store()
	if err != nil {
		return apiv1.Enrollment{}, false, err
	}
	fp, err := Fingerprint(pub)
	if err != nil {
		return apiv1.Enrollment{}, false, err
	}
	reject := func(reason string, nodeID string, err error) (apiv1.Enrollment, bool, error) {
		s.fails.fail(clientIP)
		data := map[string]any{"reason": reason, "client_ip": clientIP, "fingerprint": fp, "hostname": req.Hostname}
		if nodeID != "" {
			data["node_id"] = nodeID
		}
		s.audit(ctx, event("enroll.rejected", anonymous, apiv1.Subject{Kind: apiv1.ResourceNode, ID: "enrollment"}, data))
		return apiv1.Enrollment{}, false, err
	}
	if err := req.Validate(); err != nil {
		return apiv1.Enrollment{}, false, err
	}
	tok, err := ParseToken(req.Token)
	if err != nil {
		return reject("malformed_token", "", err)
	}
	if tok.CAPin != ca.Pin() {
		return reject("wrong_cluster", "", apiv1.NewError(apiv1.CodePermissionDenied, "invitation was issued by a different cluster"))
	}

	var (
		out      apiv1.Enrollment
		created  bool
		failure  string
		failNode string
	)
	errBad := apiv1.NewError(apiv1.CodePermissionDenied, "invalid, expired or already used invitation")
	err = st.Update(ctx, func(tx *store.Tx) error {
		now := tx.Now()
		inv, err := scanInvitation(tx.QueryRow(`SELECT `+invitationCols+` FROM enroll_invitations WHERE token_hash = ?`, secretHash(tok.Secret)))
		if err == sql.ErrNoRows {
			failure = "unknown_token"
			return errBad
		}
		if err != nil {
			return store.DBError(ctx, err, "read invitation")
		}
		var keyNode, keyInv string
		err = tx.QueryRow(`SELECT node_id, invitation_id FROM enroll_keys WHERE fingerprint = ?`, fp).Scan(&keyNode, &keyInv)
		switch {
		case err == nil:
			n, err := loadNode(&tx.ReadTx, keyNode)
			if err != nil {
				return err
			}
			if keyInv == inv.id && n.Membership != apiv1.MembershipRevoked && n.Membership != apiv1.MembershipDecommissioned {
				out = s.enrollment(ca, n, nil) // retry of the same enrollment
				return nil
			}
			failNode = keyNode
			if n.Membership == apiv1.MembershipRevoked || n.Membership == apiv1.MembershipDecommissioned {
				failure = "revoked_identity"
				return apiv1.Errorf(apiv1.CodePermissionDenied, "this node key belongs to %s node %s; discard the node identity and enroll with a new key", n.Membership, n.ID).
					WithDetail("node_id", n.ID)
			}
			failure = "duplicate_identity"
			return apiv1.Errorf(apiv1.CodeAlreadyExists, "this node key is already enrolled as %s", n.ID).WithDetail("node_id", n.ID)
		case err != sql.ErrNoRows:
			return store.DBError(ctx, err, "read node key")
		}
		switch {
		case inv.rev != 0:
			failure = "revoked_token"
			return errBad
		case inv.used != 0:
			failure = "used_token"
			return errBad
		case !now.Before(store.FromNanos(inv.expires)):
			failure = "expired_token"
			return errBad
		}
		name := req.Name
		if name == "" {
			name = req.Hostname
		}
		n := apiv1.NodeIdentity{
			Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: name, Hostname: req.Hostname,
			Fingerprint: fp, Platform: req.Platform, Roles: req.Roles,
			Membership: apiv1.MembershipPending, Delivery: apiv1.DeliveryHeld,
			Version: req.Version, EnrolledAt: now, EnrollmentDirection: directionOf(inv.label),
		}
		if err := writeNode(tx, &n, store.Change{Actor: nodeActor(n.ID), Summary: "enrolled with invitation " + inv.id + "; awaiting approval",
			EventData: mustJSON(map[string]any{"invitation_id": inv.id, "hostname": n.Hostname, "fingerprint": fp, "client_ip": clientIP})}); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO enroll_keys (fingerprint, node_id, invitation_id, created_at) VALUES (?, ?, ?, ?)`,
			fp, n.ID, inv.id, store.Nanos(now)); err != nil {
			return err
		}
		used, err := tx.Exec(`UPDATE enroll_invitations SET used_at = ?, node_id = ? WHERE id = ? AND used_at = 0 AND revoked_at = 0`,
			store.Nanos(now), n.ID, inv.id)
		if err != nil {
			return err
		}
		if used != 1 {
			failure = "used_token"
			return errBad
		}
		if _, err := tx.Append(event("node.enrolled", nodeActor(n.ID), apiv1.Subject{Kind: apiv1.ResourceNode, ID: n.ID},
			map[string]any{"invitation_id": inv.id, "fingerprint": fp, "membership": n.Membership, "delivery": n.Delivery})); err != nil {
			return err
		}
		if _, err := tx.Append(event("invitation.used", nodeActor(n.ID), apiv1.Subject{Kind: apiv1.ResourceInvitation, ID: inv.id},
			map[string]any{"node_id": n.ID})); err != nil {
			return err
		}
		out, created = s.enrollment(ca, n, nil), true
		return nil
	})
	if err != nil {
		if failure != "" {
			return reject(failure, failNode, err)
		}
		return apiv1.Enrollment{}, false, err
	}
	if created {
		s.log.Info("node enrolled; awaiting approval", "node_id", out.NodeID, "hostname", req.Hostname, "fingerprint", fp)
	}
	return out, created, nil
}

// Status reports a node's enrollment to the node itself. An approved node
// identified by key only (first contact after approval, or after its
// certificate expired) receives a certificate for that key.
func (s *Service) Status(ctx context.Context, leaf *x509.Certificate) (apiv1.Enrollment, error) {
	st, ca, err := s.store()
	if err != nil {
		return apiv1.Enrollment{}, err
	}
	if err := s.rejoin(ctx, st, ca, leaf); err != nil {
		return apiv1.Enrollment{}, err
	}
	var out apiv1.Enrollment
	err = st.Update(ctx, func(tx *store.Tx) error {
		p, err := s.identify(&tx.ReadTx, ca, leaf)
		if err != nil {
			return err
		}
		var cert *x509.Certificate
		if p.Node.Membership == apiv1.MembershipApproved && !p.Certified {
			if cert, err = s.issueCert(tx, ca, p.Node.ID, leaf.PublicKey, p.Fingerprint); err != nil {
				return err
			}
		}
		out = s.enrollment(ca, p.Node, cert)
		return nil
	})
	return out, err
}

// Rotate issues a certificate for the key in a CSR, authenticated by the
// node's current certificate. A new key replaces the node's identity
// fingerprint (same node ID); the old key can never be enrolled again.
func (s *Service) Rotate(ctx context.Context, leaf *x509.Certificate, req apiv1.CertRequest) (apiv1.Enrollment, error) {
	if err := req.Validate(); err != nil {
		return apiv1.Enrollment{}, err
	}
	blk, _ := pem.Decode([]byte(req.CSR))
	if blk == nil || blk.Type != "CERTIFICATE REQUEST" {
		return apiv1.Enrollment{}, apiv1.NewError(apiv1.CodeInvalidArgument, "csr must be a PEM certificate request").WithField("csr")
	}
	csr, err := x509.ParseCertificateRequest(blk.Bytes)
	if err == nil {
		err = csr.CheckSignature()
	}
	if err != nil {
		return apiv1.Enrollment{}, apiv1.NewError(apiv1.CodeInvalidArgument, "csr is malformed or its signature is invalid").WithField("csr")
	}
	newFP, err := Fingerprint(csr.PublicKey)
	if err != nil {
		return apiv1.Enrollment{}, err
	}
	st, ca, err := s.store()
	if err != nil {
		return apiv1.Enrollment{}, err
	}
	if err := s.rejoin(ctx, st, ca, leaf); err != nil {
		return apiv1.Enrollment{}, err
	}
	var out apiv1.Enrollment
	err = st.Update(ctx, func(tx *store.Tx) error {
		p, err := s.identify(&tx.ReadTx, ca, leaf)
		if err != nil {
			return err
		}
		if !p.Certified {
			return apiv1.NewError(apiv1.CodeUnauthenticated, "certificate rotation requires the node's current certificate")
		}
		n := p.Node
		if n.Membership != apiv1.MembershipApproved {
			return apiv1.Errorf(apiv1.CodePermissionDenied, "node is %s", n.Membership).WithDetail("membership", string(n.Membership))
		}
		now := store.Nanos(tx.Now())
		old := n.Fingerprint
		if newFP != old {
			var owner string
			err := tx.QueryRow(`SELECT node_id FROM enroll_keys WHERE fingerprint = ?`, newFP).Scan(&owner)
			if err == nil {
				return apiv1.NewError(apiv1.CodeAlreadyExists, "this key was used before; generate a fresh key").WithField("csr")
			}
			if err != sql.ErrNoRows {
				return store.DBError(ctx, err, "read node key")
			}
			if _, err := tx.Exec(`INSERT INTO enroll_keys (fingerprint, node_id, created_at) VALUES (?, ?, ?)`, newFP, n.ID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE enroll_keys SET retired_at = ? WHERE fingerprint = ?`, now, old); err != nil {
				return err
			}
			n.Fingerprint = newFP
			if err := writeNode(tx, &n, store.Change{Actor: nodeActor(n.ID), Summary: "node key rotated",
				EventData: mustJSON(map[string]any{"previous_fingerprint": old, "fingerprint": newFP})}); err != nil {
				return err
			}
		}
		cert, err := s.issueCert(tx, ca, n.ID, csr.PublicKey, newFP)
		if err != nil {
			return err
		}
		if _, err := tx.Append(event("node.certificate_rotated", nodeActor(n.ID), apiv1.Subject{Kind: apiv1.ResourceNode, ID: n.ID},
			map[string]any{"previous_fingerprint": old, "fingerprint": newFP, "serial": serialHex(cert)})); err != nil {
			return err
		}
		out = s.enrollment(ca, n, cert)
		return nil
	})
	return out, err
}

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return 100
	case n > 1000:
		return 1000
	}
	return n
}

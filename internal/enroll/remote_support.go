package enroll

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// Hooks for Meridian-initiated enrollment (card 22, internal/enroll/remote).

// Invitation returns one invitation (never its token).
func (s *Service) Invitation(ctx context.Context, id string) (apiv1.Invitation, error) {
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

// ControllerCertificate is the controller's CA-issued certificate (the one
// the node listener serves). The controller presents it as a client
// certificate when it connects to a preinstalled agent, which checks it
// against its pinned cluster CA.
func (s *Service) ControllerCertificate() (*tls.Certificate, error) { return s.serverCertificate() }

// VerifyController checks that chain is a controller certificate for
// ControllerName issued directly by a CA certificate in the chain whose key
// fingerprint is pin. Agents use it before they hold the CA certificate.
func VerifyController(chain []*x509.Certificate, pin string, now time.Time) error {
	if len(chain) == 0 {
		return errors.New("controller sent no certificate")
	}
	roots := x509.NewCertPool()
	found := false
	for _, c := range chain[1:] {
		if fp, _ := Fingerprint(c.PublicKey); fp == pin && c.IsCA {
			roots.AddCert(c)
			found = true
		}
	}
	if !found {
		return errors.New("certificate is not issued by the pinned cluster CA")
	}
	_, err := chain[0].Verify(x509.VerifyOptions{
		Roots: roots, DNSName: ControllerName, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return fmt.Errorf("controller certificate rejected: %w", err)
	}
	return nil
}

// EnsureKey creates the node key if none exists yet and returns its
// fingerprint, so an operator can pin a preinstalled agent before it
// enrolls (`meridian identity`). Enroll later reuses the same key.
func (c *Client) EnsureKey() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureLoaded(); err != nil {
		return "", err
	}
	if c.key == nil {
		if err := os.MkdirAll(c.Dir, 0o700); err != nil {
			return "", err
		}
		k, pemKey, err := newKey()
		if err == nil {
			err = writeFileAtomic(c.path(keyFile), pemKey, 0o600)
		}
		if err == nil {
			err = c.setKeyLocked(k)
		}
		if err != nil {
			return "", err
		}
	}
	return Fingerprint(c.key.Public())
}

// IdentityCertificate is a self-signed certificate for the node key. A
// preinstalled agent serves it on its enrollment listener; the controller
// pins the key's fingerprint.
func (c *Client) IdentityCertificate() (*tls.Certificate, error) {
	if _, err := c.EnsureKey(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self, nil
}

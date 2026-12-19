package enroll

import (
	"context"
	"crypto/x509"
	"database/sql"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// rejoin adopts leaf when it is a node certificate this CA issued after the
// backup the database was restored from (see Options.RejoinAfter): the
// restored database lost the record, but the node is still the approved
// node named in the certificate. Adoption records the certificate and its
// key, makes it the node's current identity and audits node.rejoined. Only
// a certificate newer than every one on record for the node is adopted, so
// an older (e.g. superseded, stolen) certificate cannot displace the node's
// newest one. Anything else is left for the normal checks to refuse.
func (s *Service) rejoin(ctx context.Context, st *store.Store, ca *CA, leaf *x509.Certificate) error {
	if leaf == nil || s.opts.RejoinAfter.IsZero() || !s.now().Before(s.opts.RejoinUntil) {
		return nil
	}
	// NotBefore is backdated by clockSkew from the issue time.
	if leaf.NotBefore.Add(clockSkew).Before(s.opts.RejoinAfter) {
		return nil
	}
	nodeID := leaf.Subject.CommonName
	if apiv1.ValidateID(nodeID, apiv1.PrefixNode) != nil {
		return nil
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: ca.Pool(), CurrentTime: s.now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return nil
	}
	serial := serialHex(leaf)
	known := func(r *store.ReadTx) (bool, error) {
		var n int
		if err := r.QueryRow(`SELECT count(*) FROM enroll_certs WHERE serial = ?`, serial).Scan(&n); err != nil {
			return false, store.DBError(r.Context(), err, "read certificate")
		}
		return n > 0, nil
	}
	var seen bool
	if err := st.View(ctx, func(r *store.ReadTx) (err error) { seen, err = known(r); return err }); err != nil || seen {
		return err
	}
	fp, err := Fingerprint(leaf.PublicKey)
	if err != nil {
		return nil
	}
	adopted := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		if seen, err := known(&tx.ReadTx); err != nil || seen {
			return err
		}
		n, err := loadNode(&tx.ReadTx, nodeID)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if n.Membership != apiv1.MembershipApproved {
			return nil
		}
		var newest sql.NullInt64
		if err := tx.QueryRow(`SELECT max(not_before) FROM enroll_certs WHERE node_id = ?`, n.ID).Scan(&newest); err != nil {
			return store.DBError(ctx, err, "read certificates")
		}
		if newest.Valid && store.Nanos(leaf.NotBefore) <= newest.Int64 {
			return nil
		}
		var owner string
		switch err := tx.QueryRow(`SELECT node_id FROM enroll_keys WHERE fingerprint = ?`, fp).Scan(&owner); {
		case err == sql.ErrNoRows:
			if _, err := tx.Exec(`INSERT INTO enroll_keys (fingerprint, node_id, created_at) VALUES (?, ?, ?)`, fp, n.ID, store.Nanos(tx.Now())); err != nil {
				return err
			}
		case err != nil:
			return store.DBError(ctx, err, "read node key")
		case owner != n.ID:
			return nil // key belongs to another node: refuse normally
		}
		now := store.Nanos(tx.Now())
		old := n.Fingerprint
		if old != fp {
			if _, err := tx.Exec(`UPDATE enroll_keys SET retired_at = ? WHERE fingerprint = ? AND retired_at = 0`, now, old); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE enroll_keys SET retired_at = 0 WHERE fingerprint = ?`, fp); err != nil {
				return err
			}
			n.Fingerprint = fp
			if err := writeNode(tx, &n, store.Change{Actor: nodeActor(n.ID), Summary: "node rejoined after controller restore",
				EventData: mustJSON(map[string]any{"previous_fingerprint": old, "fingerprint": fp})}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE enroll_certs SET superseded_at = ? WHERE node_id = ? AND superseded_at = 0 AND revoked_at = 0`, now, n.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO enroll_certs (serial, node_id, fingerprint, not_before, not_after, issued_at) VALUES (?, ?, ?, ?, ?, ?)`,
			serial, n.ID, fp, store.Nanos(leaf.NotBefore), store.Nanos(leaf.NotAfter), store.Nanos(leaf.NotBefore.Add(clockSkew))); err != nil {
			return err
		}
		if _, err := tx.Append(event("node.rejoined", nodeActor(n.ID), apiv1.Subject{Kind: apiv1.ResourceNode, ID: n.ID},
			map[string]any{"serial": serial, "fingerprint": fp, "previous_fingerprint": old, "not_after": leaf.NotAfter.UTC()})); err != nil {
			return err
		}
		adopted = true
		return nil
	})
	if err == nil && adopted {
		s.log.Warn("node rejoined with a certificate unknown to the restored database", "node_id", nodeID, "serial", serial, "fingerprint", fp)
	}
	return err
}

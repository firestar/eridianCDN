package enroll

import (
	"path/filepath"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/store"
)

// TestRejoinAfterRestore models controller replacement from an older
// backup: nodes whose certificates predate the backup keep working, a node
// that rotated afterwards rejoins with its newest certificate (only inside
// the rejoin window), and a node enrolled after the backup must enroll again.
func TestRejoinAfterRestore(t *testing.T) {
	f := newFixture(t)
	approved := func(name string) *Client {
		c := f.client(name)
		e := f.enroll(c, f.invite(time.Hour).Token, name)
		f.approve(e.NodeID)
		if _, err := c.Refresh(f.ctx); err != nil || c.Certificate() == nil {
			t.Fatalf("%s: %v", name, err)
		}
		return c
	}
	a, steady := approved("a"), approved("steady")
	aBefore := a.Certificate()

	// Backup (two copies: with and without a rejoin window).
	backupAt := f.clock.Now()
	snaps := []string{filepath.Join(t.TempDir(), store.FileName), filepath.Join(t.TempDir(), store.FileName)}
	for _, p := range snaps {
		if err := f.st.Snapshot(f.ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	// After the backup: a rotates twice, late enrolls.
	f.clock.Advance(time.Minute)
	if err := a.Rotate(f.ctx); err != nil {
		t.Fatal(err)
	}
	aMid := a.Certificate()
	f.clock.Advance(time.Minute)
	if err := a.Rotate(f.ctx); err != nil {
		t.Fatal(err)
	}
	aNew := a.Certificate()
	late := approved("late")

	restored := func(path string, after, until time.Time) (*Service, *store.Store) {
		st, err := store.Open(f.ctx, path, store.Options{Now: f.clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		svc := New(auth.Static(st), Options{Now: f.clock.Now, CADir: filepath.Join(f.dir, "ca"), RotationGrace: time.Hour,
			RejoinAfter: after, RejoinUntil: until})
		if err := svc.Start(); err != nil {
			t.Fatal(err)
		}
		return svc, st
	}

	// Window closed (or never opened): the rotated node is refused.
	closed, _ := restored(snaps[1], backupAt, backupAt)
	_, err := closed.AuthenticateNode(f.ctx, aNew)
	wantCode(t, err, apiv1.CodeUnauthenticated)

	svc, st := restored(snaps[0], backupAt, f.clock.Now().Add(31*24*time.Hour))
	// Unchanged node: known certificate.
	if n, err := svc.AuthenticateNode(f.ctx, steady.Certificate()); err != nil || n.Name != "steady" {
		t.Fatalf("steady node: %+v %v", n, err)
	}
	// Rotated node rejoins with its newest certificate.
	n, err := svc.AuthenticateNode(f.ctx, aNew)
	if err != nil {
		t.Fatalf("rejoin: %v", err)
	}
	if n.Fingerprint != keyFingerprint(t, a) || n.Membership != apiv1.MembershipApproved || n.Delivery != apiv1.DeliveryHeld {
		t.Fatalf("rejoined node: %+v", n)
	}
	evs, err := st.Events(f.ctx, store.EventQuery{Type: "node.rejoined"})
	if err != nil || len(evs) != 1 || evs[0].Subject.ID != n.ID {
		t.Fatalf("rejoin audit: %+v %v", evs, err)
	}
	// Status (the agent's periodic refresh) works and issues nothing new.
	if e, err := svc.Status(f.ctx, aNew); err != nil || e.Certificate != "" || e.Membership != apiv1.MembershipApproved {
		t.Fatalf("status after rejoin: %+v %v", e, err)
	}
	// An older post-backup certificate cannot displace the newest.
	_, err = svc.AuthenticateNode(f.ctx, aMid)
	wantCode(t, err, apiv1.CodeUnauthenticated)
	// The pre-backup certificate is superseded (grace, then refused).
	f.clock.Advance(2 * time.Hour)
	if _, err := svc.AuthenticateNode(f.ctx, aBefore); err == nil {
		t.Fatal("superseded pre-backup certificate still accepted")
	}
	if _, err := svc.AuthenticateNode(f.ctx, aNew); err != nil {
		t.Fatalf("rejoined certificate after grace: %v", err)
	}
	// Enrolled after the backup: unknown to the restored controller.
	_, err = svc.AuthenticateNode(f.ctx, late.Certificate())
	wantCode(t, err, apiv1.CodeUnauthenticated)
	if len(evs) != 1 {
		t.Fatal("unexpected rejoin events")
	}
}

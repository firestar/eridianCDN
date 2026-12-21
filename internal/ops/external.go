package ops

import (
	"context"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Alerts raised by other controller components (v41: the zone DNS
// reconciler, internal/dnsrecords) go to the same inbox as rule and
// heartbeat alerts: one open alert per key, a new one notified in-app.

// RaiseAlert opens the alert with a.Key (Source, Condition, Severity,
// Subject and Message as given) or touches the open one (occurrences,
// message). A new alert is notified in-app.
func (s *Service) RaiseAlert(ctx context.Context, a apiv1.Alert) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		settings, err := loadSettings(&tx.ReadTx)
		if err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		al, created, err := openAlert(tx, a, tx.Now())
		if err != nil || !created {
			return err
		}
		subject := a.Subject
		_, err = s.notifyLocked(tx, note{kind: apiv1.NotifyAlertOpened, severity: a.Severity, title: a.Message, body: a.Message,
			alertID: al.ID, subject: &subject, delivery: apiv1.DeliveryInApp}, settings, tx.Now())
		return err
	})
}

// ResolveAlert resolves the open alert with key (none open: nothing).
func (s *Service) ResolveAlert(ctx context.Context, key, reason string) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		open, err := queryAlerts(&tx.ReadTx, "WHERE key = ? AND state = 'open'", key)
		if err != nil {
			return err
		}
		for _, a := range open {
			if err := resolveAlert(tx, a.ID, tx.Now(), reason); err != nil {
				return err
			}
		}
		return nil
	})
}

package ops

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// loadSettings reads the settings (defaults, revision 0, while never
// written).
func loadSettings(r *store.ReadTx) (apiv1.OpsSettings, error) {
	res, err := r.Get(apiv1.ResourceOpsSettings, apiv1.OpsSettingsID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.DefaultOpsSettings(), nil
	}
	if err != nil {
		return apiv1.OpsSettings{}, err
	}
	var s apiv1.OpsSettings
	if err := json.Unmarshal(res.Data, &s); err != nil {
		return s, apiv1.Wrap(apiv1.CodeInternal, err, "decode ops settings")
	}
	s.Schema, s.Revision = apiv1.SchemaOpsSettings, res.Revision
	return s, nil
}

// Settings returns the current settings.
func (s *Service) Settings(ctx context.Context) (apiv1.OpsSettings, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.OpsSettings{}, err
	}
	var out apiv1.OpsSettings
	err = st.View(ctx, func(r *store.ReadTx) error {
		out, err = loadSettings(r)
		return err
	})
	out.EmailConfigured = s.EmailConfigured()
	return out, err
}

// PutSettings replaces the settings. expected is the revision the caller
// saw (If-Match; may be omitted only while never written).
func (s *Service) PutSettings(ctx context.Context, actor apiv1.Actor, expected uint64, next apiv1.OpsSettings) (apiv1.OpsSettings, error) {
	if err := next.Validate(); err != nil {
		return apiv1.OpsSettings{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.OpsSettings{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadSettings(&tx.ReadTx)
		if err != nil {
			return err
		}
		if cur.Revision > 0 || expected != 0 {
			if err := apiv1.CheckRevision(apiv1.ResourceOpsSettings, apiv1.OpsSettingsID, expected, cur.Revision); err != nil {
				return err
			}
		}
		now := tx.Now().UTC().Truncate(time.Second)
		next.Schema, next.UpdatedAt, next.UpdatedBy, next.EmailConfigured = apiv1.SchemaOpsSettings, &now, actor.ID, false
		next.Revision = cur.Revision + 1
		data, _ := json.Marshal(next)
		ch := store.Change{Actor: actor, Summary: settingsSummary(cur, next)}
		if cur.Revision == 0 {
			_, err = tx.Create(apiv1.ResourceOpsSettings, apiv1.OpsSettingsID, data, ch)
		} else {
			_, err = tx.Update(apiv1.ResourceOpsSettings, apiv1.OpsSettingsID, cur.Revision, data, ch)
		}
		if err != nil {
			return err
		}
		if cur.AutomationPaused != next.AutomationPaused {
			typ := "automation.resumed"
			if next.AutomationPaused {
				typ = "automation.paused"
			}
			return appendEvent(tx, typ, actor, apiv1.Subject{Kind: apiv1.ResourceOpsSettings, ID: apiv1.OpsSettingsID}, nil)
		}
		return nil
	})
	if apiv1.CodeOf(err) == apiv1.CodeAlreadyExists {
		err = apiv1.Errorf(apiv1.CodeRevisionMismatch, "ops settings changed: reload and retry")
	}
	if err != nil {
		return apiv1.OpsSettings{}, err
	}
	return s.Settings(ctx)
}

func settingsSummary(a, b apiv1.OpsSettings) string {
	var parts []string
	add := func(cond bool, s string) {
		if cond {
			parts = append(parts, s)
		}
	}
	add(a.AutomationPaused != b.AutomationPaused, "automation paused")
	add(a.Heartbeat != b.Heartbeat, "heartbeat alerts")
	add(a.MaxActionsPerHour != b.MaxActionsPerHour, "action rate")
	add(a.MaxEmailsPerHour != b.MaxEmailsPerHour, "email rate")
	add(a.ApprovalTTLSeconds != b.ApprovalTTLSeconds, "approval ttl")
	if len(parts) == 0 {
		return "ops settings saved"
	}
	return "ops settings: " + strings.Join(parts, ", ")
}

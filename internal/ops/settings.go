package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// storedSettings is the stored record: the current settings plus their
// earlier versions (newest first, at most apiv1.MaxVersionHistory).
// Readers decoding only apiv1.OpsSettings ignore the history.
type storedSettings struct {
	apiv1.OpsSettings
	History []apiv1.OpsSettings `json:"history,omitempty"`
}

// loadStored reads the record (defaults, revision 0, while never written).
func loadStored(r *store.ReadTx) (storedSettings, error) {
	res, err := r.Get(apiv1.ResourceOpsSettings, apiv1.OpsSettingsID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return storedSettings{OpsSettings: apiv1.DefaultOpsSettings()}, nil
	}
	if err != nil {
		return storedSettings{}, err
	}
	var s storedSettings
	if err := json.Unmarshal(res.Data, &s); err != nil {
		return s, apiv1.Wrap(apiv1.CodeInternal, err, "decode ops settings")
	}
	s.Schema, s.Revision = apiv1.SchemaOpsSettings, res.Revision
	return s, nil
}

// loadSettings reads the settings (defaults, revision 0, while never
// written).
func loadSettings(r *store.ReadTx) (apiv1.OpsSettings, error) {
	s, err := loadStored(r)
	return s.OpsSettings, err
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

// SettingsHistory returns the earlier versions, newest first.
func (s *Service) SettingsHistory(ctx context.Context) (apiv1.OpsSettingsHistory, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.OpsSettingsHistory{}, err
	}
	var cur storedSettings
	err = st.View(ctx, func(r *store.ReadTx) error {
		cur, err = loadStored(r)
		return err
	})
	out := apiv1.OpsSettingsHistory{Schema: apiv1.SchemaOpsSettingsHistory, Revision: cur.Revision, Versions: cur.History}
	if out.Versions == nil {
		out.Versions = []apiv1.OpsSettings{}
	}
	return out, err
}

// sameSettings reports whether a and b hold the same settings (meta
// fields and notes aside).
func sameSettings(a, b apiv1.OpsSettings) bool {
	strip := func(s apiv1.OpsSettings) apiv1.OpsSettings {
		s.Schema, s.Revision, s.Note, s.UpdatedAt, s.UpdatedBy, s.EmailConfigured = "", 0, "", nil, "", false
		return s
	}
	return strip(a) == strip(b)
}

// PutSettings replaces the settings. expected is the revision the caller
// saw (If-Match; may be omitted only while never written).
func (s *Service) PutSettings(ctx context.Context, actor apiv1.Actor, expected uint64, next apiv1.OpsSettings) (apiv1.OpsSettings, error) {
	if err := next.Validate(); err != nil {
		return apiv1.OpsSettings{}, err
	}
	return s.writeSettings(ctx, actor, expected, func(cur storedSettings) (apiv1.OpsSettings, string, error) {
		return next, settingsSummary(cur.OpsSettings, next), nil
	})
}

// RollbackSettings stores the version with revision rb.Revision (0: the
// built-in defaults) again as a new revision.
func (s *Service) RollbackSettings(ctx context.Context, actor apiv1.Actor, expected uint64, rb apiv1.VersionRollback) (apiv1.OpsSettings, error) {
	if err := rb.Validate(); err != nil {
		return apiv1.OpsSettings{}, err
	}
	return s.writeSettings(ctx, actor, expected, func(cur storedSettings) (apiv1.OpsSettings, string, error) {
		var target *apiv1.OpsSettings
		if rb.Revision == 0 {
			d := apiv1.DefaultOpsSettings()
			target = &d
		}
		for i := range cur.History {
			if target == nil && cur.History[i].Revision == rb.Revision {
				target = &cur.History[i]
			}
		}
		if target == nil {
			return apiv1.OpsSettings{}, "", apiv1.Errorf(apiv1.CodeNotFound, "ops settings revision %d is not in the history", rb.Revision).WithField("revision")
		}
		next := *target
		next.Schema, next.Note = apiv1.SchemaOpsSettings, rb.Note
		if next.Note == "" {
			next.Note = fmt.Sprintf("rollback to r%d", rb.Revision)
		}
		if sameSettings(cur.OpsSettings, next) {
			return next, "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "the current ops settings already equal revision %d", rb.Revision).WithField("revision")
		}
		if err := next.Validate(); err != nil {
			return next, "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "revision %d can no longer be restored: %v", rb.Revision, err).WithField("revision")
		}
		return next, fmt.Sprintf("rollback to r%d: %s", rb.Revision, settingsSummary(cur.OpsSettings, next)), nil
	})
}

// writeSettings runs one conditional change: change maps the stored
// record to the next settings and a summary. The replaced version joins
// the history.
func (s *Service) writeSettings(ctx context.Context, actor apiv1.Actor, expected uint64,
	change func(cur storedSettings) (apiv1.OpsSettings, string, error)) (apiv1.OpsSettings, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.OpsSettings{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, err := loadStored(&tx.ReadTx)
		if err != nil {
			return err
		}
		if cur.Revision > 0 || expected != 0 {
			if err := apiv1.CheckRevision(apiv1.ResourceOpsSettings, apiv1.OpsSettingsID, expected, cur.Revision); err != nil {
				return err
			}
		}
		next, summary, err := change(cur)
		if err != nil {
			return err
		}
		now := tx.Now().UTC().Truncate(time.Second)
		next.Schema, next.UpdatedAt, next.UpdatedBy, next.EmailConfigured = apiv1.SchemaOpsSettings, &now, actor.ID, false
		next.Revision = cur.Revision + 1
		rec := storedSettings{OpsSettings: next, History: cur.History}
		if cur.Revision > 0 {
			prev := cur.OpsSettings
			prev.EmailConfigured = false
			rec.History = apiv1.PushVersion(prev, cur.History)
		}
		data, _ := json.Marshal(rec)
		ch := store.Change{Actor: actor, Summary: summary}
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

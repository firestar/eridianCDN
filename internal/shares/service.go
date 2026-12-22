package shares

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/store"
)

// Reports gives the controller's live view of what nodes report about
// their memberships (control.Service).
type Reports interface {
	ShareReports(nodeID string) (map[string]apiv1.ShareReport, time.Time)
}

// Options configure the controller-side Service.
type Options struct {
	Logger *slog.Logger
	// Reports supplies node reports for member status (nil: always pending).
	Reports Reports
	// Changed is called after every committed write so cluster snapshots
	// are rebuilt at once (control.Service.Notify); the control service
	// also notices writes on its own within a second.
	Changed func()
	// TransferRate gives a share's live receive rate in bytes per second
	// (v25 console; telemetry.Service.ShareRate). nil or !ok: unknown.
	TransferRate func(shareID string) (float64, bool)
	// MovedAt gives when a member last received bytes for a share (v25
	// console stalled transfers; telemetry.Service.ShareMovedAt). nil:
	// stalled counts are left out.
	MovedAt func(nodeID, shareID string) (time.Time, bool)
	// FileOps runs share file uploads and deletes on members (contract
	// v45, control.Service). nil: the file routes answer unavailable.
	FileOps FileOps
	// FileReads lists and reads files on members (contract v46,
	// control.Service). nil: those routes answer unavailable.
	FileReads FileReads
	// UploadLimit is the live cluster setting shares.upload_max_bytes
	// (nil or <= 0: apiv1.DefaultShareUploadMaxBytes).
	UploadLimit func() int64
}

// Service manages shares and memberships on the controller. Every write is
// one store transaction with its audit events; nothing here publishes
// content or touches node delivery state.
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger
	// Running share file lists and downloads, and the member pages lists
	// hold (maxListAnswers); see readlimit.go.
	lists, downloads *slots
	listAnswers      chan struct{}
}

// New returns a Service over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{src: src, opts: opts, log: opts.Logger, lists: newSlots("file lists", maxLists, maxUserLists),
		downloads: newSlots("downloads", maxDownloads, maxUserDownloads), listAnswers: make(chan struct{}, maxListAnswers)}
}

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

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func decodeShare(res store.Resource) (apiv1.Share, error) {
	var sh apiv1.Share
	if err := json.Unmarshal(res.Data, &sh); err != nil {
		return sh, apiv1.Wrap(apiv1.CodeInternal, err, "decode share")
	}
	sh.Revision = res.Revision
	return sh, nil
}

func decodeMember(res store.Resource) (apiv1.ShareMember, error) {
	var m apiv1.ShareMember
	if err := json.Unmarshal(res.Data, &m); err != nil {
		return m, apiv1.Wrap(apiv1.CodeInternal, err, "decode share member")
	}
	m.Revision, m.Status = res.Revision, nil
	return m, nil
}

func loadShare(r *store.ReadTx, id string) (apiv1.Share, error) {
	res, err := r.Get(apiv1.ResourceShare, id)
	if err != nil {
		return apiv1.Share{}, err
	}
	return decodeShare(res)
}

// listAll pages through every live resource of kind starting after after;
// fn returning false stops.
func listAll(r *store.ReadTx, kind apiv1.ResourceKind, after string, fn func(store.Resource) (bool, error)) error {
	for {
		page, err := r.List(kind, after, 1000)
		if err != nil {
			return err
		}
		for _, res := range page {
			more, err := fn(res)
			if err != nil || !more {
				return err
			}
		}
		if len(page) < 1000 {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

func validID(id, prefix, field string) error {
	if err := apiv1.ValidateID(id, prefix); err != nil {
		return err.(*apiv1.Error).WithField(field)
	}
	return nil
}

// ---- shares ----

// checkName refuses a name another share already uses (case-insensitive).
func checkName(r *store.ReadTx, name, self string) error {
	return listAll(r, apiv1.ResourceShare, "", func(res store.Resource) (bool, error) {
		sh, err := decodeShare(res)
		if err != nil {
			return false, err
		}
		if sh.ID != self && strings.EqualFold(sh.Name, name) {
			return false, apiv1.Errorf(apiv1.CodeAlreadyExists, "share name %q is already used by %s", name, sh.ID).
				WithField("name").WithDetail("share_id", sh.ID)
		}
		return true, nil
	})
}

// CreateShare creates an unassigned share.
func (s *Service) CreateShare(ctx context.Context, actor apiv1.Actor, req apiv1.ShareRequest) (apiv1.Share, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.Share{}, err
	}
	sh := apiv1.Share{Schema: apiv1.SchemaShare, ID: apiv1.NewID(apiv1.PrefixShare), Name: req.Name,
		Description: req.Description, Policy: apiv1.DefaultSharePolicy(), Revision: 1}
	if req.Policy != nil {
		sh.Policy = *req.Policy
	}
	if err := sh.Validate(); err != nil {
		return apiv1.Share{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		if err := checkName(&tx.ReadTx, sh.Name, ""); err != nil {
			return err
		}
		if err := checkPlacement(&tx.ReadTx, sh.Policy.Placement, "policy.placement."); err != nil {
			return err
		}
		_, err := tx.Create(apiv1.ResourceShare, sh.ID, mustJSON(sh), store.Change{Actor: actor, Summary: "share created",
			EventData: mustJSON(map[string]any{"name": sh.Name})})
		return err
	})
	return sh, err
}

// GetShare returns share id.
func (s *Service) GetShare(ctx context.Context, id string) (sh apiv1.Share, err error) {
	if err := validID(id, apiv1.PrefixShare, "id"); err != nil {
		return sh, err
	}
	st, err := s.store()
	if err != nil {
		return sh, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		sh, err = loadShare(r, id)
		return err
	})
	return sh, err
}

// ListShares pages shares by ID.
func (s *Service) ListShares(ctx context.Context, after string, limit int) ([]apiv1.Share, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.Share
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.List(apiv1.ResourceShare, after, limit)
		if err != nil {
			return err
		}
		for _, x := range res {
			sh, err := decodeShare(x)
			if err != nil {
				return err
			}
			out = append(out, sh)
		}
		return nil
	})
	return out, err
}

// updateShare applies mutate to share id at revision expected. mutate
// returns the summary and extra events, or "" for no change (no new
// revision).
func (s *Service) updateShare(ctx context.Context, actor apiv1.Actor, id string, expected uint64,
	mutate func(r *store.ReadTx, sh *apiv1.Share) (string, []apiv1.Event, error)) (apiv1.Share, error) {
	if err := validID(id, apiv1.PrefixShare, "id"); err != nil {
		return apiv1.Share{}, err
	}
	st, err := s.store()
	if err != nil {
		return apiv1.Share{}, err
	}
	var sh apiv1.Share
	changed := false
	err = st.Update(ctx, func(tx *store.Tx) error {
		if sh, err = loadShare(&tx.ReadTx, id); err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceShare, id, expected, sh.Revision); err != nil {
			return err
		}
		summary, evs, err := mutate(&tx.ReadTx, &sh)
		if err != nil || summary == "" {
			return err
		}
		changed = true
		sh.Revision = expected + 1
		if err := sh.Validate(); err != nil {
			return err
		}
		if _, err := tx.Update(apiv1.ResourceShare, id, expected, mustJSON(sh), store.Change{Actor: actor, Summary: summary,
			EventData: mustJSON(map[string]any{"name": sh.Name})}); err != nil {
			return err
		}
		for _, ev := range evs {
			ev.Revision = sh.Revision
			if _, err := tx.Append(ev); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && changed {
		s.changed()
	}
	return sh, err
}

// UpdateShare renames, re-describes or re-policies share id. A nil policy
// keeps the current one.
func (s *Service) UpdateShare(ctx context.Context, actor apiv1.Actor, id string, expected uint64, req apiv1.ShareRequest) (apiv1.Share, error) {
	return s.updateShare(ctx, actor, id, expected, func(r *store.ReadTx, sh *apiv1.Share) (string, []apiv1.Event, error) {
		before := mustJSON(sh)
		if !strings.EqualFold(sh.Name, req.Name) {
			if err := checkName(r, req.Name, sh.ID); err != nil {
				return "", nil, err
			}
		}
		sh.Name, sh.Description = req.Name, req.Description
		if req.Policy != nil {
			sh.Policy = *req.Policy
			if err := checkPlacement(r, sh.Policy.Placement, "policy.placement."); err != nil {
				return "", nil, err
			}
		}
		if bytes.Equal(before, mustJSON(sh)) {
			return "", nil, nil
		}
		return "share updated", nil, nil
	})
}

// PauseShare pauses or resumes every member's transfers. Indexing goes on.
func (s *Service) PauseShare(ctx context.Context, actor apiv1.Actor, id string, expected uint64, p apiv1.SharePause) (apiv1.Share, error) {
	return s.updateShare(ctx, actor, id, expected, func(_ *store.ReadTx, sh *apiv1.Share) (string, []apiv1.Event, error) {
		if sh.Paused == p.Paused {
			return "", nil, nil
		}
		sh.Paused, sh.PauseReason = p.Paused, ""
		typ, summary := "share.resumed", "share resumed"
		if p.Paused {
			sh.PauseReason = p.Reason
			typ, summary = "share.paused", "share paused"
		}
		ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor,
			Subject: apiv1.Subject{Kind: apiv1.ResourceShare, ID: sh.ID}, Data: mustJSON(map[string]any{"reason": p.Reason})}
		return summary, []apiv1.Event{ev}, nil
	})
}

// DeleteShare removes a share without members. Remove its members first
// (that stops syncing; files on nodes are never deleted).
func (s *Service) DeleteShare(ctx context.Context, actor apiv1.Actor, id string, expected uint64) error {
	if err := validID(id, apiv1.PrefixShare, "id"); err != nil {
		return err
	}
	st, err := s.store()
	if err != nil {
		return err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceShare, id)
		if err != nil {
			return err
		}
		if err := apiv1.CheckRevision(apiv1.ResourceShare, id, expected, res.Revision); err != nil {
			return err
		}
		n := 0
		if err := listAll(&tx.ReadTx, apiv1.ResourceShareMember, "", func(r store.Resource) (bool, error) {
			if strings.HasSuffix(r.ID, "."+id) {
				n++
			}
			return true, nil
		}); err != nil {
			return err
		}
		if n > 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "share %s still has %d member(s); remove them first", id, n).
				WithDetail("members", strconv.Itoa(n))
		}
		// A published share keeps its services' origin (card 11).
		svcs := 0
		if err := listAll(&tx.ReadTx, apiv1.ResourceService, "", func(r store.Resource) (bool, error) {
			var sv struct {
				Origin apiv1.ServiceOrigin `json:"origin"`
			}
			if json.Unmarshal(r.Data, &sv) == nil && sv.Origin.ShareID == id {
				svcs++
			}
			return true, nil
		}); err != nil {
			return err
		}
		if svcs > 0 {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "share %s is published by %d service(s); unpublish them first", id, svcs).
				WithDetail("services", strconv.Itoa(svcs))
		}
		_, err = tx.Delete(apiv1.ResourceShare, id, expected, store.Change{Actor: actor, Summary: "share deleted"})
		return err
	})
	if err == nil {
		s.changed()
	}
	return err
}

package reach

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

func decodeEnrollment(res store.Resource) (apiv1.ReachEnrollment, error) {
	var e apiv1.ReachEnrollment
	if err := json.Unmarshal(res.Data, &e); err != nil {
		return e, apiv1.Wrap(apiv1.CodeInternal, err, "decode reach enrollment")
	}
	e.Schema, e.Revision = apiv1.SchemaReachEnrollment, res.Revision
	return e, nil
}

func readEnrollments(r *store.ReadTx) ([]apiv1.ReachEnrollment, error) {
	var out []apiv1.ReachEnrollment
	err := listAll(r, apiv1.ResourceReachEnrollment, func(res store.Resource) error {
		if e, err := decodeEnrollment(res); err == nil {
			out = append(out, e)
		}
		return nil
	})
	return out, err
}

func (s *Service) withDial(e apiv1.ReachEnrollment) apiv1.ReachEnrollment {
	if s.opts.Dialer != nil && e.State == apiv1.ReachEnrollDialing {
		if d, ok := s.opts.Dialer.Status("", e.ID); ok {
			e.Dial = d
		}
	}
	if e.Dial.Address == "" {
		e.Dial.Address = e.Address
	}
	return e
}

// CreateEnrollment starts a controller-dialed enrollment: the controller
// dials req.Address until the node there enrolls over the connection, the
// operator cancels or it expires (DefaultEnrollTTL). Invitations are
// created by users (actor).
func (s *Service) CreateEnrollment(ctx context.Context, actor apiv1.Actor, req apiv1.ReachEnroll) (apiv1.ReachEnrollment, error) {
	if err := req.Validate(); err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.ReachEnrollment{}, apiv1.NewError(apiv1.CodePermissionDenied, "enrollments are started by users")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	e := apiv1.ReachEnrollment{Schema: apiv1.SchemaReachEnrollment, ID: apiv1.NewID(apiv1.PrefixReachEnrollment),
		Address: req.Address, Public: req.Public, HostKey: apiv1.NormalizeFingerprint(req.HostKey), Name: req.Name,
		GroupIDs: req.GroupIDs, State: apiv1.ReachEnrollDialing, CreatedAt: now, CreatedBy: actor.ID, UpdatedAt: now,
		ExpiresAt: now.Add(DefaultEnrollTTL), Revision: 1}
	err = st.Update(ctx, func(tx *store.Tx) error {
		all, err := readEnrollments(&tx.ReadTx)
		if err != nil {
			return err
		}
		active := 0
		for _, x := range all {
			if x.State == apiv1.ReachEnrollDialing {
				active++
				if x.Address == e.Address {
					return apiv1.Errorf(apiv1.CodeAlreadyExists, "the controller already dials %s (%s)", x.Address, x.ID).WithDetail("id", x.ID)
				}
			}
		}
		if active >= apiv1.MaxReachEnrollments {
			return apiv1.Errorf(apiv1.CodeResourceExhausted, "at most %d enrollments in progress", apiv1.MaxReachEnrollments)
		}
		for _, g := range e.GroupIDs {
			if _, err := tx.Get(apiv1.ResourceGroup, g); err != nil {
				return err
			}
		}
		data, _ := json.Marshal(e)
		_, err = tx.Create(apiv1.ResourceReachEnrollment, e.ID, data, store.Change{Actor: actor, Summary: "controller dials " + e.Address + " to enroll it"})
		return err
	})
	if err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	s.Kick()
	return s.withDial(e), nil
}

// Enrollments lists controller-dialed enrollments, newest first.
func (s *Service) Enrollments(ctx context.Context) ([]apiv1.ReachEnrollment, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []apiv1.ReachEnrollment
	err = st.View(ctx, func(r *store.ReadTx) error {
		out, err = readEnrollments(r)
		return err
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt) || (out[i].CreatedAt.Equal(out[j].CreatedAt) && out[i].ID > out[j].ID)
	})
	for i := range out {
		out[i] = s.withDial(out[i])
	}
	if out == nil {
		out = []apiv1.ReachEnrollment{}
	}
	return out, nil
}

// Enrollment returns one controller-dialed enrollment.
func (s *Service) Enrollment(ctx context.Context, id string) (apiv1.ReachEnrollment, error) {
	if err := apiv1.ValidateID(id, apiv1.PrefixReachEnrollment); err != nil {
		return apiv1.ReachEnrollment{}, err.(*apiv1.Error).WithField("id")
	}
	st, err := s.store()
	if err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	var e apiv1.ReachEnrollment
	err = st.View(ctx, func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceReachEnrollment, id)
		if err != nil {
			return err
		}
		e, err = decodeEnrollment(res)
		return err
	})
	if err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	return s.withDial(e), nil
}

// CancelEnrollment stops dialing; its invitation is revoked.
func (s *Service) CancelEnrollment(ctx context.Context, actor apiv1.Actor, id string) (apiv1.ReachEnrollment, error) {
	if _, err := s.Enrollment(ctx, id); err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	var inv string
	err := s.setEnrollStateAs(ctx, actor, id, func(e *apiv1.ReachEnrollment) error {
		if e.State != apiv1.ReachEnrollDialing {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "enrollment is %s", e.State)
		}
		e.State, inv = apiv1.ReachEnrollCancelled, e.InvitationID
		return nil
	})
	if err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	s.mu.Lock()
	delete(s.tokens, id)
	s.mu.Unlock()
	if inv != "" && s.opts.Enroll != nil {
		if _, err := s.opts.Enroll.RevokeInvitation(ctx, actor, inv); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			s.opts.Logger.Warn("could not revoke the enrollment's invitation", "id", id, "invitation", inv, "err", err)
		}
	}
	s.Kick()
	return s.Enrollment(ctx, id)
}

var systemActor = apiv1.Actor{Kind: apiv1.ActorSystem, ID: "reach"}

func (s *Service) setEnrollState(ctx context.Context, id string, f func(*apiv1.ReachEnrollment)) error {
	return s.setEnrollStateAs(ctx, systemActor, id, func(e *apiv1.ReachEnrollment) error { f(e); return nil })
}

func (s *Service) setEnrollStateAs(ctx context.Context, actor apiv1.Actor, id string, f func(*apiv1.ReachEnrollment) error) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.Update(ctx, func(tx *store.Tx) error {
		res, err := tx.Get(apiv1.ResourceReachEnrollment, id)
		if err != nil {
			return err
		}
		e, err := decodeEnrollment(res)
		if err != nil {
			return err
		}
		prev := e.State
		if err := f(&e); err != nil {
			return err
		}
		e.UpdatedAt = s.now().UTC().Truncate(time.Second)
		e.Dial = apiv1.ReachDirection{}
		data, _ := json.Marshal(e)
		summary := "reach enrollment " + string(e.State)
		if prev == e.State {
			summary = "reach enrollment updated"
		}
		_, err = tx.Update(apiv1.ResourceReachEnrollment, id, res.Revision, data, store.Change{Actor: actor, Summary: summary})
		return err
	})
}

// Seen records the key an enrollment target presented (Dialer.Seen).
func (s *Service) Seen(id, fingerprint string) {
	e, err := s.Enrollment(context.Background(), id)
	if err != nil || e.Fingerprint == fingerprint {
		return
	}
	if err := s.setEnrollState(context.Background(), id, func(e *apiv1.ReachEnrollment) { e.Fingerprint = fingerprint }); err != nil {
		s.opts.Logger.Warn("could not record the enrollment's node key", "id", id, "err", err)
	}
}

// invitation returns a usable invitation token for enrollment id,
// creating a fresh invitation when none is held (tokens live in memory
// only; after a controller restart the old invitation is revoked).
func (s *Service) invitation(ctx context.Context, id string) (apiv1.ReachInvitation, error) {
	e, err := s.Enrollment(ctx, id)
	if err != nil {
		return apiv1.ReachInvitation{}, err
	}
	if e.State != apiv1.ReachEnrollDialing {
		return apiv1.ReachInvitation{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "enrollment is %s", e.State)
	}
	now := s.now()
	s.mu.Lock()
	held, ok := s.tokens[id]
	s.mu.Unlock()
	if ok && held.invitationID == e.InvitationID && now.Add(time.Minute).Before(held.expires) {
		if inv, err := s.opts.Enroll.Invitation(ctx, held.invitationID); err == nil && inv.State == apiv1.InvitationActive {
			return apiv1.ReachInvitation{Schema: apiv1.SchemaReachInvitation, Token: held.token, Name: e.Name}, nil
		}
	}
	actor := apiv1.Actor{Kind: apiv1.ActorUser, ID: e.CreatedBy}
	if e.InvitationID != "" {
		_, _ = s.opts.Enroll.RevokeInvitation(ctx, actor, e.InvitationID)
	}
	ttl := min(max(e.ExpiresAt.Sub(now), apiv1.MinInvitationTTL), apiv1.MaxInvitationTTL)
	label := enroll.ReachLabelPrefix + e.Address
	if len(label) > 128 {
		label = label[:128]
	}
	inv, err := s.opts.Enroll.CreateInvitation(ctx, actor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest,
		Label: label, ExpiresIn: int64(ttl / time.Second)})
	if err != nil {
		return apiv1.ReachInvitation{}, err
	}
	if err := s.setEnrollState(ctx, id, func(e *apiv1.ReachEnrollment) { e.InvitationID = inv.ID }); err != nil {
		return apiv1.ReachInvitation{}, err
	}
	s.mu.Lock()
	s.tokens[id] = heldToken{invitationID: inv.ID, token: inv.Token, expires: inv.ExpiresAt}
	s.mu.Unlock()
	return apiv1.ReachInvitation{Schema: apiv1.SchemaReachInvitation, Token: inv.Token, Name: e.Name}, nil
}

// enrolled finishes enrollment id once the node enrolled over its
// connection: the node gets a controller_dials record with the address
// dialed and the requested groups.
func (s *Service) enrolled(ctx context.Context, id string, en apiv1.Enrollment) {
	var e apiv1.ReachEnrollment
	err := s.setEnrollState(ctx, id, func(x *apiv1.ReachEnrollment) {
		x.State, x.NodeID, x.Fingerprint = apiv1.ReachEnrollEnrolled, en.NodeID, en.Fingerprint
		e = *x
	})
	if err != nil {
		s.opts.Logger.Error("could not record the enrollment", "id", id, "node_id", en.NodeID, "err", err)
		return
	}
	s.mu.Lock()
	delete(s.tokens, id)
	s.mu.Unlock()
	addr := apiv1.ReachAddress{Role: apiv1.ReachRoleControl, LAN: e.Address}
	if e.Public {
		addr = apiv1.ReachAddress{Role: apiv1.ReachRoleControl, Public: e.Address}
	}
	actor := apiv1.Actor{Kind: apiv1.ActorUser, ID: e.CreatedBy}
	if _, err := s.Put(ctx, actor, apiv1.ReachScopeNode, en.NodeID, 0, apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest,
		Mode: apiv1.ReachControllerDials, Addresses: []apiv1.ReachAddress{addr}}); err != nil && apiv1.CodeOf(err) != apiv1.CodeRevisionMismatch {
		s.opts.Logger.Error("could not record the enrolled server's reach", "node_id", en.NodeID, "err", err)
	}
	if len(e.GroupIDs) > 0 && s.opts.Control != nil && s.opts.Enroll != nil {
		if n, err := s.opts.Enroll.GetNode(ctx, en.NodeID); err == nil {
			groups := slices.Clone(n.GroupIDs)
			for _, g := range e.GroupIDs {
				if !slices.Contains(groups, g) {
					groups = append(groups, g)
				}
			}
			if _, err := s.opts.Control.SetAssignment(ctx, actor, n.ID, n.Revision, apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment,
				SiteID: n.SiteID, GroupIDs: groups}); err != nil {
				s.opts.Logger.Warn("could not add the enrolled server to its groups", "node_id", n.ID, "err", err)
			}
		}
	}
	s.opts.Logger.Info("server enrolled over a controller-opened connection; awaiting approval", "node_id", en.NodeID,
		"address", e.Address, "fingerprint", en.Fingerprint)
	s.Kick()
}

// NodeHandler serves the node routes (base, the controller's node
// listener handler) over controller-opened connections, plus
// GET /node/v1/reach/invitation for enrollment targets; enrollments
// arriving over an enrollment target's connection complete it.
func (s *Service) NodeHandler(base http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /node/v1/reach/invitation", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		t, ok := TargetFrom(r.Context())
		if !ok || t.EnrollID == "" {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeNotFound, "no enrollment is waiting for this server"))
			return
		}
		inv, err := s.invitation(r.Context(), t.EnrollID)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, inv)
	})
	mux.HandleFunc("POST /node/v1/enroll", func(w http.ResponseWriter, r *http.Request) {
		t, ok := TargetFrom(r.Context())
		if !ok || t.EnrollID == "" {
			base.ServeHTTP(w, r)
			return
		}
		rec := &recorder{ResponseWriter: w}
		base.ServeHTTP(rec, r)
		if rec.status == http.StatusOK || rec.status == http.StatusCreated {
			var en apiv1.Enrollment
			if apiv1.Decode(rec.body.Bytes(), apiv1.SchemaEnrollment, &en) == nil {
				s.enrolled(context.WithoutCancel(r.Context()), t.EnrollID, en)
			}
		}
	})
	mux.Handle("/", base)
	return mux
}

// recorder keeps a copy of a response.
type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.body.Len() < 1<<20 {
		r.body.Write(b)
	}
	return r.ResponseWriter.Write(b)
}

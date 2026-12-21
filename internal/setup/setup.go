// Package setup is the first-install wizard (card 14). After the owner
// exists (internal/auth) it names the cluster, joins the first server —
// the agent running in the controller's own process, or an incoming agent
// enrolled with an invitation — waits for the owner to approve that
// server's identity, places the first share on it and then closes setup
// for good.
//
// Progress is stored in the cluster resource (kind "cluster", ID "main");
// invitation, node and share state is always read from internal/enroll and
// internal/shares, so the wizard resumes after reloads, restarts and
// partial failures, and every step can be repeated safely until setup is
// finished. Once finished, every wizard write is refused.
package setup

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/enroll"
	"eridian/internal/shares"
	"eridian/internal/store"
)

// LocalNode is the agent in the controller's own process (single-host
// setup); *enroll.Client implements it.
type LocalNode interface {
	Enroll(ctx context.Context, token string, info enroll.EnrollInfo) (apiv1.Enrollment, error)
	State() (enroll.State, bool)
}

// Options configure the wizard.
type Options struct {
	Logger *slog.Logger
	Enroll *enroll.Service
	Shares *shares.Service
	// Local is the in-process agent's enrollment client; nil when this
	// process runs no node role.
	Local LocalNode
	// LocalInfo describes the in-process node for its enrollment.
	LocalInfo enroll.EnrollInfo
	// NodeListen is controller.node_listen ("" when unset: no node can
	// enroll). PublicURL is controller.public_url.
	NodeListen, PublicURL string
	// Live, when set, returns them as in effect now (card ST5 listen
	// settings); it replaces NodeListen and PublicURL.
	Live func() (nodeListen, publicURL string)
}

// Reach is controller-dialed enrollment (reach.Service, card PD1): a
// first server elsewhere joins over a connection the controller opens to
// its control listener (card PD4).
type Reach interface {
	CreateEnrollment(ctx context.Context, actor apiv1.Actor, req apiv1.ReachEnroll) (apiv1.ReachEnrollment, error)
	Enrollment(ctx context.Context, id string) (apiv1.ReachEnrollment, error)
	CancelEnrollment(ctx context.Context, actor apiv1.Actor, id string) (apiv1.ReachEnrollment, error)
}

// Service implements the wizard on the controller.
type Service struct {
	src  auth.StoreSource
	opts Options
	log  *slog.Logger

	mu    sync.Mutex
	reach Reach
}

// SetReach attaches controller-dialed enrollment (built after the wizard).
func (s *Service) SetReach(r Reach) {
	s.mu.Lock()
	s.reach = r
	s.mu.Unlock()
}

func (s *Service) reachSvc() Reach {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reach
}

// New returns the wizard over src.
func New(src auth.StoreSource, opts Options) *Service {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{src: src, opts: opts, log: opts.Logger}
}

// ErrCompleted refuses wizard writes after setup finished.
var ErrCompleted = apiv1.NewError(apiv1.CodeFailedPrecondition, "first-install setup is already complete; manage the cluster from the console").
	WithDetail("reason", "setup_completed")

var errUnnamed = apiv1.NewError(apiv1.CodeFailedPrecondition, "name the cluster first").WithField("name").
	WithDetail("reason", "cluster_unnamed")

var clusterSubject = apiv1.Subject{Kind: apiv1.ResourceCluster, ID: apiv1.ClusterID}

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

func event(typ string, actor apiv1.Actor, data map[string]any) apiv1.Event {
	ev := apiv1.Event{Type: typ, Source: apiv1.Source{Role: apiv1.RoleController}, Actor: actor, Subject: clusterSubject}
	if data != nil {
		ev.Data, _ = json.Marshal(data)
	}
	return ev
}

func decodeCluster(res store.Resource) (apiv1.Cluster, error) {
	var c apiv1.Cluster
	if err := json.Unmarshal(res.Data, &c); err != nil {
		return c, apiv1.Wrap(apiv1.CodeInternal, err, "decode cluster")
	}
	c.Revision = res.Revision
	return c, nil
}

func readCluster(r *store.ReadTx) (apiv1.Cluster, bool, error) {
	res, err := r.Get(apiv1.ResourceCluster, apiv1.ClusterID)
	if apiv1.CodeOf(err) == apiv1.CodeNotFound {
		return apiv1.Cluster{}, false, nil
	}
	if err != nil {
		return apiv1.Cluster{}, false, err
	}
	c, err := decodeCluster(res)
	return c, err == nil, err
}

// Cluster returns the cluster document; ok is false before it is named.
func (s *Service) Cluster(ctx context.Context) (c apiv1.Cluster, ok bool, err error) {
	st, err := s.store()
	if err != nil {
		return c, false, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		c, ok, err = readCluster(r)
		return err
	})
	return c, ok, err
}

// write applies mutate to the cluster document in one transaction at
// revision expected (0 only to create it). mutate reports whether it
// changed anything; unchanged documents make no revision.
func (s *Service) write(ctx context.Context, actor apiv1.Actor, expected uint64, summary string,
	mutate func(c *apiv1.Cluster, exists bool, now time.Time) (bool, []apiv1.Event, error)) (apiv1.Cluster, error) {
	st, err := s.store()
	if err != nil {
		return apiv1.Cluster{}, err
	}
	var out apiv1.Cluster
	err = st.Update(ctx, func(tx *store.Tx) error {
		c, exists, err := readCluster(&tx.ReadTx)
		if err != nil {
			return err
		}
		if exists && c.Setup.CompletedAt != nil {
			return ErrCompleted
		}
		if err := apiv1.CheckRevision(apiv1.ResourceCluster, apiv1.ClusterID, expected, c.Revision); err != nil && (exists || expected != 0) {
			return err
		}
		if !exists {
			c = apiv1.Cluster{Schema: apiv1.SchemaCluster, ID: apiv1.ClusterID, CreatedAt: tx.Now()}
		}
		changed, evs, err := mutate(&c, exists, tx.Now())
		if err != nil {
			return err
		}
		if !changed {
			out = c
			return nil
		}
		if err := c.Validate(); err != nil {
			return err
		}
		doc, err := json.Marshal(c)
		if err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "encode cluster")
		}
		ch := store.Change{Actor: actor, Summary: summary}
		var rev apiv1.Revision
		if exists {
			rev, err = tx.Update(apiv1.ResourceCluster, apiv1.ClusterID, c.Revision, doc, ch)
		} else {
			rev, err = tx.Create(apiv1.ResourceCluster, apiv1.ClusterID, doc, ch)
		}
		if err != nil {
			return err
		}
		c.Revision = rev.Number
		for _, ev := range evs {
			if _, err := tx.Append(ev); err != nil {
				return err
			}
		}
		out = c
		return nil
	})
	return out, err
}

// NameCluster creates or renames the cluster (wizard step "cluster").
func (s *Service) NameCluster(ctx context.Context, actor apiv1.Actor, expected uint64, req apiv1.ClusterRequest) (apiv1.Cluster, error) {
	if err := req.Validate(); err != nil {
		return apiv1.Cluster{}, err
	}
	return s.write(ctx, actor, expected, "cluster named", func(c *apiv1.Cluster, exists bool, _ time.Time) (bool, []apiv1.Event, error) {
		if exists && c.Name == req.Name {
			return false, nil, nil
		}
		old := c.Name
		c.Name = req.Name
		return true, []apiv1.Event{event("setup.cluster_named", actor, map[string]any{"name": req.Name, "previous": old})}, nil
	})
}

// joined reports whether n still counts as the first server.
func joined(n *apiv1.NodeIdentity) bool {
	return n != nil && (n.Membership == apiv1.MembershipPending || n.Membership == apiv1.MembershipApproved)
}

// Join starts the join step: it issues a fresh invitation (revoking the
// previous unused one) and, in single-host mode, enrolls the in-process
// agent with it at once. A single-host agent that is already enrolled
// with this cluster is adopted instead. Refused while a first server is
// joined; revoke it to start over.
func (s *Service) Join(ctx context.Context, actor apiv1.Actor, expected uint64, req apiv1.SetupJoinRequest, host string) (apiv1.SetupJoin, error) {
	if err := req.Validate(); err != nil {
		return apiv1.SetupJoin{}, err
	}
	w, err := s.Wizard(ctx, host)
	if err != nil {
		return apiv1.SetupJoin{}, err
	}
	switch {
	case w.Cluster == nil:
		return apiv1.SetupJoin{}, errUnnamed
	case w.Completed:
		return apiv1.SetupJoin{}, ErrCompleted
	}
	if err := apiv1.CheckRevision(apiv1.ResourceCluster, apiv1.ClusterID, expected, w.Revision); err != nil {
		return apiv1.SetupJoin{}, err
	}
	if joined(w.Node) {
		return apiv1.SetupJoin{}, apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"server %s (%s) already joined; approve it, or revoke it under Servers to join another", w.Node.Name, w.Node.ID).
			WithDetail("node_id", w.Node.ID).WithDetail("reason", "server_joined")
	}
	if req.Location == apiv1.SetupElsewhere {
		// Card PD4: no node listener needed; the controller dials.
		return s.joinElsewhere(ctx, actor, w, req, host)
	}
	if !w.NodeListener {
		return apiv1.SetupJoin{}, apiv1.NewError(apiv1.CodeFailedPrecondition,
			"controller.node_listen is not configured, so no server can enroll; set it and restart the controller").
			WithDetail("reason", "no_node_listener")
	}
	rev := w.Revision
	if req.Mode == apiv1.SetupSingleHost {
		if !w.LocalNode.Available {
			return apiv1.SetupJoin{}, apiv1.NewError(apiv1.CodeFailedPrecondition, w.LocalNode.Reason).WithField("mode").
				WithDetail("reason", "no_local_agent")
		}
		if w.LocalNode.NodeID != "" {
			// Enrolled before (crash after enrolling, or `eridian enroll`
			// run by hand): adopt it rather than discard its identity, and
			// drop any unused setup invitation nobody will redeem.
			if w.Invitation != nil && w.Invitation.State == apiv1.InvitationActive {
				if _, err := s.opts.Enroll.RevokeInvitation(ctx, actor, w.Invitation.ID); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
					return apiv1.SetupJoin{}, err
				}
			}
			c, err := s.write(ctx, actor, rev, "setup: local server adopted", func(c *apiv1.Cluster, _ bool, _ time.Time) (bool, []apiv1.Event, error) {
				c.Setup.Mode, c.Setup.NodeID = req.Mode, w.LocalNode.NodeID
				return true, []apiv1.Event{event("setup.join_started", actor, map[string]any{"mode": req.Mode, "node_id": w.LocalNode.NodeID})}, nil
			})
			if err != nil {
				return apiv1.SetupJoin{}, err
			}
			return s.joinResult(ctx, c, host, "")
		}
	}
	s.cancelReach(ctx, actor, w.Reach)
	if w.Invitation != nil && w.Invitation.State == apiv1.InvitationActive {
		if _, err := s.opts.Enroll.RevokeInvitation(ctx, actor, w.Invitation.ID); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			return apiv1.SetupJoin{}, err
		}
	}
	label := "First server (setup, incoming)"
	if req.Mode == apiv1.SetupSingleHost {
		label = "First server (setup, single host)"
	}
	inv, err := s.opts.Enroll.CreateInvitation(ctx, actor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: label, ExpiresIn: req.ExpiresIn})
	if err != nil {
		return apiv1.SetupJoin{}, err
	}
	c, err := s.write(ctx, actor, rev, "setup: join invitation issued", func(c *apiv1.Cluster, _ bool, _ time.Time) (bool, []apiv1.Event, error) {
		c.Setup.Mode, c.Setup.InvitationID, c.Setup.NodeID, c.Setup.ReachEnrollmentID = req.Mode, inv.ID, "", ""
		return true, []apiv1.Event{event("setup.join_started", actor, map[string]any{"mode": req.Mode, "invitation_id": inv.ID})}, nil
	})
	if err != nil {
		// Never leave a usable secret behind that nobody has seen.
		if _, rerr := s.opts.Enroll.RevokeInvitation(context.WithoutCancel(ctx), actor, inv.ID); rerr != nil {
			s.log.Warn("could not revoke unused setup invitation", "invitation_id", inv.ID, "err", rerr)
		}
		return apiv1.SetupJoin{}, err
	}
	if req.Mode == apiv1.SetupInvitation {
		return s.joinResult(ctx, c, host, inv.Token)
	}
	info := s.opts.LocalInfo
	if req.Name != "" {
		info.Name = req.Name
	}
	e, err := s.opts.Local.Enroll(ctx, inv.Token, info)
	if err != nil {
		s.log.Warn("single-host enrollment failed", "err", err)
		return apiv1.SetupJoin{}, apiv1.Wrap(apiv1.CodeOf(err), err, "enrolling the agent in this process failed: "+errMessage(err))
	}
	c, err = s.write(ctx, actor, c.Revision, "setup: local server enrolled", func(c *apiv1.Cluster, _ bool, _ time.Time) (bool, []apiv1.Event, error) {
		c.Setup.NodeID = e.NodeID
		return true, nil, nil
	})
	if err != nil {
		return apiv1.SetupJoin{}, err
	}
	s.log.Info("single-host setup: local agent enrolled; awaiting owner approval", "node_id", e.NodeID, "fingerprint", e.Fingerprint)
	return s.joinResult(ctx, c, host, "")
}

func (s *Service) joinResult(ctx context.Context, _ apiv1.Cluster, host, token string) (apiv1.SetupJoin, error) {
	w, err := s.Wizard(ctx, host)
	if err != nil {
		return apiv1.SetupJoin{}, err
	}
	out := apiv1.SetupJoin{Schema: apiv1.SchemaSetupJoin, Wizard: w}
	if token != "" {
		out.Token = token
		for _, c := range commands(&w, token) {
			if c.Purpose == "enroll" {
				out.Commands = append(out.Commands, c)
			}
		}
	}
	return out, nil
}

// joinElsewhere joins a first server off the controller's LAN (card
// PD4): the controller dials the installed server's control listener and
// it enrolls over that connection. No invitation is shown, no node
// listener is needed and the server is never given a controller URL. A
// previous unused invitation or dialing join is withdrawn.
func (s *Service) joinElsewhere(ctx context.Context, actor apiv1.Actor, w apiv1.SetupWizard, req apiv1.SetupJoinRequest, host string) (apiv1.SetupJoin, error) {
	rc := s.reachSvc()
	if rc == nil {
		return apiv1.SetupJoin{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "this controller cannot dial servers").WithField("location")
	}
	if w.Invitation != nil && w.Invitation.State == apiv1.InvitationActive {
		if _, err := s.opts.Enroll.RevokeInvitation(ctx, actor, w.Invitation.ID); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			return apiv1.SetupJoin{}, err
		}
	}
	s.cancelReach(ctx, actor, w.Reach)
	re, err := rc.CreateEnrollment(ctx, actor, apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: req.Address,
		HostKey: req.HostKey, Name: req.Name, Public: req.Public})
	if err != nil {
		return apiv1.SetupJoin{}, err
	}
	c, err := s.write(ctx, actor, w.Revision, "setup: controller dials the first server", func(c *apiv1.Cluster, _ bool, _ time.Time) (bool, []apiv1.Event, error) {
		c.Setup.Mode, c.Setup.InvitationID, c.Setup.NodeID, c.Setup.ReachEnrollmentID = apiv1.SetupInvitation, "", "", re.ID
		return true, []apiv1.Event{event("setup.join_started", actor, map[string]any{"mode": apiv1.SetupInvitation,
			"location": apiv1.SetupElsewhere, "reach_enrollment_id": re.ID, "address": re.Address})}, nil
	})
	if err != nil {
		if _, cerr := rc.CancelEnrollment(context.WithoutCancel(ctx), actor, re.ID); cerr != nil {
			s.log.Warn("could not cancel the unrecorded setup enrollment", "reach_enrollment", re.ID, "err", cerr)
		}
		return apiv1.SetupJoin{}, err
	}
	s.log.Info("setup: the controller dials the first server", "address", re.Address, "reach_enrollment", re.ID)
	return s.joinResult(ctx, c, host, "")
}

// cancelReach stops a setup join the controller still dials.
func (s *Service) cancelReach(ctx context.Context, actor apiv1.Actor, re *apiv1.ReachEnrollment) {
	rc := s.reachSvc()
	if re == nil || rc == nil || re.State != apiv1.ReachEnrollDialing {
		return
	}
	if _, err := rc.CancelEnrollment(ctx, actor, re.ID); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		s.log.Warn("could not cancel the previous setup enrollment", "reach_enrollment", re.ID, "err", err)
	}
}

// CreateShare creates the first share and places it on the approved first
// server. A repeat after a partial failure reuses the share recorded (or
// an unassigned share of the same name) and only fixes the membership.
func (s *Service) CreateShare(ctx context.Context, actor apiv1.Actor, expected uint64, req apiv1.SetupShareRequest, host string) (apiv1.SetupWizard, error) {
	if err := req.Validate(); err != nil {
		return apiv1.SetupWizard{}, err
	}
	w, err := s.Wizard(ctx, host)
	if err != nil {
		return w, err
	}
	switch {
	case w.Cluster == nil:
		return w, errUnnamed
	case w.Completed:
		return w, ErrCompleted
	}
	if err := apiv1.CheckRevision(apiv1.ResourceCluster, apiv1.ClusterID, expected, w.Revision); err != nil {
		return w, err
	}
	if w.Node == nil || w.Node.Membership != apiv1.MembershipApproved {
		return w, apiv1.NewError(apiv1.CodeFailedPrecondition, "approve the first server before adding a share").
			WithDetail("reason", "server_not_approved")
	}
	role := req.Role
	if role == "" {
		role = apiv1.ShareReadWrite
	}
	var shareID string
	if w.Share != nil {
		shareID = w.Share.ID
		if w.Share.Name != req.Name {
			if _, err := s.opts.Shares.UpdateShare(ctx, actor, shareID, w.Share.Revision,
				apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: req.Name, Description: w.Share.Description}); err != nil {
				return w, err
			}
		}
	} else {
		sh, err := s.opts.Shares.CreateShare(ctx, actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: req.Name,
			Description: "First share, created by setup"})
		if apiv1.CodeOf(err) == apiv1.CodeAlreadyExists {
			// A share of this name with no members (e.g. created by an
			// attempt that failed before it was recorded) is adopted.
			id := errDetail(err, "share_id")
			if id == "" {
				return w, err
			}
			ms, _, lerr := s.opts.Shares.ListMembers(ctx, id, "", 1)
			if lerr != nil || len(ms) > 0 {
				return w, err
			}
			sh.ID, err = id, nil
		}
		if err != nil {
			return w, err
		}
		shareID = sh.ID
		if _, err := s.write(ctx, actor, w.Revision, "setup: first share created", func(c *apiv1.Cluster, _ bool, _ time.Time) (bool, []apiv1.Event, error) {
			c.Setup.ShareID = shareID
			return true, []apiv1.Event{event("setup.share_created", actor, map[string]any{"share_id": shareID, "node_id": w.Node.ID})}, nil
		}); err != nil {
			return w, err
		}
	}
	mreq := apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest, Role: role, Path: req.Path}
	m, err := s.opts.Shares.GetMember(ctx, shareID, w.Node.ID)
	switch {
	case apiv1.CodeOf(err) == apiv1.CodeNotFound:
		_, err = s.opts.Shares.PutMember(ctx, actor, shareID, w.Node.ID, 0, mreq)
	case err == nil && (m.Role != role || !samePath(m, req.Path)):
		_, err = s.opts.Shares.PutMember(ctx, actor, shareID, w.Node.ID, m.Revision, mreq)
	}
	if err != nil {
		return s.wizardAfter(ctx, host, err)
	}
	return s.Wizard(ctx, host)
}

// wizardAfter returns the wizard as it is now together with err, so a
// caller sees progress made before the failure.
func (s *Service) wizardAfter(ctx context.Context, host string, err error) (apiv1.SetupWizard, error) {
	w, _ := s.Wizard(ctx, host)
	return w, err
}

func samePath(m apiv1.ShareMember, p string) bool {
	clean, err := apiv1.CleanLocalPath(m.OS, p)
	return err == nil && clean == m.Path
}

// Complete finishes setup. Without skip the first server must be approved
// and hold the first share. An unused join invitation is revoked. After
// this every wizard write answers ErrCompleted.
func (s *Service) Complete(ctx context.Context, actor apiv1.Actor, expected uint64, req apiv1.SetupComplete, host string) (apiv1.SetupWizard, error) {
	if err := apiv1.CheckSchema(req.Schema, apiv1.SchemaSetupComplete); err != nil {
		return apiv1.SetupWizard{}, err
	}
	w, err := s.Wizard(ctx, host)
	if err != nil {
		return w, err
	}
	switch {
	case w.Cluster == nil:
		return w, errUnnamed
	case w.Completed:
		return w, ErrCompleted
	}
	if err := apiv1.CheckRevision(apiv1.ResourceCluster, apiv1.ClusterID, expected, w.Revision); err != nil {
		return w, err
	}
	ready := memberOK(w.Member) && w.Node != nil && w.Node.Membership == apiv1.MembershipApproved
	if !ready && !req.SkipServers {
		return w, apiv1.NewError(apiv1.CodeFailedPrecondition,
			"approve the first server and give it a share, or finish without servers").WithDetail("reason", "steps_incomplete")
	}
	if !ready && w.Invitation != nil && w.Invitation.State == apiv1.InvitationActive {
		if _, err := s.opts.Enroll.RevokeInvitation(ctx, actor, w.Invitation.ID); err != nil && apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
			return w, err
		}
	}
	if _, err := s.write(ctx, actor, w.Revision, "first-install setup finished", func(c *apiv1.Cluster, _ bool, now time.Time) (bool, []apiv1.Event, error) {
		c.Setup.CompletedAt, c.Setup.CompletedBy, c.Setup.SkippedServers = &now, actor.ID, !ready
		return true, []apiv1.Event{event("setup.finished", actor, map[string]any{"skipped_servers": !ready, "node_id": c.Setup.NodeID, "share_id": c.Setup.ShareID})}, nil
	}); err != nil {
		return w, err
	}
	s.log.Info("first-install setup finished", "user_id", actor.ID, "skipped_servers", !ready)
	return s.Wizard(ctx, host)
}

// Wizard derives the wizard's state. host is the request's Host header,
// used to suggest the controller URL nodes should use.
func (s *Service) Wizard(ctx context.Context, host string) (apiv1.SetupWizard, error) {
	nl, _ := s.listen()
	w := apiv1.SetupWizard{Schema: apiv1.SchemaSetupWizard, NodeListener: nl != "", Steps: []apiv1.SetupStep{}}
	c, ok, err := s.Cluster(ctx)
	if err != nil {
		return w, err
	}
	var setup apiv1.ClusterSetup
	if ok {
		w.Cluster, w.Revision, setup = &c, c.Revision, c.Setup
	}
	w.Completed = setup.CompletedAt != nil
	w.ControllerURL = s.controllerURL(host)
	w.LocalNode = s.localNode()
	if pin, err := s.opts.Enroll.CAPin(); err == nil {
		w.CAPin = pin
	}
	if rc := s.reachSvc(); setup.ReachEnrollmentID != "" && rc != nil {
		re, err := rc.Enrollment(ctx, setup.ReachEnrollmentID)
		if err != nil && apiv1.CodeOf(err) != apiv1.CodeNotFound {
			return w, err
		}
		if err == nil {
			w.Reach = &re
		}
	}
	if setup.InvitationID != "" {
		inv, err := s.opts.Enroll.GetInvitation(ctx, setup.InvitationID)
		if err != nil && apiv1.CodeOf(err) != apiv1.CodeNotFound {
			return w, err
		}
		if err == nil {
			inv.Token = ""
			w.Invitation = &inv
		}
	}
	nodeID := setup.NodeID
	if nodeID == "" && w.Reach != nil {
		nodeID = w.Reach.NodeID
	}
	if nodeID == "" && w.Invitation != nil {
		nodeID = w.Invitation.NodeID
	}
	if nodeID != "" {
		n, err := s.opts.Enroll.GetNode(ctx, nodeID)
		if err != nil && apiv1.CodeOf(err) != apiv1.CodeNotFound {
			return w, err
		}
		if err == nil {
			w.Node = &n
		}
	}
	if setup.ShareID != "" {
		sh, err := s.opts.Shares.GetShare(ctx, setup.ShareID)
		if err != nil && apiv1.CodeOf(err) != apiv1.CodeNotFound {
			return w, err
		}
		if err == nil {
			w.Share = &sh
			if w.Node != nil {
				m, err := s.opts.Shares.GetMember(ctx, sh.ID, w.Node.ID)
				if err != nil && apiv1.CodeOf(err) != apiv1.CodeNotFound {
					return w, err
				}
				if err == nil {
					w.Member = &m
				}
			}
		}
	}
	s.steps(&w)
	w.Commands = commands(&w, apiv1.SetupTokenPlaceholder)
	return w, nil
}

// memberOK: the first share is placed and the node has not refused (or
// lost) its folder. A pending report counts: the node may be offline.
func memberOK(m *apiv1.ShareMember) bool {
	if m == nil {
		return false
	}
	return m.Status == nil || (m.Status.State != apiv1.MemberRejected && m.Status.State != apiv1.MemberUnavailable)
}

func (s *Service) steps(w *apiv1.SetupWizard) {
	done := map[apiv1.SetupStepID]bool{
		apiv1.StepOwner:   true, // the wizard is only reachable with an owner session
		apiv1.StepCluster: w.Cluster != nil,
		apiv1.StepJoin:    joined(w.Node),
		apiv1.StepApprove: w.Node != nil && w.Node.Membership == apiv1.MembershipApproved,
		apiv1.StepShare:   memberOK(w.Member) && joined(w.Node),
		apiv1.StepFinish:  w.Completed,
	}
	detail := map[apiv1.SetupStepID]string{}
	if w.Cluster != nil {
		detail[apiv1.StepCluster] = w.Cluster.Name
	}
	switch {
	case w.Node != nil:
		detail[apiv1.StepJoin] = w.Node.Name + " (" + w.Node.ID + "): " + string(w.Node.Membership)
		detail[apiv1.StepApprove] = "fingerprint " + w.Node.Fingerprint
	case w.Reach != nil:
		detail[apiv1.StepJoin] = "controller dials " + w.Reach.Address + ": " + string(w.Reach.State)
	case w.Invitation != nil:
		detail[apiv1.StepJoin] = "invitation " + w.Invitation.ID + " " + string(w.Invitation.State)
	}
	if w.Share != nil {
		d := w.Share.Name
		if w.Member != nil {
			d += " at " + w.Member.Path
			if w.Member.Status != nil {
				d += " (" + string(w.Member.Status.State) + ")"
			}
		}
		detail[apiv1.StepShare] = d
	}
	w.Current = ""
	for _, id := range apiv1.SetupSteps {
		st := apiv1.StepPending
		switch {
		case done[id]:
			st = apiv1.StepDone
		case w.Completed:
			st = apiv1.StepSkipped
		case w.Current == "":
			st, w.Current = apiv1.StepCurrent, id
		}
		w.Steps = append(w.Steps, apiv1.SetupStep{ID: id, State: st, Detail: detail[id]})
	}
	if w.Completed {
		w.Current = apiv1.StepFinish
	}
}

// localNode reports whether single-host setup is possible and which node
// the in-process agent already is, if it is enrolled with this cluster.
func (s *Service) localNode() apiv1.SetupLocalNode {
	switch {
	case s.opts.Local == nil:
		return apiv1.SetupLocalNode{Reason: "this controller runs no agent role; add \"agent\" to roles in its configuration and restart it, or invite a server"}
	case func() bool { nl, _ := s.listen(); return nl == "" }():
		return apiv1.SetupLocalNode{Reason: "controller.node_listen is not configured"}
	}
	out := apiv1.SetupLocalNode{Available: true}
	st, ok := s.opts.Local.State()
	if !ok || st.Membership == apiv1.MembershipRevoked || st.Membership == apiv1.MembershipDecommissioned {
		return out
	}
	if pin, err := s.opts.Enroll.CAPin(); err == nil && pin == st.CAPin {
		out.NodeID = st.NodeID
		return out
	}
	return apiv1.SetupLocalNode{Reason: "the agent in this process is enrolled with another cluster; run `eridian enroll --force` with an invitation from this cluster"}
}

// trimHost strips a port from a Host header value.
func trimHost(h string) string {
	if strings.HasPrefix(h, "[") {
		if i := strings.Index(h, "]"); i > 0 {
			return h[1:i]
		}
	}
	if i := strings.LastIndex(h, ":"); i >= 0 && !strings.Contains(h[:i], ":") {
		return h[:i]
	}
	return h
}

// errMessage is err's user-facing message without wrapped causes.
func errMessage(err error) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error()
}

func errDetail(err error, k string) string {
	var e *apiv1.Error
	if errors.As(err, &e) {
		return e.Details[k]
	}
	return ""
}

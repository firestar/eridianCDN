package remote

import (
	"context"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
)

// fakeReach stands in for reach.Service (card PD1) in this package's
// tests (card PD4): a reach enrollment "dials" the fake host registered
// at the address (the node's control listener), checks the node key
// against the pin and has the node enroll with a fresh invitation, the way
// the real node does over the controller-opened connection. The real
// controller-dialed path is covered end to end in internal/roles/controller.
type fakeReach struct {
	f *fixture

	mu       sync.Mutex
	hosts    map[string]fakeHost
	items    map[string]*apiv1.ReachEnrollment
	reqs     []apiv1.ReachEnroll
	canceled int
}

type fakeHost struct {
	dir  string
	info enroll.EnrollInfo
}

func newFakeReach(f *fixture) *fakeReach {
	return &fakeReach{f: f, hosts: map[string]fakeHost{}, items: map[string]*apiv1.ReachEnrollment{}}
}

// listen registers a node whose control listener is at addr.
func (r *fakeReach) listen(addr, dir string, info enroll.EnrollInfo) {
	r.mu.Lock()
	r.hosts[addr] = fakeHost{dir: dir, info: info}
	r.mu.Unlock()
}

func (r *fakeReach) requests() []apiv1.ReachEnroll {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]apiv1.ReachEnroll(nil), r.reqs...)
}

func (r *fakeReach) CreateEnrollment(_ context.Context, actor apiv1.Actor, req apiv1.ReachEnroll) (apiv1.ReachEnrollment, error) {
	if err := req.Validate(); err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	if actor.Kind != apiv1.ActorUser {
		return apiv1.ReachEnrollment{}, apiv1.NewError(apiv1.CodePermissionDenied, "enrollments are started by users")
	}
	now := time.Now().UTC()
	e := &apiv1.ReachEnrollment{Schema: apiv1.SchemaReachEnrollment, ID: apiv1.NewID(apiv1.PrefixReachEnrollment),
		Address: req.Address, Public: req.Public, HostKey: apiv1.NormalizeFingerprint(req.HostKey), Name: req.Name,
		State: apiv1.ReachEnrollDialing, CreatedAt: now, CreatedBy: actor.ID, UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1}
	r.mu.Lock()
	for _, x := range r.items {
		if x.State == apiv1.ReachEnrollDialing && x.Address == e.Address {
			r.mu.Unlock()
			return apiv1.ReachEnrollment{}, apiv1.Errorf(apiv1.CodeAlreadyExists, "the controller already dials %s (%s)", x.Address, x.ID)
		}
	}
	r.items[e.ID] = e
	r.reqs = append(r.reqs, req)
	out := *e
	r.mu.Unlock()
	go r.dial(e.ID, actor)
	return out, nil
}

func (r *fakeReach) set(id string, f func(*apiv1.ReachEnrollment)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.items[id]; e != nil {
		f(e)
		e.UpdatedAt = time.Now().UTC()
		e.Revision++
	}
}

func (r *fakeReach) dial(id string, actor apiv1.Actor) {
	r.mu.Lock()
	e := *r.items[id]
	host, ok := r.hosts[e.Address]
	r.mu.Unlock()
	if !ok {
		r.set(id, func(x *apiv1.ReachEnrollment) {
			x.Dial.LastError, x.Dial.Failures = "dial tcp "+e.Address+": connection refused", 1
		})
		return
	}
	// The controller-opened connection, simulated through the fixture's
	// node listener.
	c := enroll.NewClient(host.dir, r.f.url, nil)
	fp, err := c.EnsureKey()
	if err != nil {
		r.set(id, func(x *apiv1.ReachEnrollment) { x.Dial.LastError = err.Error() })
		return
	}
	r.set(id, func(x *apiv1.ReachEnrollment) { x.Fingerprint = fp })
	if e.HostKey != "" && fp != e.HostKey {
		r.set(id, func(x *apiv1.ReachEnrollment) {
			x.Dial.LastError = "the server presented a different node key than pinned"
		})
		return
	}
	ctx := context.Background()
	inv, err := r.f.en.CreateInvitation(ctx, actor, apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest,
		Label: enroll.ReachLabelPrefix + e.Address, ExpiresIn: 600})
	if err != nil {
		r.set(id, func(x *apiv1.ReachEnrollment) { x.Dial.LastError = err.Error() })
		return
	}
	r.set(id, func(x *apiv1.ReachEnrollment) { x.InvitationID = inv.ID })
	info := host.info
	if e.Name != "" {
		info.Name = e.Name
	}
	en, err := c.Enroll(ctx, inv.Token, info)
	if err != nil {
		r.set(id, func(x *apiv1.ReachEnrollment) { x.Dial.LastError = err.Error() })
		return
	}
	r.set(id, func(x *apiv1.ReachEnrollment) {
		x.State, x.NodeID, x.Fingerprint = apiv1.ReachEnrollEnrolled, en.NodeID, en.Fingerprint
	})
}

func (r *fakeReach) Enrollment(_ context.Context, id string) (apiv1.ReachEnrollment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.items[id]
	if e == nil {
		return apiv1.ReachEnrollment{}, apiv1.Errorf(apiv1.CodeNotFound, "no reach enrollment %s", id)
	}
	return *e, nil
}

func (r *fakeReach) CancelEnrollment(ctx context.Context, _ apiv1.Actor, id string) (apiv1.ReachEnrollment, error) {
	r.mu.Lock()
	e := r.items[id]
	switch {
	case e == nil:
		r.mu.Unlock()
		return apiv1.ReachEnrollment{}, apiv1.Errorf(apiv1.CodeNotFound, "no reach enrollment %s", id)
	case e.State != apiv1.ReachEnrollDialing:
		r.mu.Unlock()
		return apiv1.ReachEnrollment{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "enrollment is %s", e.State)
	}
	e.State = apiv1.ReachEnrollCancelled
	r.canceled++
	inv := e.InvitationID
	out := *e
	r.mu.Unlock()
	if inv != "" {
		_, _ = r.f.en.RevokeInvitation(ctx, systemActor, inv)
	}
	return out, nil
}

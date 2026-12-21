package setup

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// stubReach records controller-dialed enrollments (reach.Service stand-in).
type stubReach struct {
	mu       sync.Mutex
	items    map[string]*apiv1.ReachEnrollment
	canceled []string
}

func (r *stubReach) CreateEnrollment(_ context.Context, actor apiv1.Actor, req apiv1.ReachEnroll) (apiv1.ReachEnrollment, error) {
	if err := req.Validate(); err != nil {
		return apiv1.ReachEnrollment{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	e := &apiv1.ReachEnrollment{Schema: apiv1.SchemaReachEnrollment, ID: apiv1.NewID(apiv1.PrefixReachEnrollment), Address: req.Address,
		Public: req.Public, HostKey: req.HostKey, Name: req.Name, State: apiv1.ReachEnrollDialing, CreatedAt: now, CreatedBy: actor.ID,
		UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1}
	r.items[e.ID] = e
	return *e, nil
}

func (r *stubReach) Enrollment(_ context.Context, id string) (apiv1.ReachEnrollment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.items[id]; e != nil {
		return *e, nil
	}
	return apiv1.ReachEnrollment{}, apiv1.NewError(apiv1.CodeNotFound, "no such enrollment")
}

func (r *stubReach) CancelEnrollment(_ context.Context, _ apiv1.Actor, id string) (apiv1.ReachEnrollment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.items[id]
	if e == nil || e.State != apiv1.ReachEnrollDialing {
		return apiv1.ReachEnrollment{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "not dialing")
	}
	e.State = apiv1.ReachEnrollCancelled
	r.canceled = append(r.canceled, id)
	return *e, nil
}

// TestJoinElsewhereDialsWithoutNodeListener (card PD4): the first server
// elsewhere joins through a controller-dialed enrollment: no node
// listener, no invitation or token, no controller URL in its commands;
// choosing the LAN afterwards stops dialing.
func TestJoinElsewhereDialsWithoutNodeListener(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, "ca")})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	nodeListen := ""
	s := New(auth.Static(st), Options{Enroll: en, Live: func() (string, string) { return nodeListen, "" }})
	owner := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	c, err := s.NameCluster(ctx, owner, 0, apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "lab"})
	if err != nil {
		t.Fatal(err)
	}
	key := "sha256:" + strings.Repeat("ab", 32)
	req := apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupInvitation, Location: apiv1.SetupElsewhere,
		Address: "203.0.113.9:7405", HostKey: key, Public: true, Name: "fra-1"}
	if _, err := s.Join(ctx, owner, c.Revision, req, "ctl.lan:7400"); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Fatalf("without a reach service: %v", err)
	}
	rc := &stubReach{items: map[string]*apiv1.ReachEnrollment{}}
	s.SetReach(rc)
	j, err := s.Join(ctx, owner, c.Revision, req, "ctl.lan:7400")
	if err != nil {
		t.Fatalf("join elsewhere without a node listener: %v", err)
	}
	w := j.Wizard
	if j.Token != "" || w.Invitation != nil || w.Reach == nil || w.Reach.Address != req.Address || !w.Reach.Public || w.Reach.HostKey != key ||
		w.Cluster.Setup.ReachEnrollmentID != w.Reach.ID || w.NodeListener {
		t.Fatalf("wizard after join elsewhere: %+v token=%q", w, j.Token)
	}
	pin, _ := en.CAPin()
	if w.CAPin != pin || pin == "" {
		t.Fatalf("ca pin %q, want %q", w.CAPin, pin)
	}
	n := 0
	for _, cmd := range w.Commands {
		if cmd.Location != apiv1.SetupElsewhere {
			continue
		}
		n++
		if strings.Contains(cmd.Command, "ctl.lan") || strings.Contains(cmd.Command, "7404") {
			t.Errorf("%s names the controller: %s", cmd.ID, cmd.Command)
		}
		if strings.Contains(cmd.ID, "install") && !strings.Contains(cmd.Command, pin) {
			t.Errorf("%s lacks the CA pin: %s", cmd.ID, cmd.Command)
		}
	}
	if n != 4 {
		t.Fatalf("%d elsewhere commands", n)
	}
	if !strings.Contains(stepDetail(w, apiv1.StepJoin), "controller dials 203.0.113.9:7405") {
		t.Fatalf("join detail: %+v", w.Steps)
	}
	// Switching to the LAN (once a node listener exists) stops dialing.
	nodeListen = "0.0.0.0:7404"
	j2, err := s.Join(ctx, owner, w.Revision, apiv1.SetupJoinRequest{Schema: apiv1.SchemaSetupJoinRequest, Mode: apiv1.SetupInvitation}, "ctl.lan:7400")
	if err != nil {
		t.Fatal(err)
	}
	if j2.Token == "" || j2.Wizard.Reach != nil || j2.Wizard.Cluster.Setup.ReachEnrollmentID != "" || len(rc.canceled) != 1 || rc.canceled[0] != w.Reach.ID {
		t.Fatalf("LAN join after elsewhere: %+v canceled=%v", j2.Wizard.Cluster.Setup, rc.canceled)
	}
}

func stepDetail(w apiv1.SetupWizard, id apiv1.SetupStepID) string {
	for _, s := range w.Steps {
		if s.ID == id {
			return s.Detail
		}
	}
	return ""
}

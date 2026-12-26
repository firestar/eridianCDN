package store

import (
	"context"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// Card B7: a job interrupted by a graceful shutdown goes back to the queue
// without spending its attempt, so a single-attempt job resumes after a
// restart instead of failing in RecoverJobs.
func TestJobReleaseKeepsAttempt(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	s := openT(t, dbPath(t), Options{Now: clk.Now})
	j, _ := s.Enqueue(ctx, JobSpec{Type: "cloud.provision", MaxAttempts: 1})
	c, err := s.Claim(ctx, "w1", time.Minute)
	if err != nil || c == nil || c.Attempts != 1 {
		t.Fatalf("claim %+v %v", c, err)
	}
	wantCode(t, s.Release(ctx, j.ID, "other", "x"), apiv1.CodeConflict)
	if err := s.Release(ctx, j.ID, "w1", "interrupted by controller shutdown"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RecoverJobs(ctx); err != nil || n != 0 {
		t.Fatalf("recover %d %v", n, err)
	}
	got, _ := s.Job(ctx, j.ID)
	if got.State != JobQueued || got.Attempts != 0 || got.LeaseOwner != "" {
		t.Fatalf("after release %+v", got)
	}
	c2, err := s.Claim(ctx, "w2", time.Minute)
	if err != nil || c2 == nil || c2.ID != j.ID || c2.Attempts != 1 {
		t.Fatalf("reclaim %+v %v", c2, err)
	}
}

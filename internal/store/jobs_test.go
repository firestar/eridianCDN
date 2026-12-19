package store

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

func TestJobLifecycle(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	s := openT(t, dbPath(t), Options{Now: clk.Now})

	j, err := s.Enqueue(ctx, JobSpec{Type: "node.install", Payload: json.RawMessage(`{"host":"10.0.0.5"}`), Actor: userActor})
	if err != nil {
		t.Fatal(err)
	}
	if j.State != JobQueued || j.MaxAttempts != defaultMaxAttempts || string(j.Payload) != `{"host":"10.0.0.5"}` {
		t.Fatalf("enqueued %+v", j)
	}
	// Type filter.
	if got, _ := s.Claim(ctx, "w1", time.Minute, "share.sync"); got != nil {
		t.Fatalf("claimed wrong type %+v", got)
	}
	got, err := s.Claim(ctx, "w1", time.Minute, "share.sync", "node.install")
	if err != nil || got == nil || got.ID != j.ID || got.State != JobRunning || got.Attempts != 1 || got.LeaseOwner != "w1" {
		t.Fatalf("claim %+v %v", got, err)
	}
	if again, _ := s.Claim(ctx, "w2", time.Minute); again != nil {
		t.Fatal("running job claimed twice")
	}
	// Only the owner may finish it.
	wantCode(t, s.Complete(ctx, j.ID, "w2", nil), apiv1.CodeConflict)
	wantCode(t, s.Heartbeat(ctx, j.ID, "w1", 0), apiv1.CodeInvalidArgument)
	if err := s.Heartbeat(ctx, j.ID, "w1", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, j.ID, "w1", json.RawMessage(`{"agent":"1.2.3"}`)); err != nil {
		t.Fatal(err)
	}
	done, _ := s.Job(ctx, j.ID)
	if done.State != JobSucceeded || string(done.Result) != `{"agent":"1.2.3"}` || done.LeaseOwner != "" {
		t.Fatalf("completed %+v", done)
	}
	wantCode(t, s.Complete(ctx, j.ID, "w1", nil), apiv1.CodeConflict)

	evs, _ := s.Events(ctx, EventQuery{Subject: apiv1.Subject{Kind: apiv1.ResourceJob, ID: j.ID}})
	if len(evs) != 2 || evs[0].Type != "job.queued" || evs[0].Actor != userActor || evs[1].Type != "job.succeeded" {
		t.Fatalf("job events %+v", evs)
	}
	if strings := string(evs[0].Data); strings != `{"attempts":0,"job_type":"node.install"}` {
		t.Fatalf("job event data %s", strings)
	}
}

func TestJobRetryBackoffAndFailure(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	s := openT(t, dbPath(t), Options{Now: clk.Now})
	j, _ := s.Enqueue(ctx, JobSpec{Type: "share.sync", MaxAttempts: 3})

	c, _ := s.Claim(ctx, "w", time.Minute)
	f, err := s.Fail(ctx, c.ID, "w", "peer unreachable", 0)
	if err != nil || f.State != JobQueued || f.LastError != "peer unreachable" || !f.RunAfter.Equal(clk.Now().Add(time.Second)) {
		t.Fatalf("first failure %+v %v", f, err)
	}
	if c, _ := s.Claim(ctx, "w", time.Minute); c != nil {
		t.Fatal("claimed before backoff elapsed")
	}
	clk.Advance(time.Second)
	c, _ = s.Claim(ctx, "w", time.Minute)
	if c == nil || c.Attempts != 2 {
		t.Fatalf("second claim %+v", c)
	}
	f, _ = s.Fail(ctx, c.ID, "w", "peer unreachable", 0)
	if !f.RunAfter.Equal(clk.Now().Add(2 * time.Second)) {
		t.Fatalf("second backoff run_after %v", f.RunAfter)
	}
	clk.Advance(10 * time.Second)
	c, _ = s.Claim(ctx, "w", time.Minute)
	f, _ = s.Fail(ctx, c.ID, "w", "disk full", 0)
	if f.State != JobFailed || f.Attempts != 3 || f.LastError != "disk full" {
		t.Fatalf("final failure %+v", f)
	}
	evs, _ := s.Events(ctx, EventQuery{Subject: apiv1.Subject{Kind: apiv1.ResourceJob, ID: j.ID}})
	if len(evs) != 2 || evs[1].Type != "job.failed" {
		t.Fatalf("events %+v", evs)
	}
	if backoff(1) != time.Second || backoff(4) != 8*time.Second || backoff(40) != 5*time.Minute {
		t.Fatal("backoff schedule")
	}
}

func TestJobLeaseExpiryAndRecovery(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	s := openT(t, dbPath(t), Options{Now: clk.Now})
	j, _ := s.Enqueue(ctx, JobSpec{Type: "node.install", MaxAttempts: 2})

	c, _ := s.Claim(ctx, "dead-worker", time.Minute)
	clk.Advance(30 * time.Second)
	if c2, _ := s.Claim(ctx, "w2", time.Minute); c2 != nil {
		t.Fatal("claimed before lease expired")
	}
	clk.Advance(31 * time.Second)
	c2, err := s.Claim(ctx, "w2", time.Minute)
	if err != nil || c2 == nil || c2.ID != c.ID || c2.Attempts != 2 || c2.LeaseOwner != "w2" {
		t.Fatalf("reclaim %+v %v", c2, err)
	}
	// The original worker lost the job.
	wantCode(t, s.Heartbeat(ctx, j.ID, "dead-worker", time.Minute), apiv1.CodeConflict)
	if _, err := s.Fail(ctx, j.ID, "dead-worker", "x", 0); apiv1.CodeOf(err) != apiv1.CodeConflict {
		t.Fatalf("stale fail: %v", err)
	}

	// Last attempt's worker also disappears: the job fails rather than
	// looping forever.
	n, err := s.RecoverJobs(ctx)
	if err != nil || n != 1 {
		t.Fatalf("recover %d %v", n, err)
	}
	got, _ := s.Job(ctx, j.ID)
	if got.State != JobFailed || got.LeaseOwner != "" {
		t.Fatalf("after recovery %+v", got)
	}
}

func TestJobDedupeCancelAndValidation(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{})
	a, _ := s.Enqueue(ctx, JobSpec{Type: "share.sync", DedupeKey: "share_a"})
	b, _ := s.Enqueue(ctx, JobSpec{Type: "share.sync", DedupeKey: "share_a"})
	if a.ID != b.ID {
		t.Fatal("dedupe key ignored")
	}
	if err := s.Cancel(ctx, a.ID, userActor); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.Cancel(ctx, a.ID, userActor), apiv1.CodeFailedPrecondition)
	// Key is free again once the job is terminal.
	c, _ := s.Enqueue(ctx, JobSpec{Type: "share.sync", DedupeKey: "share_a"})
	if c.ID == a.ID {
		t.Fatal("terminal job reused for dedupe")
	}
	// Canceling a running job revokes the worker's lease.
	run, _ := s.Claim(ctx, "w", time.Minute)
	if err := s.Cancel(ctx, run.ID, userActor); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.Complete(ctx, run.ID, "w", nil), apiv1.CodeConflict)

	_, err := s.Job(ctx, "job_missing")
	wantCode(t, err, apiv1.CodeNotFound)
	for _, spec := range []JobSpec{{Type: "Bad Type"}, {Type: "a.b", Payload: json.RawMessage(`{`)}, {Type: "a.b", MaxAttempts: -1}} {
		if _, err := s.Enqueue(ctx, spec); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Errorf("enqueue %+v: %v", spec, err)
		}
	}
	if _, err := s.Claim(ctx, "", time.Minute); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Error("empty owner accepted")
	}
}

// TestConcurrentClaims: many workers racing for jobs never get the same one.
func TestConcurrentClaims(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{})
	const jobs = 60
	for range jobs {
		if _, err := s.Enqueue(ctx, JobSpec{Type: "share.sync"}); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			owner := "w" + string(rune('a'+w))
			for {
				j, err := s.Claim(ctx, owner, time.Minute)
				if err != nil {
					t.Error(err)
					return
				}
				if j == nil {
					return
				}
				mu.Lock()
				seen[j.ID]++
				mu.Unlock()
				if err := s.Complete(ctx, j.ID, owner, nil); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if len(seen) != jobs {
		t.Fatalf("%d distinct jobs claimed, want %d", len(seen), jobs)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("job %s claimed %d times", id, n)
		}
	}
	left, _ := s.Jobs(ctx, JobSucceeded, 1000)
	if len(left) != jobs {
		t.Fatalf("%d succeeded", len(left))
	}
}

// TestJobHistoryRetryFailFinal covers the card 37 additions: newest-first
// paging with state/type filters and counts, FailFinal, and Retry with a
// fresh attempt budget that refuses to duplicate active deduplicated work.
func TestJobHistoryRetryFailFinal(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	s := openT(t, dbPath(t), Options{Now: clk.Now})
	var ids []string
	for i, typ := range []string{"ops.action", "ops.email", "cloud.provision", "ops.action"} {
		j, err := s.Enqueue(ctx, JobSpec{Type: typ, DedupeKey: map[bool]string{true: "k"}[i == 0], MaxAttempts: 3})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
		clk.Advance(time.Second)
	}
	all, cursor, err := s.ListJobs(ctx, JobQuery{Limit: 3})
	if err != nil || len(all) != 3 || all[0].ID != ids[3] || all[2].ID != ids[1] || cursor == "" {
		t.Fatalf("page 1 %v %q %v", all, cursor, err)
	}
	rest, cursor, err := s.ListJobs(ctx, JobQuery{Limit: 3, Before: cursor})
	if err != nil || len(rest) != 1 || rest[0].ID != ids[0] || cursor != "" {
		t.Fatalf("page 2 %v %q %v", rest, cursor, err)
	}
	if ops, _, _ := s.ListJobs(ctx, JobQuery{Type: "ops."}); len(ops) != 3 {
		t.Fatalf("prefix filter: %d", len(ops))
	}
	if exact, _, _ := s.ListJobs(ctx, JobQuery{Type: "ops"}); len(exact) != 0 {
		t.Fatal("exact type matched a prefix")
	}
	_, _, err = s.ListJobs(ctx, JobQuery{Before: "x"})
	wantCode(t, err, apiv1.CodeInvalidArgument)

	j, _ := s.Claim(ctx, "w", time.Minute, "ops.action")
	if j == nil || j.ID != ids[0] {
		t.Fatalf("claimed %+v", j)
	}
	_, err = s.Retry(ctx, j.ID, userActor)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	failed, err := s.FailFinal(ctx, j.ID, "w", "refused")
	if err != nil || failed.State != JobFailed || failed.Attempts != 1 || failed.LastError != "refused" {
		t.Fatalf("fail final %+v %v", failed, err)
	}
	counts, err := s.JobCounts(ctx, "ops.")
	if err != nil || counts[JobFailed] != 1 || counts[JobQueued] != 2 {
		t.Fatalf("counts %v %v", counts, err)
	}
	// Another job now holds the dedupe key: retry conflicts.
	other, _ := s.Enqueue(ctx, JobSpec{Type: "ops.action", DedupeKey: "k"})
	_, err = s.Retry(ctx, j.ID, userActor)
	wantCode(t, err, apiv1.CodeConflict)
	if err := s.Cancel(ctx, other.ID, userActor); err != nil {
		t.Fatal(err)
	}
	again, err := s.Retry(ctx, j.ID, userActor)
	if err != nil || again.State != JobQueued || again.Attempts != 0 || again.MaxAttempts != 3 {
		t.Fatalf("retry %+v %v", again, err)
	}
	evs, _ := s.Events(ctx, EventQuery{Type: "job.retried"})
	if len(evs) != 1 || evs[0].Subject.ID != j.ID || evs[0].Actor != userActor {
		t.Fatalf("retried events %+v", evs)
	}
}

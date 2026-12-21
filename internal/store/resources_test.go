package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	apiv1 "eridian/api/v1"
)

var (
	userActor = apiv1.Actor{Kind: apiv1.ActorUser, ID: "usr_0000000000000000000000000g"}
	nodeActor = apiv1.Actor{Kind: apiv1.ActorNode, ID: "node_0000000000000000000000000g"}
)

func TestResourceRevisions(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{})
	k, id := apiv1.ResourceShare, "share_a"

	var rev apiv1.Revision
	err := s.Update(ctx, func(tx *Tx) (err error) {
		rev, err = tx.Create(k, id, []byte(` { "name" : "assets" } `), Change{Actor: userActor, Summary: "create share"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rev.Validate(); err != nil || rev.Number != 1 || rev.Parent != 0 {
		t.Fatalf("create revision %+v: %v", rev, err)
	}

	// Duplicate create.
	err = s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Create(k, id, []byte(`{}`), Change{Actor: userActor})
		return err
	})
	wantCode(t, err, apiv1.CodeAlreadyExists)

	update := func(expected uint64, doc string) (apiv1.Revision, error) {
		var r apiv1.Revision
		err := s.Update(ctx, func(tx *Tx) (err error) {
			r, err = tx.Update(k, id, expected, []byte(doc), Change{Actor: userActor})
			return err
		})
		return r, err
	}
	// No precondition, stale precondition: rejected, nothing written.
	_, err = update(0, `{"name":"x"}`)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = update(7, `{"name":"x"}`)
	wantCode(t, err, apiv1.CodeRevisionMismatch)
	if !errors.Is(err, apiv1.ErrRevisionMismatch) {
		t.Fatal("errors.Is revision mismatch")
	}
	_, err = update(1, `not json`)
	wantCode(t, err, apiv1.CodeInvalidArgument)

	// ETag round trip as an HTTP handler would do it.
	cur, err := s.Get(ctx, k, id)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := apiv1.ParseETag(apiv1.ETag(cur.Revision))
	if err != nil {
		t.Fatal(err)
	}
	rev, err = update(expected, `{"name":"assets-2"}`)
	if err != nil || rev.Number != 2 || rev.Parent != 1 {
		t.Fatalf("update: %+v %v", rev, err)
	}
	cur, _ = s.Get(ctx, k, id)
	if string(cur.Data) != `{"name":"assets-2"}` || cur.Revision != 2 || cur.UpdatedAt.Before(cur.CreatedAt) {
		t.Fatalf("after update %+v", cur)
	}

	// Delete: stale fails, current tombstones.
	del := func(expected uint64) error {
		return s.Update(ctx, func(tx *Tx) error {
			_, err := tx.Delete(k, id, expected, Change{Actor: userActor, Summary: "remove"})
			return err
		})
	}
	wantCode(t, del(1), apiv1.CodeRevisionMismatch)
	if err := del(2); err != nil {
		t.Fatal(err)
	}
	_, err = s.Get(ctx, k, id)
	wantCode(t, err, apiv1.CodeNotFound)
	_, err = update(3, `{}`)
	wantCode(t, err, apiv1.CodeNotFound)
	// IDs are never reused.
	err = s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Create(k, id, []byte(`{}`), Change{Actor: userActor})
		return err
	})
	wantCode(t, err, apiv1.CodeAlreadyExists)

	// History survives deletion.
	var hist []apiv1.Revision
	s.View(ctx, func(r *ReadTx) (err error) {
		hist, err = r.History(k, id)
		return err
	})
	if len(hist) != 3 || hist[0].Summary != "create share" || hist[2].Summary != "remove" {
		t.Fatalf("history %+v", hist)
	}
	for _, h := range hist {
		if err := h.Validate(); err != nil {
			t.Fatalf("history revision %d: %v", h.Number, err)
		}
	}

	// One audit event per committed write, with matching revisions.
	evs, err := s.Events(ctx, EventQuery{Subject: apiv1.Subject{Kind: k, ID: id}})
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for i, ev := range evs {
		types = append(types, ev.Type+"@"+strconv.FormatUint(ev.Revision, 10))
		if ev.Actor != userActor || ev.Source.Role != apiv1.RoleController || ev.Seq == 0 {
			t.Fatalf("event %d: %+v", i, ev)
		}
		if err := ev.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	if got := join(types); got != "share.created@1 share.updated@2 share.deleted@3" {
		t.Fatalf("events %s", got)
	}
}

func join(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += " "
		}
		out += s
	}
	return out
}

func TestResourceValidation(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{})
	cases := []struct {
		kind apiv1.ResourceKind
		id   string
		data string
		ch   Change
	}{
		{"Bad", "x", `{}`, Change{Actor: userActor}},
		{"site", "", `{}`, Change{Actor: userActor}},
		{"site", "a/b", `{}`, Change{Actor: userActor}},
		{"site", "a", ``, Change{Actor: userActor}},
		{"site", "a", `{}`, Change{}},
		{"site", "a", `{}`, Change{Actor: userActor, EventData: []byte(`[1]`)}},
	}
	for i, c := range cases {
		err := s.Update(ctx, func(tx *Tx) error {
			_, err := tx.Create(c.kind, c.id, []byte(c.data), c.ch)
			return err
		})
		if apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Errorf("case %d: %v", i, err)
		}
	}
	// Nothing leaked from the failed transactions.
	evs, _ := s.Events(ctx, EventQuery{})
	if len(evs) != 0 {
		t.Fatalf("failed writes left %d events", len(evs))
	}
}

func TestListPagination(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{})
	err := s.Update(ctx, func(tx *Tx) error {
		for i := range 5 {
			if _, err := tx.Create(apiv1.ResourceNode, "n"+strconv.Itoa(i), []byte(`{}`), Change{Actor: nodeActor}); err != nil {
				return err
			}
		}
		_, err := tx.Delete(apiv1.ResourceNode, "n2", 1, Change{Actor: userActor})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	after := ""
	for {
		var page []Resource
		s.View(ctx, func(r *ReadTx) (err error) {
			page, err = r.List(apiv1.ResourceNode, after, 2)
			return err
		})
		if len(page) == 0 {
			break
		}
		for _, p := range page {
			ids = append(ids, p.ID)
		}
		after = page[len(page)-1].ID
	}
	if got := join(ids); got != "n0 n1 n3 n4" {
		t.Fatalf("list %s", got)
	}
}

// TestTransactionAtomicity: a failing Update leaves no resource, revision,
// event or job behind.
func TestTransactionAtomicity(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{})
	boom := errors.New("boom")
	err := s.Update(ctx, func(tx *Tx) error {
		if _, err := tx.Create(apiv1.ResourceService, "svc_a", []byte(`{}`), Change{Actor: userActor}); err != nil {
			return err
		}
		if _, err := tx.Enqueue(JobSpec{Type: "service.publish"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	if _, err := s.Get(ctx, apiv1.ResourceService, "svc_a"); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("resource survived rollback: %v", err)
	}
	evs, _ := s.Events(ctx, EventQuery{})
	jobs, _ := s.Jobs(ctx, "", 0)
	if len(evs) != 0 || len(jobs) != 0 {
		t.Fatalf("rollback left %d events, %d jobs", len(evs), len(jobs))
	}

	// A panic inside Update also rolls back and the store stays usable.
	func() {
		defer func() { recover() }()
		s.Update(ctx, func(tx *Tx) error {
			tx.Create(apiv1.ResourceService, "svc_b", []byte(`{}`), Change{Actor: userActor})
			panic("writer bug")
		})
	}()
	if _, err := s.Get(ctx, apiv1.ResourceService, "svc_b"); apiv1.CodeOf(err) != apiv1.CodeNotFound {
		t.Fatalf("resource survived panic: %v", err)
	}
	if _, err := s.Enqueue(ctx, JobSpec{Type: "service.publish"}); err != nil {
		t.Fatalf("store unusable after panic: %v", err)
	}
}

// TestConcurrentUpdates runs optimistic read-modify-write loops from many
// goroutines. Every increment must land exactly once: lost updates would
// show as a counter below the number of successful writes.
func TestConcurrentUpdates(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{ReadConns: 8})
	k, id := apiv1.ResourceCluster, "main"
	if err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Create(k, id, []byte(`{"n":0}`), Change{Actor: userActor})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	const workers, perWorker = 12, 20
	var mismatches atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for done := 0; done < perWorker; {
				cur, err := s.Get(ctx, k, id)
				if err != nil {
					errs <- err
					return
				}
				var doc struct{ N int }
				json.Unmarshal(cur.Data, &doc)
				next, _ := json.Marshal(map[string]int{"n": doc.N + 1})
				err = s.Update(ctx, func(tx *Tx) error {
					_, err := tx.Update(k, id, cur.Revision, next, Change{Actor: userActor})
					return err
				})
				switch {
				case err == nil:
					done++
				case errors.Is(err, apiv1.ErrRevisionMismatch):
					mismatches.Add(1)
				default:
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	final, err := s.Get(ctx, k, id)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ N int }
	json.Unmarshal(final.Data, &doc)
	if doc.N != workers*perWorker || final.Revision != workers*perWorker+1 {
		t.Fatalf("n=%d revision=%d, want n=%d revision=%d", doc.N, final.Revision, workers*perWorker, workers*perWorker+1)
	}
	evs, _ := s.Events(ctx, EventQuery{Subject: apiv1.Subject{Kind: k, ID: id}, Limit: 1000})
	if len(evs) != workers*perWorker+1 {
		t.Fatalf("%d events, want %d", len(evs), workers*perWorker+1)
	}
	t.Logf("%d stale writes rejected", mismatches.Load())
}

// TestRecreate: Recreate creates a new ID, refuses a live one and revives
// a deleted one with the next revision (history stays one chain).
func TestRecreate(t *testing.T) {
	ctx := context.Background()
	s := openT(t, dbPath(t), Options{})
	k, id := apiv1.ResourceNodeReach, "node_a"
	recreate := func(doc string) (rev apiv1.Revision, err error) {
		err = s.Update(ctx, func(tx *Tx) (err error) {
			rev, err = tx.Recreate(k, id, []byte(doc), Change{Actor: userActor, Summary: "set"})
			return err
		})
		return rev, err
	}
	if rev, err := recreate(`{"v":1}`); err != nil || rev.Number != 1 {
		t.Fatalf("first: %+v %v", rev, err)
	}
	_, err := recreate(`{"v":2}`)
	wantCode(t, err, apiv1.CodeAlreadyExists)
	if err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Delete(k, id, 1, Change{Actor: userActor, Summary: "reset"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rev, err := recreate(`{"v":3}`)
	if err != nil || rev.Number != 3 || rev.Parent != 2 {
		t.Fatalf("revive: %+v %v", rev, err)
	}
	cur, err := s.Get(ctx, k, id)
	if err != nil || cur.Revision != 3 || string(cur.Data) != `{"v":3}` {
		t.Fatalf("after revive: %+v %v", cur, err)
	}
	var hist []apiv1.Revision
	s.View(ctx, func(r *ReadTx) (err error) {
		hist, err = r.History(k, id)
		return err
	})
	if len(hist) != 3 {
		t.Fatalf("history %+v", hist)
	}
}

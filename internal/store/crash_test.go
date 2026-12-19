package store

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

// Crash tests run a copy of the test binary that writes to the store and
// then dies via os.Exit without closing it (no deferred cleanup, no WAL
// checkpoint), the closest portable stand-in for kill -9 or power loss of
// the process. The parent then reopens the same files.

const crashEnv = "MERIDIAN_STORE_CRASH_HELPER"

func TestCrashHelper(t *testing.T) {
	mode := os.Getenv(crashEnv)
	if mode == "" {
		t.Skip("helper process only")
	}
	ctx := context.Background()
	s, err := Open(ctx, os.Getenv(crashEnv+"_PATH"), Options{})
	if err != nil {
		os.Exit(10)
	}
	switch mode {
	case "commit-then-crash":
		err := s.Update(ctx, func(tx *Tx) error {
			if _, err := tx.Create(apiv1.ResourceSite, "site_committed", []byte(`{"n":1}`), Change{Actor: userActor}); err != nil {
				return err
			}
			_, err := tx.Enqueue(JobSpec{Type: "share.sync"})
			return err
		})
		if err != nil {
			os.Exit(11)
		}
		if j, err := s.Claim(ctx, "crashing-worker", time.Hour); err != nil || j == nil {
			os.Exit(12)
		}
		os.Exit(3)
	case "crash-mid-transaction":
		s.Update(ctx, func(tx *Tx) error {
			for i := range 50 {
				id := "site_partial_" + string(rune('a'+i%26)) + string(rune('a'+i/26))
				if _, err := tx.Create(apiv1.ResourceSite, id, []byte(`{}`), Change{Actor: userActor}); err != nil {
					os.Exit(13)
				}
			}
			if _, err := tx.Enqueue(JobSpec{Type: "share.sync"}); err != nil {
				os.Exit(14)
			}
			os.Exit(3) // die before commit
			return nil
		})
	case "hold-lock":
		os.Stdout.WriteString("locked\n")
		time.Sleep(time.Hour)
	}
	os.Exit(20)
}

func runCrashHelper(t *testing.T, path, mode string) {
	t.Helper()
	if testing.Short() {
		t.Skip("spawns processes")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), crashEnv+"="+mode, crashEnv+"_PATH="+path)
	out, err := cmd.CombinedOutput()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 3 {
		t.Fatalf("helper %s: %v\n%s", mode, err, out)
	}
}

func TestCrashRecovery(t *testing.T) {
	ctx := context.Background()
	path := dbPath(t)
	// Baseline written and closed normally.
	s := openT(t, path, Options{})
	if err := s.Update(ctx, func(tx *Tx) error {
		_, err := tx.Create(apiv1.ResourceCluster, "main", []byte(`{}`), Change{Actor: userActor})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	runCrashHelper(t, path, "commit-then-crash")
	runCrashHelper(t, path, "crash-mid-transaction")

	// The lock died with the process; reopening recovers the WAL.
	s = openT(t, path, Options{})
	if _, err := s.Get(ctx, apiv1.ResourceCluster, "main"); err != nil {
		t.Fatalf("baseline lost: %v", err)
	}
	r, err := s.Get(ctx, apiv1.ResourceSite, "site_committed")
	if err != nil || r.Revision != 1 {
		t.Fatalf("committed write lost: %+v %v", r, err)
	}
	var partial []Resource
	s.View(ctx, func(rt *ReadTx) (err error) {
		partial, err = rt.List(apiv1.ResourceSite, "site_partial", 1000)
		return err
	})
	if len(partial) != 0 {
		t.Fatalf("%d resources from uncommitted transaction survived", len(partial))
	}
	evs, _ := s.Events(ctx, EventQuery{Limit: 1000})
	var types []string
	for i, ev := range evs {
		types = append(types, ev.Type)
		if i > 0 && ev.Seq <= evs[i-1].Seq {
			t.Fatal("event sequence not increasing")
		}
	}
	if got := join(types); got != "cluster.created site.created job.queued" {
		t.Fatalf("events after crash: %s", got)
	}

	// The job claimed by the crashed process is still "running"; startup
	// recovery requeues it and a new worker finishes it.
	jobs, _ := s.Jobs(ctx, JobRunning, 10)
	if len(jobs) != 1 || jobs[0].LeaseOwner != "crashing-worker" {
		t.Fatalf("running jobs after crash %+v", jobs)
	}
	if n, err := s.RecoverJobs(ctx); err != nil || n != 1 {
		t.Fatalf("recover %d %v", n, err)
	}
	j, err := s.Claim(ctx, "w", time.Minute)
	if err != nil || j == nil || j.ID != jobs[0].ID || j.Attempts != 2 {
		t.Fatalf("reclaim %+v %v", j, err)
	}
	if err := s.Complete(ctx, j.ID, "w", nil); err != nil {
		t.Fatal(err)
	}
	all, _ := s.Jobs(ctx, "", 10)
	if len(all) != 1 {
		t.Fatalf("uncommitted job survived: %d jobs", len(all))
	}

	var ok string
	s.w.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&ok)
	if ok != "ok" {
		t.Fatalf("integrity_check: %s", ok)
	}
}

func TestLockHeldByOtherProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes")
	}
	path := dbPath(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), crashEnv+"=hold-lock", crashEnv+"_PATH="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	buf := make([]byte, 7)
	if _, err := io.ReadFull(stdout, buf); err != nil || string(buf) != "locked\n" {
		t.Fatalf("helper did not lock: %q %v", buf, err)
	}
	if _, err := Open(context.Background(), path, Options{}); err != ErrLocked {
		t.Fatalf("open while other process holds lock: %v", err)
	}
	cmd.Process.Kill()
	cmd.Wait()
	s := openT(t, path, Options{})
	s.Close()
}

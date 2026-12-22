package shares

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// readFixture is a share with n read-write members (named m0, m1, ...)
// that are online, active and report no pending work.
type readFixture struct {
	*fixture
	fr  *fakeReads
	sh  apiv1.Share
	ids []string
}

func newReadFixture(t *testing.T, n int, roles ...apiv1.ShareRole) *readFixture {
	t.Helper()
	f := &readFixture{fixture: newFixture(t), fr: &fakeReads{ready: map[string]error{}, files: map[string]map[string]apiv1.ShareFileEntry{},
		data: map[string]string{}, fail: map[string]error{}}}
	f.svc = New(f.svc.src, Options{Reports: f.reports, FileReads: f.fr})
	f.sh = f.share("docs")
	for i := range n {
		name, role := fmt.Sprintf("m%d", i), apiv1.ShareReadWrite
		if i < len(roles) {
			role = roles[i]
		}
		node := f.node(name, "linux", apiv1.MembershipApproved)
		if _, err := f.put(f.sh, node, role, "/srv/"+name, 0); err != nil {
			t.Fatal(err)
		}
		f.fr.ready[node.ID] = nil
		f.reports[node.ID] = map[string]apiv1.ShareReport{f.sh.ID: {ShareID: f.sh.ID, State: apiv1.MemberActive}}
		f.ids = append(f.ids, node.ID)
	}
	return f
}

func (f *readFixture) policy(t *testing.T, change func(*apiv1.SharePolicy)) {
	t.Helper()
	pol := f.sh.Policy
	change(&pol)
	sh, err := f.svc.UpdateShare(f.ctx, f.actor, f.sh.ID, f.sh.Revision, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: f.sh.Name, Policy: &pol})
	if err != nil {
		t.Fatal(err)
	}
	f.sh = sh
}

func (f *readFixture) v(n uint64) apiv1.VersionVector { return apiv1.VersionVector{f.ids[0]: n} }

// TestFindFileAsksEveryMember: the newest version is found on whichever of
// 100 members holds it.
func TestFindFileAsksEveryMember(t *testing.T) {
	f := newReadFixture(t, 100)
	f.policy(t, func(p *apiv1.SharePolicy) { p.Placement = &apiv1.SharePlacement{Copies: 1} })
	rs, _, err := f.svc.readers(f.ctx, f.sh.ID)
	if err != nil {
		t.Fatal(err)
	}
	first, late := rs[0].m.NodeID, rs[80].m.NodeID
	f.fr.put(first, "doc", "old", f.v(1))
	f.fr.put(late, "doc", "newer", f.v(2))
	f.fr.put(late, "only", "x", f.v(1))
	for p, size := range map[string]int64{"doc": 5, "only": 1} {
		d, err := f.svc.OpenFile(f.ctx, f.actor, f.sh.ID, p, 0)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if d.File.Size != size || d.Member != late {
			t.Errorf("%s: %d bytes from %s, want %d from %s", p, d.File.Size, d.Member, size, late)
		}
		d.Close()
	}
}

// TestListIncompleteMember: a member that hides a local edit, or is
// outside its transfer window, does not answer for the whole share.
func TestListIncompleteMember(t *testing.T) {
	names := func(l apiv1.ShareFileList) string {
		var ps []string
		for _, i := range l.Items {
			ps = append(ps, i.Path)
		}
		return strings.Join(ps, " ")
	}
	t.Run("receive-only edit", func(t *testing.T) {
		// m0 only sends, so receive-only m1 is the member asked first; its
		// local edit of a hides the share's version.
		f := newReadFixture(t, 2, apiv1.ShareSendOnly, apiv1.ShareReceiveOnly)
		f.fr.put(f.ids[0], "a", "1", f.v(1))
		f.fr.put(f.ids[0], "b", "2", f.v(1))
		f.fr.put(f.ids[1], "a", "", nil)
		f.fr.put(f.ids[1], "b", "2", f.v(1))
		l, err := f.svc.ListFiles(f.ctx, f.actor, f.sh.ID, "", "", 10)
		if err != nil || (names(l) != "a b" || l.Partial || len(l.Members) != 2) {
			t.Fatalf("incomplete list without saying so: %q %+v %v", names(l), l, err)
		}
	})
	t.Run("outside the window", func(t *testing.T) {
		f := newReadFixture(t, 2)
		f.policy(t, func(p *apiv1.SharePolicy) { p.Schedule = apiv1.ShareSchedule{Mode: apiv1.ScheduleManual} })
		rs, _, err := f.svc.readers(f.ctx, f.sh.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.fr.put(rs[1].m.NodeID, "new", "1", f.v(1))
		l, err := f.svc.ListFiles(f.ctx, f.actor, f.sh.ID, "", "", 10)
		if err != nil || (names(l) != "new" || l.Partial || len(l.Members) != 2) {
			t.Fatalf("incomplete list without saying so: %q %+v %v", names(l), l, err)
		}
	})
}

// TestFindFileNotAsked: a file is served although members could not be
// asked, and the answer says how many.
func TestFindFileNotAsked(t *testing.T) {
	f := newReadFixture(t, 4)
	for _, id := range f.ids[:2] {
		f.fr.put(id, "doc", "x", f.v(1))
	}
	if r, err := f.svc.FindFile(f.ctx, f.sh.ID, "doc"); err != nil || r.NotAsked != 0 || len(r.Holders) != 2 {
		t.Fatalf("all asked: %+v %v", r, err)
	}
	delete(f.fr.ready, f.ids[2]) // offline
	f.fr.failStat = map[string]error{f.ids[3]: apiv1.NewError(apiv1.CodeUnavailable, "no answer")}
	req := httptest.NewRequest("HEAD", "/", nil)
	req.SetPathValue("id", f.sh.ID)
	req.SetPathValue("path", "doc")
	w := httptest.NewRecorder()
	if err := f.svc.download(w, req); err != nil || w.Code != 200 || w.Header().Get(apiv1.HeaderShareFileNotAsked) != "2" {
		t.Fatalf("HEAD: %v %d %v", err, w.Code, w.Header())
	}
	_, err := f.svc.FindFile(f.ctx, f.sh.ID, "other")
	wantCode(t, err, apiv1.CodeNotFound)
	if !strings.Contains(err.Error(), "is not online") || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("missing file: %v", err)
	}
}

// TestListTriesFewWholeMembers: members that do not vouch for their lists
// are not all asked twice.
func TestListTriesFewWholeMembers(t *testing.T) {
	f := newReadFixture(t, 10)
	if l, err := f.svc.ListFiles(f.ctx, f.actor, f.sh.ID, "", "", 10); err != nil || l.Partial || len(f.fr.asked) != maxWholeTries+10 {
		t.Fatalf("asked %d times: %+v %v", len(f.fr.asked), l, err)
	}
}

// TestReadSlots: one user cannot take every slot, all users together not
// more than there are, and a refusal says what to do.
func TestReadSlots(t *testing.T) {
	user := func(i int) apiv1.Actor { return apiv1.Actor{Kind: apiv1.ActorUser, ID: fmt.Sprint("u", i)} }
	s := newSlots("downloads", 5, 3)
	var free []func()
	for range 3 {
		r, err := s.take(user(1))
		if err != nil {
			t.Fatal(err)
		}
		free = append(free, r)
	}
	_, err := s.take(user(1))
	wantCode(t, err, apiv1.CodeResourceExhausted)
	if !strings.Contains(err.Error(), "try again") {
		t.Error(err)
	}
	for range 2 {
		if _, err := s.take(user(2)); err != nil {
			t.Fatalf("another user: %v", err)
		}
	}
	_, err = s.take(user(3))
	wantCode(t, err, apiv1.CodeResourceExhausted)
	free[0]()
	free[0]() // releasing twice frees one slot
	if _, err := s.take(user(3)); err != nil || s.used != 5 {
		t.Fatalf("after a release: %v, %d used", err, s.used)
	}

	// Lists take theirs.
	f := newReadFixture(t, 1)
	for range maxUserLists {
		if _, err := f.svc.lists.take(f.actor); err != nil {
			t.Fatal(err)
		}
	}
	_, err = f.svc.ListFiles(f.ctx, f.actor, f.sh.ID, "", "", 10)
	wantCode(t, err, apiv1.CodeResourceExhausted)
	if _, err = f.svc.ListFiles(f.ctx, user(9), f.sh.ID, "", "", 10); err != nil {
		t.Fatalf("another user's list: %v", err)
	}
}

// countReads counts the list answers under way.
type countReads struct {
	*fakeReads
	now, most atomic.Int64
}

func (c *countReads) ShareFileOp(ctx context.Context, node string, op apiv1.ShareFileOp, body io.Reader) (apiv1.ShareFileOpResult, error) {
	n := c.now.Add(1)
	defer c.now.Add(-1)
	for m := c.most.Load(); n > m && !c.most.CompareAndSwap(m, n); m = c.most.Load() {
	}
	time.Sleep(5 * time.Millisecond)
	return c.fakeReads.ShareFileOp(ctx, node, op, body)
}

// TestListAnswersBounded: lists together hold a bounded number of member
// pages.
func TestListAnswersBounded(t *testing.T) {
	f := newReadFixture(t, 40)
	c := &countReads{fakeReads: f.fr}
	f.svc = New(f.svc.src, Options{Reports: f.reports, FileReads: c})
	done := make(chan error)
	for i := range 8 {
		go func() {
			_, err := f.svc.ListFiles(f.ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: fmt.Sprint(i)}, f.sh.ID, "", "", 10)
			done <- err
		}()
	}
	for range 8 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if n := c.most.Load(); n > maxListAnswers || n <= askAtOnce {
		t.Errorf("%d answers at once", n)
	}
}

// TestPageMerge: merging as pages come in, in any order, gives what
// merging them all at once does, and holds little.
func TestPageMerge(t *testing.T) {
	allAtOnce := func(as []answer, limit int) (items []apiv1.ShareFileEntry, next string) {
		copies := map[string][]held{}
		for _, a := range as {
			for _, f := range a.res.Files {
				copies[f.Path] = append(copies[f.Path], held{a.node, f})
			}
			if a.res.More {
				if last := a.res.Files[len(a.res.Files)-1].Path; next == "" || last < next {
					next = last
				}
			}
		}
		paths := slices.Sorted(maps.Keys(copies))
		paths = slices.DeleteFunc(paths, func(p string) bool { return next != "" && p > next })
		if len(paths) > limit {
			paths, next = paths[:limit], paths[limit-1]
		}
		items = []apiv1.ShareFileEntry{}
		for _, p := range paths {
			if cur, _, ok := current(copies[p]); ok {
				items = append(items, public(cur.ShareFileEntry))
			}
		}
		return items, next
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for round := range 2000 {
		limit := 1 + rng.IntN(6)
		var as []answer
		for n := range 1 + rng.IntN(8) {
			a := answer{node: fmt.Sprint("n", n)}
			for p := range 20 {
				if rng.IntN(3) == 0 {
					continue
				}
				if len(a.res.Files) == limit {
					a.res.More = true
					break
				}
				x, y := uint64(rng.IntN(3)), uint64(rng.IntN(3))
				e := apiv1.ShareFileEntry{Path: fmt.Sprintf("p%02d", p), Version: apiv1.VersionVector{"x": x, "y": y}, Deleted: rng.IntN(4) == 0}
				if !e.Deleted {
					e.SHA256, e.ModTime = fmt.Sprint(x, y), time.Unix(int64(rng.IntN(4)), 0)
				}
				a.res.Files = append(a.res.Files, e)
			}
			as = append(as, a)
		}
		want, wantNext := allAtOnce(as, limit)
		rng.Shuffle(len(as), func(i, j int) { as[i], as[j] = as[j], as[i] })
		m := newPageMerge(limit)
		for _, a := range as {
			m.add(a)
			if len(m.copies) > 2*limit {
				t.Fatalf("%d paths held for a page of %d", len(m.copies), limit)
			}
		}
		got, next := m.page()
		if next != wantNext || !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d: %+v %q, want %+v %q", round, got, next, want, wantNext)
		}
	}
	// 64 members with the same file: one copy is kept.
	m := newPageMerge(10)
	for i := range 64 {
		m.add(answer{node: fmt.Sprint(i), res: apiv1.ShareFileOpResult{Files: []apiv1.ShareFileEntry{{Path: "a", SHA256: "1", Version: apiv1.VersionVector{"x": 1}}}}})
	}
	if len(m.copies["a"]) != 1 {
		t.Errorf("%d copies kept", len(m.copies["a"]))
	}
}

// TestWriteDeadline: a home link is never cut however large the file, a
// caller below the minimum rate is once the grace period is over.
func TestWriteDeadline(t *testing.T) {
	start := time.Unix(1700000000, 0)
	survives := func(bytesPerSecond, size int64) bool {
		for sent := int64(copyChunk); sent <= size; sent += copyChunk {
			begun := start.Add(time.Duration((sent - copyChunk) * int64(time.Second) / bytesPerSecond))
			done := start.Add(time.Duration(sent * int64(time.Second) / bytesPerSecond))
			if done.After(writeDeadline(start, begun, sent)) {
				return false
			}
		}
		return true
	}
	for _, rate := range []int64{minRate, 16 << 10, 125_000} {
		if !survives(rate, 4<<30) {
			t.Errorf("%d bytes/s cut", rate)
		}
	}
	if survives(minRate/2, 64<<20) {
		t.Error("half the minimum rate goes on")
	}
	if d := writeDeadline(start, start.Add(time.Hour), 4<<30); d.Sub(start) != time.Hour+clientIdle {
		t.Errorf("a stalled fast caller has until %s", d.Sub(start))
	}
}

// TestSlowDownloadEnds: a caller that keeps reading, but too slowly,
// loses the connection and frees its slot.
func TestSlowDownloadEnds(t *testing.T) {
	grace, rate := rateGrace, minRate
	rateGrace, minRate = 300*time.Millisecond, 1<<30
	t.Cleanup(func() { rateGrace, minRate = grace, rate })
	f := newReadFixture(t, 1)
	f.fr.put(f.ids[0], "big", strings.Repeat("x", 64<<20), f.v(1))
	ended := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		r.SetPathValue("id", f.sh.ID)
		r.SetPathValue("path", "big")
		_ = f.svc.download(w, r)
	}))
	defer srv.Close()
	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	stop := time.After(20 * time.Second)
	for buf := make([]byte, 1024); ; {
		select {
		case <-ended:
			if f.svc.downloads.used != 0 {
				t.Error("slot still taken")
			}
			if _, err := io.Copy(io.Discard, res.Body); err == nil {
				t.Error("the cut answer looks complete")
			}
			return
		case <-stop:
			t.Fatal("a trickling caller keeps its slot")
		case <-time.After(10 * time.Millisecond):
			_, _ = res.Body.Read(buf)
		}
	}
}

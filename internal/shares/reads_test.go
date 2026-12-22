package shares

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// fakeReads is a set of members with file lists.
type fakeReads struct {
	mu       sync.Mutex
	ready    map[string]error
	files    map[string]map[string]apiv1.ShareFileEntry // node -> path -> entry
	data     map[string]string                          // hash -> content sent
	fail     map[string]error                           // node -> read error
	asked    []string
	whole    map[string]bool // node -> vouches for its lists
	failStat map[string]error
}

func (f *fakeReads) ShareFileReadReady(node string) error {
	if err, ok := f.ready[node]; ok {
		return err
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "member %s is not online", node)
}

func (f *fakeReads) ShareFileOp(_ context.Context, node string, op apiv1.ShareFileOp, _ io.Reader) (apiv1.ShareFileOpResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, node)
	var res apiv1.ShareFileOpResult
	if op.Kind == apiv1.ShareFileOpStat {
		if err := f.failStat[node]; err != nil {
			return res, err
		}
		e, ok := f.files[node][op.Path]
		if !ok {
			return res, apiv1.NewError(apiv1.CodeNotFound, "none")
		}
		res.Files = []apiv1.ShareFileEntry{e}
		return res, nil
	}
	res.Whole = f.whole[node]
	for _, p := range slices.Sorted(maps.Keys(f.files[node])) {
		e := f.files[node][p]
		if p <= op.After || (e.Deleted && !op.Tombstones) {
			continue
		}
		if len(res.Files) == op.Limit {
			res.More = true
			break
		}
		res.Files = append(res.Files, e)
	}
	return res, nil
}

func (f *fakeReads) ShareFileRead(_ context.Context, node string, op apiv1.ShareFileOp) (io.ReadCloser, error) {
	if err := f.fail[node]; err != nil {
		return nil, err
	}
	return io.NopCloser(strings.NewReader(f.data[op.SHA256])), nil
}

func (f *fakeReads) put(node, p, content string, v apiv1.VersionVector) {
	e := apiv1.ShareFileEntry{Path: p, Size: int64(len(content)), SHA256: hexSHA([]byte(content)), ModTime: time.Unix(1700000000, 0).UTC(), Version: v}
	if content == "" {
		e = apiv1.ShareFileEntry{Path: p, Deleted: true, Version: v}
	}
	if f.files[node] == nil {
		f.files[node] = map[string]apiv1.ShareFileEntry{}
	}
	f.files[node][p] = e
	f.data[e.SHA256] = content
}

// TestCurrentVersion: which copy counts as current.
func TestCurrentVersion(t *testing.T) {
	c := func(node, sha string, deleted bool, v apiv1.VersionVector) held {
		return held{node, apiv1.ShareFileEntry{Path: "p", SHA256: sha, Deleted: deleted, Version: v}}
	}
	type vv = apiv1.VersionVector
	for name, tc := range map[string]struct {
		in      []held
		sha     string
		holders string
	}{
		"nothing":                   {nil, "", ""},
		"newer wins":                {[]held{c("a", "1", false, vv{"a": 1}), c("b", "2", false, vv{"a": 2})}, "2", "b"},
		"deleted since":             {[]held{c("a", "1", false, vv{"a": 1}), c("b", "", true, vv{"a": 1, "b": 1})}, "", ""},
		"surplus copy removed":      {[]held{c("a", "1", false, vv{"a": 1}), c("b", "", true, vv{"a": 1})}, "1", "a"},
		"recreated after a delete":  {[]held{c("a", "", true, vv{"a": 2}), c("b", "3", false, vv{"a": 2, "b": 1})}, "3", "b"},
		"both holders":              {[]held{c("a", "1", false, vv{"a": 1}), c("b", "1", false, vv{"a": 1})}, "1", "a b"},
		"concurrent: larger hash":   {[]held{c("a", "1", false, vv{"a": 1}), c("b", "2", false, vv{"b": 1})}, "2", "b"},
		"unknown local edit hidden": {[]held{c("a", "1", false, vv{"b": 1}), c("r", "", true, nil)}, "1", "a"},
	} {
		cur, holders, ok := current(tc.in)
		if ok != (tc.sha != "") || cur.SHA256 != tc.sha || strings.Join(holders, " ") != tc.holders {
			t.Errorf("%s: %+v %v %v", name, cur, holders, ok)
		}
	}
}

// TestReadShareFiles (contract v46): one complete member answers a fully
// replicated share, a placed share is merged over its members, deletions
// and older copies are left out, absent members make a page partial and
// never let an older copy pass for the current one; downloads fall back to
// another holder, respect max_bytes, are audited and verified.
func TestReadShareFiles(t *testing.T) {
	f := newFixture(t)
	fr := &fakeReads{ready: map[string]error{}, files: map[string]map[string]apiv1.ShareFileEntry{}, data: map[string]string{}, fail: map[string]error{}}
	f.svc = New(f.svc.src, Options{Reports: f.reports, FileReads: fr})
	sh := f.share("docs")
	id := map[string]string{}
	for _, n := range []string{"a", "b", "c"} {
		node := f.node(n, "linux", apiv1.MembershipApproved)
		id[n] = node.ID
		if _, err := f.put(sh, node, apiv1.ShareReadWrite, "/srv/"+n, 0); err != nil {
			t.Fatal(err)
		}
		fr.ready[node.ID] = nil
	}
	report := func(n string, pending int64, versions ...apiv1.FileVersion) {
		f.reports[id[n]] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive, Pending: pending, FileVersions: versions}}
	}
	report("a", 3)
	report("b", 0)
	report("c", 0)
	fr.whole = map[string]bool{id["b"]: true, id["c"]: true}
	v := func(n uint64) apiv1.VersionVector { return apiv1.VersionVector{id["a"]: n} }
	for _, n := range []string{"b", "c"} {
		fr.put(id[n], "one", "1", v(1))
		fr.put(id[n], "two", "22", v(1))
		fr.put(id[n], "x", "", v(2))
	}
	list := func(after string, limit int) apiv1.ShareFileList {
		t.Helper()
		l, err := f.svc.ListFiles(f.ctx, f.actor, sh.ID, "", after, limit)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	paths := func(l apiv1.ShareFileList) string {
		var ps []string
		for _, i := range l.Items {
			ps = append(ps, i.Path)
			if i.Version != nil {
				t.Errorf("version vector shown: %+v", i)
			}
		}
		return strings.Join(ps, " ")
	}
	l := list("", 1)
	if paths(l) != "one" || l.NextCursor != "one" || l.Partial || len(l.Members) != 1 || l.Members[0] == id["a"] || len(fr.asked) != 1 {
		t.Fatalf("complete member: %+v asked %v", l, fr.asked)
	}
	if l = list(l.NextCursor, 5); paths(l) != "two" || l.NextCursor != "" {
		t.Fatalf("second page %+v", l)
	}

	// Two copies somewhere: every member holds a part.
	pol := sh.Policy
	pol.Placement = &apiv1.SharePlacement{Copies: 1}
	cur, err := f.svc.UpdateShare(f.ctx, f.actor, sh.ID, sh.Revision, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: sh.Name, Policy: &pol})
	if err != nil {
		t.Fatal(err)
	}
	sh = cur
	fr.files = map[string]map[string]apiv1.ShareFileEntry{}
	fr.put(id["a"], "f1", "one", v(1))
	fr.put(id["b"], "f1", "", v(1)) // surplus copy removed
	fr.put(id["b"], "f2", "old", v(1))
	fr.put(id["c"], "f2", "newer", v(2))
	fr.put(id["c"], "f3", "", v(5)) // deleted, a lags
	fr.put(id["a"], "f3", "stale", v(4))
	fr.put(id["b"], "f4", "four", v(1))
	fr.put(id["a"], "f5", "five", v(1))
	var all []string
	for after, i := "", 0; ; i++ {
		l = list(after, 2)
		for _, e := range l.Items {
			all = append(all, e.Path)
			if e.Path == "f2" && e.Size != 5 {
				t.Errorf("older copy listed: %+v", e)
			}
		}
		if after = l.NextCursor; after == "" || i > 10 {
			break
		}
	}
	if strings.Join(all, " ") != "f1 f2 f4 f5" || l.Partial || len(l.Members) != 3 {
		t.Fatalf("merged list %v %+v", all, l)
	}

	open := func(p string, limit int64) (string, string, error) {
		d, err := f.svc.OpenFile(f.ctx, f.actor, sh.ID, p, limit)
		if err != nil {
			return "", "", err
		}
		defer d.Close()
		var b bytes.Buffer
		_, err = copyVerified(&b, d, func() {}, func(int) {})
		return b.String(), d.Member, err
	}
	if s, m, err := open("f2", 0); err != nil || s != "newer" || m != id["c"] {
		t.Fatalf("download %q from %s: %v", s, m, err)
	}
	_, _, err = open("f3", 0)
	wantCode(t, err, apiv1.CodeNotFound)
	_, _, err = open("f2", 4)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if e := err.(*apiv1.Error); e.Details["reason"] != "too_large" || e.Details["size"] != "5" {
		t.Fatalf("too large: %+v", e)
	}
	for _, p := range []string{"../x", "/etc/passwd", ".eridian-versions/a", "a//b", ""} {
		_, _, err = open(p, 0)
		wantCode(t, err, apiv1.CodeInvalidArgument)
	}
	// Another holder takes over; content that does not match is refused.
	fr.put(id["b"], "f1", "one", v(1))
	fr.fail[id["a"]] = apiv1.NewError(apiv1.CodeUnavailable, "changed")
	if s, m, err := open("f1", 0); err != nil || s != "one" || m != id["b"] {
		t.Fatalf("fallback %q from %s: %v", s, m, err)
	}
	fr.data[hexSHA([]byte("four"))] = "f0ur"
	if s, _, err := open("f4", 0); !errors.Is(err, errBadContent) || s != "" {
		t.Fatalf("corrupt content: %q %v", s, err)
	}

	// c, holding the current f2, goes away: the page says it is partial and
	// b's older copy is not served as current.
	fr.ready[id["c"]] = apiv1.Errorf(apiv1.CodeFailedPrecondition, "member c runs an old agent; upgrade it")
	if l = list("", 10); !l.Partial || len(l.Skipped) != 1 || l.Skipped[0].NodeID != id["c"] || !strings.Contains(l.Skipped[0].Reason, "upgrade") {
		t.Fatalf("partial list %+v", l)
	}
	report("c", 0, apiv1.FileVersion{Path: "f2", Kind: apiv1.KindFile, Hash: "sha256:" + hexSHA([]byte("newer")), Size: 5, Version: v(2)})
	_, _, err = open("f2", 0)
	wantCode(t, err, apiv1.CodeUnavailable)
	for _, n := range []string{"a", "b"} {
		fr.ready[id[n]] = fr.ready[id["c"]]
	}
	_, err = f.svc.ListFiles(f.ctx, f.actor, sh.ID, "", "", 10)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "upgrade") {
		t.Fatalf("old members: %v", err)
	}

	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: "share.file_downloaded", Limit: 100})
	if err != nil || len(evs) != 3 { // f2, f1, f4 (sent bytes were refused, the attempt counts)
		t.Fatalf("download events %d %v", len(evs), err)
	}
	var data map[string]any
	_ = json.Unmarshal(evs[0].Data, &data)
	if evs[0].Actor != f.actor || evs[0].Subject.ID != sh.ID || data["path"] != "f2" || data["node_id"] != id["c"] || data["size"] != float64(5) ||
		data["sha256"] != hexSHA([]byte("newer")) {
		t.Fatalf("event %+v %v", evs[0], data)
	}
	if f.svc.downloads.used != 0 || len(f.svc.downloads.by) != 0 || f.svc.lists.used != 0 || len(f.svc.listAnswers) != 0 {
		t.Fatal("slots leaked")
	}
	for i := range maxDownloads {
		if _, err := f.svc.downloads.take(apiv1.Actor{Kind: apiv1.ActorUser, ID: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	fr.ready[id["a"]], fr.ready[id["b"]] = nil, nil
	_, _, err = open("f1", 0)
	wantCode(t, err, apiv1.CodeResourceExhausted)

	_, err = New(f.svc.src, Options{}).ListFiles(f.ctx, f.actor, sh.ID, "", "", 10)
	wantCode(t, err, apiv1.CodeUnavailable)
}

// TestCopyVerified: the end of a file is held back until the hash was
// checked, whatever its size.
func TestCopyVerified(t *testing.T) {
	for _, n := range []int{0, 1, copyChunk - 1, copyChunk, copyChunk + 1, 3*copyChunk + 5} {
		b := bytes.Repeat([]byte("x"), n)
		for _, good := range []bool{true, false} {
			sha := hexSHA(b)
			if !good {
				sha = hexSHA([]byte("other"))
			}
			var out bytes.Buffer
			started, err := copyVerified(&out, &Download{File: apiv1.ShareFileEntry{Size: int64(n), SHA256: sha}, Body: bytes.NewReader(b)},
				func() {}, func(int) {})
			switch {
			case good && (err != nil || !started || !bytes.Equal(out.Bytes(), b)):
				t.Errorf("%d bytes: started %v, wrote %d: %v", n, started, out.Len(), err)
			case !good && (err == nil || (n > 0 && out.Len() >= n) || (n <= copyChunk && started)):
				t.Errorf("%d bad bytes: started %v, wrote %d: %v", n, started, out.Len(), err)
			}
		}
	}
}

package shares

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// fakeFileOps is a member set: ready per node, and it streams bodies like
// control.Service (reads everything, hashes it).
type fakeFileOps struct {
	ready map[string]error
	ops   []apiv1.ShareFileOp
	nodes []string
	// result overrides the outcome (nil: success).
	result func(op apiv1.ShareFileOp) (apiv1.ShareFileOpResult, error)
}

func (f *fakeFileOps) ShareFileOpReady(node string) error {
	if err, ok := f.ready[node]; ok {
		return err
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "member %s is not online", node)
}

func (f *fakeFileOps) ShareFileOp(ctx context.Context, node string, op apiv1.ShareFileOp, body io.Reader) (apiv1.ShareFileOpResult, error) {
	f.ops, f.nodes = append(f.ops, op), append(f.nodes, node)
	if f.result != nil {
		return f.result(op)
	}
	res := apiv1.ShareFileOpResult{}
	if body != nil {
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(body, op.Size))
		if err != nil {
			return res, err
		}
		res.Size, res.SHA256 = n, hex.EncodeToString(h.Sum(nil))
	} else {
		res.Size = 42
	}
	return res, nil
}

// TestUploadFileThroughController (contract v45): path rules, the size
// limit (live setting, hard maximum), writer selection with a reason per
// member, the optional SHA-256, If-None-Match and mtime passed to the
// member, and the audit events.
func TestUploadFileThroughController(t *testing.T) {
	f := newFixture(t)
	ops := &fakeFileOps{ready: map[string]error{}}
	limit := int64(100)
	f.svc = New(f.svc.src, Options{Reports: f.reports, FileOps: ops, UploadLimit: func() int64 { return limit }})
	sh := f.share("docs")
	nodes := map[string]apiv1.NodeIdentity{}
	for _, name := range []string{"a-recv", "b-offline", "c-paused", "d-writer"} {
		nodes[name] = f.node(name, "linux", apiv1.MembershipApproved)
	}
	put := func(name string, role apiv1.ShareRole) apiv1.ShareMember {
		m, err := f.put(sh, nodes[name], role, "/srv/"+name, 0)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	put("a-recv", apiv1.ShareReceiveOnly)
	put("b-offline", apiv1.ShareReadWrite)
	c := put("c-paused", apiv1.ShareSendOnly)
	if _, err := f.svc.PauseMember(f.ctx, f.actor, sh.ID, nodes["c-paused"].ID, c.Revision, apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: true}); err != nil {
		t.Fatal(err)
	}
	put("d-writer", apiv1.ShareReadWrite)
	for _, n := range []string{"a-recv", "c-paused"} {
		ops.ready[nodes[n].ID] = nil
	}

	body := func(s string) FileUpload {
		return FileUpload{Path: "site/index.html", Size: int64(len(s)), Body: strings.NewReader(s)}
	}
	// No writer can write now: one reason per member.
	_, err := f.svc.UploadFile(f.ctx, f.actor, sh.ID, body("hello"))
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	for _, want := range []string{"receive_only", "not online", "is paused"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("reasons lack %q: %v", want, err)
		}
	}
	ops.ready[nodes["d-writer"].ID] = nil
	// A member reporting its folder as rejected is passed over.
	f.reports[nodes["d-writer"].ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberRejected}}
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, body("hello"))
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	f.reports[nodes["d-writer"].ID] = map[string]apiv1.ShareReport{sh.ID: {ShareID: sh.ID, State: apiv1.MemberActive}}

	mt := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	up := body("hello")
	up.NoReplace, up.ModTime = true, &mt
	out, err := f.svc.UploadFile(f.ctx, f.actor, sh.ID, up)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("hello"))
	if out.Schema != apiv1.SchemaShareFileUpload || out.MemberNodeID != nodes["d-writer"].ID || out.Size != 5 ||
		out.SHA256 != hex.EncodeToString(sum[:]) || out.Path != "site/index.html" || out.ShareID != sh.ID {
		t.Fatalf("upload %+v", out)
	}
	last := ops.ops[len(ops.ops)-1]
	if !last.NoReplace || last.ModTime == nil || !last.ModTime.Equal(mt) || last.Kind != apiv1.ShareFileOpUpload || last.Size != 5 {
		t.Fatalf("op %+v", last)
	}

	// Explicit members.
	up = body("x")
	up.Member = nodes["a-recv"].ID
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, up)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	up.Member = apiv1.NewID(apiv1.PrefixNode)
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, up)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	up.Member = "not-an-id"
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, up)
	wantCode(t, err, apiv1.CodeInvalidArgument)

	// Paths.
	for _, p := range []string{"", "../x", "/abs", "a//b", "a/./b", ".eridian-partial-x", "docs/.Eridian-cache/x", "con.txt", "a\\b", "x:y", "trail."} {
		up := body("x")
		up.Path = p
		_, err := f.svc.UploadFile(f.ctx, f.actor, sh.ID, up)
		wantCode(t, err, apiv1.CodeInvalidArgument)
		if _, err := f.svc.DeleteFile(f.ctx, f.actor, sh.ID, p, ""); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
			t.Fatalf("delete %q: %v", p, err)
		}
	}
	// Size limit (live) and the hard maximum.
	n := len(ops.ops)
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, body(strings.Repeat("x", 101)))
	wantCode(t, err, apiv1.CodeInvalidArgument)
	if e := err.(*apiv1.Error); e.Details["max_bytes"] != "100" {
		t.Fatalf("limit error %+v", e)
	}
	if len(ops.ops) != n {
		t.Fatal("an oversized upload reached a member")
	}
	limit = 10 << 40
	if got := f.svc.UploadLimit(); got != apiv1.MaxShareUploadBytes {
		t.Fatalf("hard maximum: %d", got)
	}
	limit = 0
	if got := f.svc.UploadLimit(); got != apiv1.DefaultShareUploadMaxBytes {
		t.Fatalf("default: %d", got)
	}
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, FileUpload{Path: "a", Size: -1, Body: strings.NewReader("")})
	wantCode(t, err, apiv1.CodeInvalidArgument)

	// The caller's SHA-256 must match: the stream fails at its end.
	up = body("hello")
	up.SHA256 = strings.Repeat("0", 64)
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, up)
	wantCode(t, err, apiv1.CodeInvalidArgument)
	up = body("hello")
	up.SHA256 = hex.EncodeToString(sum[:])
	if _, err := f.svc.UploadFile(f.ctx, f.actor, sh.ID, up); err != nil {
		t.Fatalf("matching sha: %v", err)
	}
	up.SHA256 = "XYZ"
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, up)
	wantCode(t, err, apiv1.CodeInvalidArgument)

	// A member error keeps its code; nothing is audited.
	ops.result = func(apiv1.ShareFileOp) (apiv1.ShareFileOpResult, error) {
		return apiv1.ShareFileOpResult{}, apiv1.NewError(apiv1.CodeAlreadyExists, "exists")
	}
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh.ID, body("x"))
	wantCode(t, err, apiv1.CodeAlreadyExists)
	ops.result = nil

	// Delete.
	del, err := f.svc.DeleteFile(f.ctx, f.actor, sh.ID, "site/index.html", "")
	if err != nil || del.Schema != apiv1.SchemaShareFileDelete || del.MemberNodeID != nodes["d-writer"].ID || del.Size != 42 {
		t.Fatalf("delete %+v %v", del, err)
	}
	if last := ops.ops[len(ops.ops)-1]; last.Kind != apiv1.ShareFileOpDelete || last.Path != "site/index.html" {
		t.Fatalf("delete op %+v", last)
	}

	// Audit.
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: "share.file_uploaded", Limit: 100})
	if err != nil || len(evs) != 2 {
		t.Fatalf("upload events %d %v", len(evs), err)
	}
	var data map[string]any
	json.Unmarshal(evs[0].Data, &data)
	if evs[0].Actor != f.actor || evs[0].Subject.ID != sh.ID || data["path"] != "site/index.html" || data["size"] != float64(5) ||
		data["sha256"] != hex.EncodeToString(sum[:]) || data["node_id"] != nodes["d-writer"].ID {
		t.Fatalf("upload event %+v %v", evs[0], data)
	}
	evs, _ = f.st.Events(f.ctx, store.EventQuery{Type: "share.file_deleted", Limit: 100})
	if len(evs) != 1 || evs[0].Actor != f.actor {
		t.Fatalf("delete events %+v", evs)
	}

	// A paused share and a controller without file operations.
	sh2, err := f.svc.PauseShare(f.ctx, f.actor, sh.ID, sh.Revision, apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.UploadFile(f.ctx, f.actor, sh2.ID, body("x"))
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	bare := New(f.svc.src, Options{})
	_, err = bare.UploadFile(f.ctx, f.actor, sh.ID, body("x"))
	wantCode(t, err, apiv1.CodeUnavailable)
	_, err = f.svc.UploadFile(f.ctx, f.actor, apiv1.NewID(apiv1.PrefixShare), body("x"))
	wantCode(t, err, apiv1.CodeNotFound)
}

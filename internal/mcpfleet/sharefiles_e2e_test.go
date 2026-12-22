package mcpfleet_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpserver"
	"eridian/internal/store"
)

// mcpFileOps records what reached the member (shares.FileOps).
type mcpFileOps struct {
	mu  sync.Mutex
	ops []apiv1.ShareFileOp
	got [][]byte
	// files are what every member shows (list, stat, read; contract v46);
	// sent overrides the bytes a read sends.
	files map[string][]byte
	sent  []byte
	old   bool   // members run an agent without the capability
	down  string // this member is offline
}

func (o *mcpFileOps) entry(p string) apiv1.ShareFileEntry {
	s := sha256.Sum256(o.files[p])
	return apiv1.ShareFileEntry{Path: p, Size: int64(len(o.files[p])), ModTime: time.Unix(1700000000, 0).UTC(), SHA256: hex.EncodeToString(s[:])}
}

func (o *mcpFileOps) ShareFileReadReady(node string) error {
	if node == o.down {
		return apiv1.Errorf(apiv1.CodeUnavailable, "member %s is not online", node)
	}
	if o.old {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "member %s runs an agent that cannot list or send share files; upgrade it", node)
	}
	return nil
}

func (o *mcpFileOps) ShareFileRead(_ context.Context, _ string, op apiv1.ShareFileOp) (io.ReadCloser, error) {
	b := o.files[op.Path]
	if o.sent != nil {
		b = o.sent
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (o *mcpFileOps) ShareFileOpReady(string) error { return nil }

func (o *mcpFileOps) ShareFileOp(ctx context.Context, node string, op apiv1.ShareFileOp, body io.Reader) (apiv1.ShareFileOpResult, error) {
	var b []byte
	if body != nil {
		var err error
		if b, err = io.ReadAll(io.LimitReader(body, op.Size)); err != nil {
			return apiv1.ShareFileOpResult{}, err
		}
	}
	o.mu.Lock()
	o.ops, o.got = append(o.ops, op), append(o.got, b)
	o.mu.Unlock()
	switch op.Kind {
	case apiv1.ShareFileOpStat:
		if _, ok := o.files[op.Path]; !ok {
			return apiv1.ShareFileOpResult{}, apiv1.NewError(apiv1.CodeNotFound, "no such file")
		}
		return apiv1.ShareFileOpResult{Files: []apiv1.ShareFileEntry{o.entry(op.Path)}}, nil
	case apiv1.ShareFileOpList:
		var res apiv1.ShareFileOpResult
		for _, p := range slices.Sorted(maps.Keys(o.files)) {
			if p <= op.After || (op.Folder != "" && !strings.HasPrefix(p, op.Folder+"/")) {
				continue
			}
			if res.More = len(res.Files) == op.Limit; res.More {
				break
			}
			res.Files = append(res.Files, o.entry(p))
		}
		return res, nil
	}
	if op.Kind == apiv1.ShareFileOpDelete {
		return apiv1.ShareFileOpResult{Size: 42}, nil
	}
	s := sha256.Sum256(b)
	return apiv1.ShareFileOpResult{Size: int64(len(b)), SHA256: hex.EncodeToString(s[:])}, nil
}

// TestShareFileTools (contract v45): upload and delete through MCP with
// preview and confirmation; the bytes reach the member intact over the
// raw upload route, the confirmation binds the content, oversized and
// invalid arguments are refused, delete is always disruptive.
func TestShareFileTools(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(f.issue("editor", "cluster.read", "cluster.edit").Token)
	res, body := f.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"}, "")
	var sh apiv1.Share
	if res.StatusCode != 201 || apiv1.Decode(body, apiv1.SchemaShare, &sh) != nil {
		t.Fatalf("share: %d %s", res.StatusCode, body)
	}
	n := f.enroll("web-a")
	if _, err := f.en.Approve(f.ctx, apiv1.Actor{Kind: apiv1.ActorUser, ID: f.owner.ID}, n.ID, n.Revision, n.Fingerprint); err != nil {
		t.Fatal(err)
	}
	res, body = f.do("PUT", "/api/v1/shares/"+sh.ID+"/members/"+n.ID, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReadWrite, Path: "/srv/web"}, "")
	if res.StatusCode != 201 {
		t.Fatalf("member: %d %s", res.StatusCode, body)
	}

	data := []byte("binary\x00\xff payload\n")
	sum := sha256.Sum256(data)
	args := map[string]any{"share_id": sh.ID, "path": "site/a b/index.html", "content_base64": base64.StdEncoding.EncodeToString(data)}
	type up = change[mcpfleet.ShareFileImpact, apiv1.ShareFileUpload]
	pv := call[up](t, cs, "eridian_share_file_upload", args)
	if pv.Applied || pv.Confirmation == "" || pv.Disruptive || pv.Impact.Size != int64(len(data)) || pv.Impact.SHA256 != hex.EncodeToString(sum[:]) || pv.Impact.Exists {
		t.Fatalf("preview %+v", pv)
	}
	if len(f.fops.ops) != 0 {
		t.Fatal("preview reached the member")
	}
	apply := func(a map[string]any, conf string) map[string]any {
		out := map[string]any{"mode": "apply", "confirmation": conf}
		for k, v := range a {
			out[k] = v
		}
		return out
	}
	if e := callErr(t, cs, "eridian_share_file_upload", apply(args, "")); e.Field != "confirmation" {
		t.Fatalf("apply without confirmation: %+v", e)
	}
	// The confirmation binds the content.
	other := apply(args, pv.Confirmation)
	other["content_base64"] = base64.StdEncoding.EncodeToString([]byte("other"))
	if e := callErr(t, cs, "eridian_share_file_upload", other); e.Field != "confirmation" {
		t.Fatalf("other content: %+v", e)
	}
	r := call[up](t, cs, "eridian_share_file_upload", apply(args, pv.Confirmation))
	if !r.Applied || r.Result == nil || r.Result.SHA256 != hex.EncodeToString(sum[:]) || r.Result.MemberNodeID != n.ID ||
		r.Result.Path != "site/a b/index.html" || r.Impact.Member != n.ID {
		t.Fatalf("apply %+v", r)
	}
	if len(f.fops.got) != 1 || !bytes.Equal(f.fops.got[0], data) || f.fops.ops[0].Path != "site/a b/index.html" {
		t.Fatalf("member got %q %+v", f.fops.got, f.fops.ops)
	}
	// Arguments.
	for _, bad := range []map[string]any{
		{"share_id": sh.ID, "path": "../x", "content_base64": "eA=="},
		{"share_id": sh.ID, "path": ".eridian-cache/x", "content_base64": "eA=="},
		{"share_id": sh.ID, "path": "x", "content_base64": "not base64!"},
		{"share_id": sh.ID, "path": "x", "content_base64": "eA==", "mtime": "yesterday"},
		{"share_id": "share_x", "path": "x", "content_base64": "eA=="},
	} {
		if e := callErr(t, cs, "eridian_share_file_upload", bad); e.Code != apiv1.CodeInvalidArgument {
			t.Fatalf("%v: %+v", bad, e)
		}
	}
	tooBig := base64.StdEncoding.EncodeToString(make([]byte, apiv1.MaxMCPShareUploadBytes+1))
	if e := callErr(t, cs, "eridian_share_file_upload", map[string]any{"share_id": sh.ID, "path": "big.bin", "content_base64": tooBig}); e.Code != apiv1.CodeInvalidArgument {
		t.Fatalf("too big: %+v", e)
	}
	// no_replace and mtime reach the member.
	nr := map[string]any{"share_id": sh.ID, "path": "n.txt", "content_base64": "eA==", "no_replace": true, "mtime": "2025-01-02T03:04:05Z"}
	pv = call[up](t, cs, "eridian_share_file_upload", nr)
	call[up](t, cs, "eridian_share_file_upload", apply(nr, pv.Confirmation))
	if last := f.fops.ops[len(f.fops.ops)-1]; !last.NoReplace || last.ModTime == nil || last.ModTime.Year() != 2025 {
		t.Fatalf("op %+v", last)
	}

	// Delete: always disruptive.
	type del = change[mcpfleet.ShareFileImpact, apiv1.ShareFileDelete]
	dargs := map[string]any{"share_id": sh.ID, "path": "site/a b/index.html"}
	dp := call[del](t, cs, "eridian_share_file_delete", dargs)
	if !dp.Disruptive || dp.Applied || dp.Confirmation == "" {
		t.Fatalf("delete preview %+v", dp)
	}
	if e := callErr(t, cs, "eridian_share_file_delete", apply(dargs, "")); e.Field != "confirmation" {
		t.Fatalf("delete without confirmation: %+v", e)
	}
	d := call[del](t, cs, "eridian_share_file_delete", apply(dargs, dp.Confirmation))
	if !d.Applied || d.Result == nil || d.Result.Size != 42 || f.fops.ops[len(f.fops.ops)-1].Kind != apiv1.ShareFileOpDelete {
		t.Fatalf("delete %+v", d)
	}
	if !strings.HasPrefix(d.Result.Schema, "eridian.share_file_delete/") {
		t.Fatalf("schema %s", d.Result.Schema)
	}
}

// TestShareFileReadTools (contract v46): paging through every file and
// reading one as text or base64, verified, capped, refused without the
// contents permission and by members too old.
func TestShareFileReadTools(t *testing.T) {
	f := newFixture(t)
	sh := f.newShare("web")
	n := f.member(sh, "web-a", apiv1.ShareReadWrite)
	f.fops.files = map[string][]byte{"a.txt": []byte("héllo <b>\n"), "b.bin": {0, 1, 0xff}, "docs/c d.txt": []byte("c"),
		"big.bin": bytes.Repeat([]byte("x"), apiv1.MaxMCPShareReadBytes+1), "max.txt": bytes.Repeat([]byte("y"), apiv1.MaxMCPShareReadBytes)}
	viewer := f.connect(f.issue("viewer").Token) // default grants
	reader := f.connect(f.issue("content", "cluster.read", "share_content.read").Token)
	if names := toolNames(t, viewer); slices.Contains(names, "eridian_share_file_read") || !slices.Contains(names, "eridian_share_file_list") {
		t.Fatalf("default grants list %v", names)
	}

	var got []string
	for cur := ""; ; {
		p := call[mcpfleet.ShareFileListOutput](t, viewer, "eridian_share_file_list", map[string]any{"share_id": sh.ID, "limit": 2, "cursor": cur})
		for _, i := range p.Items {
			got = append(got, i.Path)
		}
		if cur = p.NextCursor; !p.HasMore {
			break
		}
	}
	if strings.Join(got, "|") != "a.txt|b.bin|big.bin|docs/c d.txt|max.txt" {
		t.Fatalf("paged %v", got)
	}
	if p := call[mcpfleet.ShareFileListOutput](t, viewer, "eridian_share_file_list", map[string]any{"share_id": sh.ID, "folder": "docs"}); len(p.Items) != 1 {
		t.Fatalf("folder %+v", p)
	}
	if e := callErr(t, viewer, "eridian_share_file_list", map[string]any{"share_id": sh.ID, "cursor": "../x"}); e.Field != "cursor" {
		t.Fatalf("bad cursor %+v", e)
	}

	read := func(p string) mcpfleet.ShareFileContent {
		t.Helper()
		return call[mcpfleet.ShareFileContent](t, reader, "eridian_share_file_read", map[string]any{"share_id": sh.ID, "path": p})
	}
	if c := read("a.txt"); c.Encoding != "text" || c.Content != "héllo <b>\n" || c.Member != n.ID || c.ModTime == nil || !strings.Contains(c.Notice, "untrusted") {
		t.Fatalf("text %+v", c)
	}
	if c := read("b.bin"); c.Encoding != "base64" || c.Content != "AAH/" || c.Size != 3 {
		t.Fatalf("binary %+v", c)
	}
	if c := read("docs/c d.txt"); c.Content != "c" {
		t.Fatalf("path with a space %+v", c)
	}
	if c := read("max.txt"); c.Size != apiv1.MaxMCPShareReadBytes {
		t.Fatalf("largest file %d", c.Size)
	}
	fails := func(p string) mcpserver.ErrorInfo {
		t.Helper()
		return callErr(t, reader, "eridian_share_file_read", map[string]any{"share_id": sh.ID, "path": p})
	}
	if e := fails("big.bin"); e.Details["reason"] != "too_large" || !strings.Contains(e.Message, "at most 1048576 bytes") {
		t.Fatalf("too large %+v", e)
	}
	if e := fails("nope"); e.Code != apiv1.CodeNotFound {
		t.Fatalf("missing %+v", e)
	}
	for _, p := range []string{"../etc/passwd", ".eridian-versions/a", "/etc/passwd"} {
		if e := fails(p); e.Code != apiv1.CodeInvalidArgument || e.Field != "path" {
			t.Fatalf("%s: %+v", p, e)
		}
	}
	// A server that cannot be asked is counted, and the file still read.
	if c := read("b.bin"); c.NotAsked != 0 {
		t.Fatalf("all servers asked %+v", c)
	}
	f.fops.down = f.member(sh, "web-b", apiv1.ShareReadWrite).ID
	if c := read("b.bin"); c.NotAsked != 1 || c.Member != n.ID {
		t.Fatalf("one server down %+v", c)
	}
	f.fops.sent = []byte("héllo <i>\n")
	if e := fails("a.txt"); e.Code != apiv1.CodeUnavailable || strings.Contains(e.Message, "<i>") {
		t.Fatalf("other content %+v", e)
	}
	f.fops.old = true
	if e := fails("a.txt"); e.Code != apiv1.CodeFailedPrecondition || !strings.Contains(e.Message, "upgrade") {
		t.Fatalf("old member %+v", e)
	}
	if e := callErr(t, viewer, "eridian_share_file_list", map[string]any{"share_id": sh.ID}); !strings.Contains(e.Message, "upgrade") {
		t.Fatalf("old member list %+v", e)
	}
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: "share.file_downloaded", Limit: 100})
	if err != nil || len(evs) != 7 || evs[0].Actor.ID != f.owner.ID {
		t.Fatalf("audit %d %v", len(evs), err)
	}
}

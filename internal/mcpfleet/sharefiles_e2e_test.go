package mcpfleet_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"strings"
	"sync"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpfleet"
)

// mcpFileOps records what reached the member (shares.FileOps).
type mcpFileOps struct {
	mu  sync.Mutex
	ops []apiv1.ShareFileOp
	got [][]byte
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

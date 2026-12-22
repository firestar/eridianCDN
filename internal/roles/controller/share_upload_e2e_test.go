package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/enroll"
	"eridian/internal/inventory"
	"eridian/internal/shares"
	"eridian/internal/store"
)

// raw sends body as is (Content-Length size; -1: chunked).
func (c *apiCall) raw(method, path string, body io.Reader, size int64, hdr map[string]string) reply {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+path, body)
	req.ContentLength = size
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if c.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, c.csrf)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, string(b), res}
}

// TestShareUploadOverControllerDialedLink (contract v45): a controller
// with no node listener writes files into a share on a member it can only
// reach by dialing it (PD1): the upload streams over the controller-opened
// connection, lands atomically in the member folder, and the API's
// headers (If-None-Match, mtime, SHA-256), limits (413, 411), path rules,
// member choice, pause, delete and audit all hold end to end.
func TestShareUploadOverControllerDialedLink(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("enrolls a linux node with linux paths")
	}
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	en := enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	pin, err := en.CAPin()
	if err != nil {
		t.Fatal(err)
	}
	var sh *shares.Service
	rc := startReachControllerWith(t, a, st, en, func(rc *reachController, mux *http.ServeMux) {
		sh = shares.New(auth.Static(st), shares.Options{Reports: rc.ctl, Changed: rc.ctl.Notify, FileOps: rc.ctl, FileReads: rc.ctl,
			UploadLimit: func() int64 { return 1 << 20 }})
		sh.Routes(mux, a)
	})
	defer func() { rc.close() }()
	anon := &apiCall{t: t, base: rc.api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: rc.api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}

	// The member: control listener only, shares and inventory wired as
	// in the agent role.
	folder := filepath.Join(dir, "srv", "web")
	os.MkdirAll(folder, 0o755)
	listen := freeTCP(t)
	ndir := filepath.Join(dir, "node")
	// As roles.Build does before any service starts: the inventory cannot
	// open its index in a missing directory.
	if err := os.MkdirAll(ndir, 0o700); err != nil {
		t.Fatal(err)
	}
	node := startReachNodeWith(t, ndir, listen, pin, "", func(n *reachNode) []func(context.Context) error {
		index := &inventory.Service{IndexPath: filepath.Join(ndir, inventory.IndexFile), Interval: time.Hour}
		mgr := &shares.Node{DataDir: ndir, Snapshots: n.ag, Nudge: n.ag.Nudge, Touched: index.Touch, Index: index.Index}
		index.Source, n.ag.ShareReports, n.ag.ShareFileOps, n.ag.ShareFileRead = mgr, mgr.Reports, mgr.FileOp, mgr.ReadFile
		return []func(context.Context) error{index.Run, mgr.Run}
	})
	defer func() { node.close() }()

	r = owner.do("POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: listen, Name: "web-private"}, nil)
	var re apiv1.ReachEnrollment
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaReachEnrollment, &re) != nil {
		t.Fatalf("start enrollment: %d %s", r.status, r.body)
	}
	until(t, "enrolled", 15*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/reach/enrollments/"+re.ID, nil, nil)
		return r.status == 200 && json.Unmarshal([]byte(r.body), &re) == nil && re.State == apiv1.ReachEnrollEnrolled
	})
	nodeID := re.NodeID
	until(t, "node saved its enrollment", 10*time.Second, func() bool { _, ok := node.c.State(); return ok })
	ni, _ := en.GetNode(ctx, nodeID)
	if r := owner.do("POST", "/api/v1/nodes/"+nodeID+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: ni.Fingerprint},
		map[string]string{"If-Match": apiv1.ETag(ni.Revision)}); r.status != 200 {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}

	r = owner.do("POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"}, nil)
	var share apiv1.Share
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaShare, &share) != nil {
		t.Fatalf("create share: %d %s", r.status, r.body)
	}
	r = owner.do("PUT", "/api/v1/shares/"+share.ID+"/members/"+nodeID, apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
		Role: apiv1.ShareReadWrite, Path: folder}, nil)
	if r.status != 201 {
		t.Fatalf("member: %d %s", r.status, r.body)
	}
	var member apiv1.ShareMember
	until(t, "member active and ready for uploads", 20*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/shares/"+share.ID+"/members/"+nodeID, nil, nil)
		return json.Unmarshal([]byte(r.body), &member) == nil && member.Status != nil && member.Status.State == apiv1.MemberActive &&
			rc.ctl.ShareFileOpReady(nodeID) == nil
	})
	if s, _ := node.ag.Snapshot(); s.Reach == nil || s.Reach.Mode != apiv1.ReachControllerDials {
		t.Fatalf("node is not controller-dialed: %+v", s.Reach)
	}

	files := "/api/v1/shares/" + share.ID + "/files/"
	put := func(p, body string, hdr map[string]string) reply {
		return owner.raw("PUT", files+p, strings.NewReader(body), int64(len(body)), hdr)
	}
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	target := filepath.Join(folder, "site", "index.html")

	// Create (201) with an mtime, then replace (200).
	r = put("site/index.html", "<h1>v1</h1>", map[string]string{apiv1.HeaderShareFileMtime: "2024-05-06T07:08:09Z"})
	var up apiv1.ShareFileUpload
	if r.status != 201 || apiv1.Decode([]byte(r.body), apiv1.SchemaShareFileUpload, &up) != nil || up.Replaced ||
		up.MemberNodeID != nodeID || up.Size != 11 || up.SHA256 != sum("<h1>v1</h1>") || up.Path != "site/index.html" {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	if b, _ := os.ReadFile(target); string(b) != "<h1>v1</h1>" {
		t.Fatalf("on disk: %q", b)
	}
	if fi, _ := os.Stat(target); !fi.ModTime().Equal(time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)) {
		t.Fatalf("mtime %v", fi.ModTime())
	}
	r = put("site/index.html", "<h1>v2</h1>", map[string]string{apiv1.HeaderShareFileSHA256: sum("<h1>v2</h1>")})
	if r.status != 200 || json.Unmarshal([]byte(r.body), &up) != nil || !up.Replaced {
		t.Fatalf("replace: %d %s", r.status, r.body)
	}
	// Refusals; nothing on disk changes.
	put("site/index.html", "v3", map[string]string{"If-None-Match": "*"}).expectErr(t, 409, apiv1.CodeAlreadyExists)
	put("site/index.html", "v3", map[string]string{"If-None-Match": `"x"`}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	put("site/bad.txt", "v3", map[string]string{apiv1.HeaderShareFileSHA256: sum("v4")}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	put("site/bad.txt", "v3", map[string]string{apiv1.HeaderShareFileMtime: "yesterday"}).expectErr(t, 400, apiv1.CodeInvalidArgument)
	big := strings.Repeat("x", 1<<20+1)
	put("big.bin", big, nil).expectErr(t, 413, apiv1.CodeInvalidArgument)
	owner.raw("PUT", files+"chunked.bin", io.MultiReader(strings.NewReader("abc")), -1, nil).expectErr(t, 411, apiv1.CodeInvalidArgument)
	put(".eridian-partial-x", "v3", nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	put("site/con.txt", "v3", nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	other := apiv1.NewID(apiv1.PrefixNode)
	put("site/x.txt?member="+other, "v3", nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	if b, _ := os.ReadFile(target); string(b) != "<h1>v2</h1>" {
		t.Fatalf("refusals changed the file: %q", b)
	}
	for _, p := range []string{"site/bad.txt", "big.bin", "chunked.bin", "site/x.txt"} {
		if _, err := os.Stat(filepath.Join(folder, filepath.FromSlash(p))); !os.IsNotExist(err) {
			t.Fatalf("%s written", p)
		}
	}
	// Explicit member, larger body, then a delete.
	body := strings.Repeat("0123456789", 50000)
	r = put("data/blob.bin?member="+nodeID, body, nil)
	if r.status != 201 || json.Unmarshal([]byte(r.body), &up) != nil || up.SHA256 != sum(body) {
		t.Fatalf("explicit member: %d %s", r.status, r.body)
	}
	r = owner.do("DELETE", files+"data/blob.bin", nil, nil)
	var del apiv1.ShareFileDelete
	if r.status != 200 || apiv1.Decode([]byte(r.body), apiv1.SchemaShareFileDelete, &del) != nil || del.Size != int64(len(body)) {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	if _, err := os.Stat(filepath.Join(folder, "data", "blob.bin")); !os.IsNotExist(err) {
		t.Fatal("deleted file still on disk")
	}
	owner.do("DELETE", files+"data/blob.bin", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)

	// ---- Listing and downloading (contract v46), same link --------------
	big = strings.Repeat("0123456789abcdef", 60000) // several buffers
	if r := put("data/a b.bin", big, nil); r.status != 201 {
		t.Fatalf("upload to read back: %d %s", r.status, r.body)
	}
	var fl apiv1.ShareFileList
	until(t, "both files listed", 20*time.Second, func() bool {
		r := owner.do("GET", "/api/v1/shares/"+share.ID+"/file-list", nil, nil)
		return r.status == 200 && apiv1.Decode([]byte(r.body), apiv1.SchemaShareFileList, &fl) == nil && len(fl.Items) == 2
	})
	if fl.Items[0].Path != "data/a b.bin" || fl.Items[0].SHA256 != sum(big) || fl.Items[1].Path != "site/index.html" || fl.Partial ||
		len(fl.Members) != 1 || fl.Members[0] != nodeID || fl.NextCursor != "" {
		t.Fatalf("list: %+v", fl)
	}
	r = owner.do("GET", "/api/v1/shares/"+share.ID+"/file-list?limit=1&folder=site", nil, nil)
	if json.Unmarshal([]byte(r.body), &fl) != nil || len(fl.Items) != 1 || fl.Items[0].Path != "site/index.html" {
		t.Fatalf("folder list: %s", r.body)
	}
	owner.do("GET", "/api/v1/shares/"+share.ID+"/file-list?folder=../x", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	r = owner.do("GET", files+"data/a%20b.bin", nil, nil)
	h := r.res.Header
	if r.status != 200 || r.body != big || h.Get(apiv1.HeaderShareFileSHA256) != sum(big) || h.Get(apiv1.HeaderShareFileMember) != nodeID ||
		h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || r.res.ContentLength != int64(len(big)) {
		t.Fatalf("download: %d %d bytes %v", r.status, len(r.body), h)
	}
	if r := owner.do("HEAD", files+"site/index.html", nil, nil); r.status != 200 || r.res.ContentLength != 11 || r.body != "" {
		t.Fatalf("HEAD: %d %v", r.status, r.res.Header)
	}
	owner.do("GET", files+"data/a%20b.bin?max_bytes=100", nil, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	owner.do("GET", files+"nope.txt", nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
	owner.do("GET", files+".eridian-partial-x", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	owner.do("GET", files+"site%2F..%2F..%2Fsecret", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	// Contents take their own grant: default credentials list only.
	bearer := func(path string, perms ...string) reply {
		t.Helper()
		r := owner.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest,
			Name: "reader " + strings.Join(perms, " "), Permissions: perms, Password: "correct horse battery"}, nil)
		var s apiv1.APICredentialSecret
		if r.status != 201 || json.Unmarshal([]byte(r.body), &s) != nil {
			t.Fatalf("credential: %d %s", r.status, r.body)
		}
		return anon.do("GET", path, nil, map[string]string{"Authorization": "Bearer " + s.Token})
	}
	if r := bearer("/api/v1/shares/" + share.ID + "/file-list"); r.status != 200 {
		t.Fatalf("default credential list: %d %s", r.status, r.body)
	}
	bearer(files+"site/index.html").expectErr(t, 403, apiv1.CodePermissionDenied)
	bearer(files+"site/index.html", "cluster.read", "cluster.edit").expectErr(t, 403, apiv1.CodePermissionDenied)
	bearer(files+"site/index.html", "share_content.read").expectErr(t, 403, apiv1.CodePermissionDenied)
	if r := bearer(files+"site/index.html", "cluster.read", "share_content.read"); r.status != 200 || r.body != "<h1>v2</h1>" {
		t.Fatalf("granted credential: %d %s", r.status, r.body)
	}
	if evs, _ := st.Events(ctx, store.EventQuery{Type: "share.file_downloaded", Limit: 100}); len(evs) != 2 {
		t.Fatalf("download events: %+v", evs)
	}
	owner.do("DELETE", files+"data/a%20b.bin", nil, nil)

	// A paused member writes nothing.
	r = owner.do("POST", "/api/v1/shares/"+share.ID+"/members/"+nodeID+"/pause", apiv1.SharePause{Schema: apiv1.SchemaSharePause, Paused: true},
		map[string]string{"If-Match": apiv1.ETag(member.Revision)})
	if r.status != 200 {
		t.Fatalf("pause: %d %s", r.status, r.body)
	}
	put("site/paused.txt", "x", nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)

	// Audit: two uploads to site/index.html, one each to data/blob.bin and
	// data/a b.bin, both deleted.
	evs, err := st.Events(ctx, store.EventQuery{Type: "share.file_uploaded", Limit: 100})
	if err != nil || len(evs) != 4 {
		t.Fatalf("upload events: %d %v", len(evs), err)
	}
	if evs, _ := st.Events(ctx, store.EventQuery{Type: "share.file_deleted", Limit: 100}); len(evs) != 2 || evs[0].Actor.Kind != apiv1.ActorUser {
		t.Fatalf("delete events: %+v", evs)
	}
	if p, _ := filepath.Glob(filepath.Join(folder, "*", inventory.PartialPrefix+"*")); len(p) != 0 {
		t.Fatalf("temp files left: %v", p)
	}
}

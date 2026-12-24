package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/dnshost"
	"eridian/internal/httpapi"
)

// TestDNSRoutes (contract v48 section 8): every DNS endpoint through the
// API with its permission: owners and operators change, viewers read only,
// a default (read-only) API credential reads.
func TestDNSRoutes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a, st := testAuth(t, dir)
	svc := dnshost.New(auth.Static(st), dnshost.Options{Resolver: &dnshost.Resolver{
		Parent: func(context.Context, string) (string, []string, error) {
			return "", nil, &apiv1.Error{Code: apiv1.CodeUnavailable, Message: "no DNS in tests"}
		}}})
	api := httptest.NewServer(Handler(httpapi.NewHealth(apiv1.RoleController), a, func(mux *http.ServeMux) { svc.Routes(mux, a) }))
	defer api.Close()
	anon := &apiCall{t: t, base: api.URL}
	token, err := a.EnsureBootstrapToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := anon.do("POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: token,
		Email: "owner@example.com", DisplayName: "Owner", Password: "correct horse battery"}, nil)
	owner := &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, r.res), csrf: decodeSession(t, r.body).CSRFToken}
	user := func(email string, role apiv1.UserRole) *apiCall {
		t.Helper()
		var inv apiv1.TeamInvitation
		res := owner.do("POST", "/api/v1/team/invitations", apiv1.TeamInvitationRequest{Schema: apiv1.SchemaTeamInvitationRequest, Email: email,
			DisplayName: "U", Role: role}, nil)
		if err := apiv1.Decode([]byte(res.body), apiv1.SchemaTeamInvitation, &inv); err != nil {
			t.Fatalf("invite: %d %s", res.status, res.body)
		}
		acc := anon.do("POST", "/api/v1/team/invitations/accept", apiv1.TeamInvitationAccept{Schema: apiv1.SchemaTeamInvitationAccept, Token: inv.Token,
			Password: "another horse battery"}, nil)
		if acc.status != 201 {
			t.Fatalf("accept: %d %s", acc.status, acc.body)
		}
		return &apiCall{t: t, base: api.URL, cookie: sessionCookie(t, acc.res), csrf: decodeSession(t, acc.body).CSRFToken}
	}
	operator, viewer := user("op@example.com", apiv1.UserOperator), user("v@example.com", apiv1.UserViewer)
	ok := func(r reply, status int, schema string, v any) {
		t.Helper()
		if r.status != status {
			t.Fatalf("got %d %s, want %d", r.status, r.body, status)
		}
		if schema != "" {
			if err := apiv1.Decode([]byte(r.body), schema, v); err != nil {
				t.Fatalf("decode %s: %v (%s)", schema, err, r.body)
			}
		} else if v != nil {
			if err := json.Unmarshal([]byte(r.body), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Create: operator yes, viewer no.
	req := apiv1.DNSDomainRequest{Schema: apiv1.SchemaDNSDomainRequest, Name: "example.com", Backend: apiv1.DNSBackendEridian}
	viewer.do("POST", "/api/v1/dns/domains", req, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	var d apiv1.DNSDomain
	created := operator.do("POST", "/api/v1/dns/domains", req, nil)
	ok(created, 201, apiv1.SchemaDNSDomain, &d)
	if created.res.Header.Get("ETag") != apiv1.ETag(d.Revision) {
		t.Error("no ETag")
	}
	owner.do("POST", "/api/v1/dns/domains", req, nil).expectErr(t, 409, apiv1.CodeAlreadyExists)
	base := "/api/v1/dns/domains/" + d.ID
	// Reads: viewer yes.
	var page apiv1.Page[apiv1.DNSDomain]
	ok(viewer.do("GET", "/api/v1/dns/domains?backend=eridian&q=exam", nil, nil), 200, "", &page)
	if len(page.Items) != 1 || page.Items[0].ID != d.ID {
		t.Errorf("list %+v", page)
	}
	ok(viewer.do("GET", base, nil, nil), 200, apiv1.SchemaDNSDomain, &d)
	var list apiv1.DNSRecordList
	ok(viewer.do("GET", base+"/records", nil, nil), 200, apiv1.SchemaDNSRecordList, &list)
	// Changes: preview is dns.read, apply dns.edit.
	set := apiv1.DNSChangeSet{Schema: apiv1.SchemaDNSChangeSet, ExpectedRevision: d.Revision,
		Changes: []apiv1.DNSChange{{Op: apiv1.DNSUpsert, Name: "www", Type: apiv1.RecordA, Values: []string{"192.0.2.1"}}}}
	var prev apiv1.DNSChangePreview
	ok(viewer.do("POST", base+"/changes/preview", set, nil), 200, apiv1.SchemaDNSChangePreview, &prev)
	if len(prev.Items) != 1 || prev.Items[0].Action != apiv1.DNSCreate {
		t.Errorf("preview %+v", prev)
	}
	viewer.do("POST", base+"/changes", set, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	var res apiv1.DNSChangeResult
	ok(operator.do("POST", base+"/changes", set, nil), 200, apiv1.SchemaDNSChangeResult, &res)
	if res.HistorySeq != 1 || res.Revision != d.Revision+1 {
		t.Errorf("apply %+v", res)
	}
	operator.do("POST", base+"/changes", set, nil).expectErr(t, 412, apiv1.CodeRevisionMismatch)
	// History and undo (preview: dns.read).
	var hist apiv1.Page[apiv1.DNSHistoryEntry]
	ok(viewer.do("GET", base+"/history?limit=10", nil, nil), 200, "", &hist)
	if len(hist.Items) != 1 || hist.Items[0].Kind != apiv1.HistoryChange {
		t.Errorf("history %+v", hist)
	}
	var undo apiv1.DNSChangePreview
	ok(viewer.do("POST", base+"/history/1/undo", nil, nil), 200, apiv1.SchemaDNSChangePreview, &undo)
	if undo.ChangeSet == nil || undo.ChangeSet.UndoOf != 1 {
		t.Errorf("undo %+v", undo)
	}
	viewer.do("POST", base+"/history/x/undo", nil, nil).expectErr(t, 400, apiv1.CodeInvalidArgument)
	// Import (dns.edit) and export (dns.read, text/dns).
	imp := apiv1.DNSImportRequest{Schema: apiv1.SchemaDNSImportRequest, Source: apiv1.ImportZoneFile, Content: "api 300 IN A 192.0.2.2\n"}
	viewer.do("POST", base+"/import", imp, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	var ip apiv1.DNSChangePreview
	ok(operator.do("POST", base+"/import", imp, nil), 200, apiv1.SchemaDNSChangePreview, &ip)
	if ip.ChangeSet == nil || len(ip.ChangeSet.Changes) != 1 || ip.ChangeSet.Kind != apiv1.ChangeKindImport {
		t.Errorf("import %+v", ip)
	}
	zf := viewer.do("GET", base+"/zonefile", nil, nil)
	if zf.status != 200 || !strings.HasPrefix(zf.res.Header.Get("Content-Type"), "text/dns") || !strings.Contains(zf.body, "www\t") {
		t.Errorf("zonefile %d %s %s", zf.status, zf.res.Header.Get("Content-Type"), zf.body)
	}
	// Delegation, status, nameservers.
	var del apiv1.DNSDelegation
	ok(viewer.do("GET", base+"/delegation", nil, nil), 200, apiv1.SchemaDNSDelegation, &del)
	viewer.do("POST", base+"/delegation/check", nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	ok(operator.do("POST", base+"/delegation/check", nil, nil), 200, apiv1.SchemaDNSDelegation, &del)
	if del.Check == nil || del.Check.State != apiv1.DelegationError {
		t.Errorf("check without DNS %+v", del.Check)
	}
	viewer.do("POST", base+"/move-check", nil, nil).expectErr(t, 403, apiv1.CodePermissionDenied)
	var stat apiv1.DNSDomainStatus
	ok(viewer.do("GET", base+"/status", nil, nil), 200, apiv1.SchemaDNSDomainStatus, &stat)
	var nss apiv1.DNSNameserverList
	ok(viewer.do("GET", "/api/v1/dns/nameservers", nil, nil), 200, apiv1.SchemaDNSNameserverList, &nss)
	// A read-only API credential reads but cannot change.
	cr := owner.do("POST", "/api/v1/me/api-credentials", apiv1.APICredentialRequest{Schema: apiv1.SchemaAPICredentialRequest, Name: "reader",
		Password: "correct horse battery"}, nil)
	var sec apiv1.APICredentialSecret
	if err := apiv1.Decode([]byte(cr.body), apiv1.SchemaAPICredentialSecret, &sec); err == nil {
		bearer := &apiCall{t: t, base: api.URL}
		hdr := map[string]string{"Authorization": "Bearer " + sec.Token}
		if r := bearer.do("GET", base, nil, hdr); r.status != 200 {
			t.Errorf("credential read: %d %s", r.status, r.body)
		}
		bearer.do("DELETE", base, nil, map[string]string{"Authorization": "Bearer " + sec.Token, "If-Match": apiv1.ETag(d.Revision)}).
			expectErr(t, 403, apiv1.CodePermissionDenied)
	} else {
		t.Fatalf("API credential: %d %s", cr.status, cr.body)
	}
	// Update and delete with If-Match.
	ok(viewer.do("GET", base, nil, nil), 200, apiv1.SchemaDNSDomain, &d)
	req.DefaultTTL = 300
	operator.do("PUT", base, req, nil).expectErr(t, 422, apiv1.CodeFailedPrecondition)
	ok(operator.do("PUT", base, req, map[string]string{"If-Match": apiv1.ETag(d.Revision)}), 200, apiv1.SchemaDNSDomain, &d)
	if d.DefaultTTL != 300 {
		t.Errorf("update %+v", d)
	}
	viewer.do("DELETE", base, nil, map[string]string{"If-Match": apiv1.ETag(d.Revision)}).expectErr(t, 403, apiv1.CodePermissionDenied)
	if r := owner.do("DELETE", base, nil, map[string]string{"If-Match": apiv1.ETag(d.Revision)}); r.status != 204 {
		t.Fatalf("delete %d %s", r.status, r.body)
	}
	owner.do("GET", base, nil, nil).expectErr(t, 404, apiv1.CodeNotFound)
}

package v1

import (
	"errors"
	"strings"
	"testing"
)

func TestEdgeCheckContracts(t *testing.T) {
	checkGolden(t, "edge_check_request.json", SchemaEdgeCheckRequest, &EdgeCheckRequest{Schema: SchemaEdgeCheckRequest, DraftID: fixedID(PrefixDraft, 7),
		URL: "https://cdn.example.com/docs/a.js?v=1", Method: "GET", ClientIP: "192.0.2.1", Origin: "https://app.example.com", AcceptEncoding: "br, gzip"},
		func() any { return &EdgeCheckRequest{} })
	checkGolden(t, "edge_check.json", SchemaEdgeCheck, &EdgeCheck{Schema: SchemaEdgeCheck, ServiceID: fixedID(PrefixService, 8), DraftID: fixedID(PrefixDraft, 7),
		Revision: 3, Status: 200, Steps: []EdgeCheckStep{{Step: EdgeStepRoute, Result: EdgeCheckPass},
			{Step: EdgeStepRateLimit, Result: EdgeCheckNotChecked, Reason: "counted_on_servers", Message: "each server counts requests itself"},
			{Step: EdgeStepRule, Result: EdgeCheckPass}, {Step: EdgeStepContent, Result: EdgeCheckPass}},
		Rule:    &EdgeCheckRule{Index: 0, Name: "assets"},
		Cache:   &EdgeCheckCache{Mode: EdgeCheckCached, TTLSeconds: 86400, TTLFrom: "rule", NotFoundTTLSeconds: 30, RedirectTTLSeconds: 300},
		Headers: []HeaderValue{{Name: "X-Frame-Options", Value: "DENY"}}, Notes: []string{"a note"}}, func() any { return &EdgeCheck{} })
}

func TestEdgeCheckRequestValidate(t *testing.T) {
	ok := EdgeCheckRequest{Schema: SchemaEdgeCheckRequest, URL: "http://cdn.example.com:8080/a%2Fb?x=%20"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	set := func(f func(r *EdgeCheckRequest)) EdgeCheckRequest { r := ok; f(&r); return r }
	url := func(u string) EdgeCheckRequest { return set(func(r *EdgeCheckRequest) { r.URL = u }) }
	for _, c := range []struct {
		field string
		req   EdgeCheckRequest
	}{
		{"url", url("")}, {"url", url("/a?secret")}, {"url", url("ftp://a.example/secret")}, {"url", url("https:///secret")}, {"url", url("https:secret")},
		{"url", url("https://u:secret@a.example/")}, {"url", url("https://a.example/#secret")}, {"url", url("https://a.example/ secret")},
		{"url", url("https://a.example/%zzsecret")}, {"url", url("https://a.example/\nsecret")}, {"url", url("https://a.example/secret" + strings.Repeat("a", maxEdgeCheckURL))},
		{"method", set(func(r *EdgeCheckRequest) { r.Method = "get" })}, {"client_ip", set(func(r *EdgeCheckRequest) { r.ClientIP = "192.0.2.0/24" })},
		{"client_ip", set(func(r *EdgeCheckRequest) { r.ClientIP = "fe80::1%eth0" })}, {"origin", set(func(r *EdgeCheckRequest) { r.Origin = "a\r\nb" })},
		{"accept_encoding", set(func(r *EdgeCheckRequest) { r.AcceptEncoding = strings.Repeat("a", maxEdgeCheckHeader+1) })},
		{"draft_id", set(func(r *EdgeCheckRequest) { r.DraftID = "x" })},
	} {
		var e *Error
		if err := c.req.Validate(); !errors.As(err, &e) || e.Field != c.field || strings.Contains(e.Message, "secret") {
			t.Errorf("%s: %v", c.field, err)
		}
	}
}

package mcpfleet_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/acmedns"
	"eridian/internal/auth"
	"eridian/internal/dnshost"
	"eridian/internal/store"
)

// TestEridianProviderThroughMCP (card D4 gaps): eridian_dns_provider_change
// offers kind eridian and creates such a provider without auth_ref, settings
// or nameservers when its zones are hosted domains; the controller refuses
// a zone that is not hosted.
func TestEridianProviderThroughMCP(t *testing.T) {
	f, _ := dnsFixture(t, func(a *auth.Service, st *store.Store, hosted *dnshost.Service, next http.Handler) http.Handler {
		dnsp := acmedns.New(auth.Static(st), acmedns.Options{})
		dnsp.UseHosted(hosted)
		api := http.NewServeMux()
		dnsp.Routes(api, a)
		p := a.Protect(api)
		mux := http.NewServeMux()
		mux.Handle("/api/v1/dns-providers", p)
		mux.Handle("/api/v1/dns-providers/", p)
		mux.Handle("/api/v1/dns-provider-kinds", p)
		mux.Handle("/", next)
		return mux
	})
	const tool = "eridian_dns_provider_change"
	for _, d := range f.reg.ToolDocs() {
		if d.Name != tool {
			continue
		}
		var s struct {
			Properties map[string]struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(d.InputSchema, &s); err != nil {
			t.Fatal(err)
		}
		if kinds := s.Properties["fields"].Properties["kind"].Enum; !slices.Contains(kinds, "eridian") || !slices.Contains(kinds, "cloudflare") {
			t.Fatalf("fields.kind enum %v", kinds)
		}
	}
	// Card D8: a provider of kind eridian writes into hosted domains, so it
	// needs dns.edit besides cluster.edit.
	plain := f.connect(f.issue("editor", editorPerms...).Token)
	noDNS := map[string]any{"action": "create", "fields": map[string]any{"name": "hosted-nodns", "kind": "eridian", "zones": []string{"example.com"}}}
	npv := call[resChange](t, plain, tool, noDNS)
	if e := callErr(t, plain, tool, applyArgs(noDNS, npv.Confirmation)); e.Code != apiv1.CodePermissionDenied {
		t.Fatalf("without dns.edit: %+v", e)
	}
	cs := f.connect(f.issue("dns editor", append(slices.Clone(editorPerms), "dns.read", "dns.edit")...).Token)
	// Not a hosted domain: the preview passes the request's own checks, the
	// controller refuses on apply.
	bad := map[string]any{"action": "create", "fields": map[string]any{"name": "hosted-bad", "kind": "eridian", "zones": []string{"other.example.org"}}}
	pv := call[resChange](t, cs, tool, bad)
	if e := callErr(t, cs, tool, applyArgs(bad, pv.Confirmation)); e.Code != apiv1.CodeFailedPrecondition {
		t.Fatalf("zone not hosted: %+v", e)
	}

	cr := previewApply[resChange](t, cs, tool, map[string]any{"action": "create", "fields": map[string]any{"name": "hosted", "kind": "eridian",
		"zones": []string{"example.com"}}})
	r := *cr.Result
	if r["kind"] != "eridian" || (r["auth_ref"] != nil && r["auth_ref"] != "") || len(r["zones"].([]any)) != 1 {
		t.Fatalf("created %v", r)
	}
	// test checks the hosted domain (no sign-in).
	tr := previewApply[resChange](t, cs, tool, map[string]any{"action": "test", "id": r["id"]})
	if lt, _ := (*tr.Result)["last_test"].(map[string]any); lt == nil {
		t.Fatalf("test result %v", *tr.Result)
	}
}

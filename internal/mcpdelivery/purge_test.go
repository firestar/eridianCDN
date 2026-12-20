package mcpdelivery_test

import (
	"encoding/json"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpdelivery"
)

// TestPurgePreview: the MCP purge preview is the controller's dry run
// (card PG4) — it records nothing, carries the next sequence, and a share
// service explains that a purge does not apply.
func TestPurgePreview(t *testing.T) {
	f := newFixture(t)
	ed := f.connect(f.issue(f.owner, ownerPassword, allPerms...))
	var px apiv1.Service
	f.owner.ok("POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "media",
		Domains: []string{"media.example.test"}, PathPrefix: "/v/", Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
		Cache:  &apiv1.CachePolicy{DefaultTTLSeconds: 60},
		Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{{Name: "origin", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.test"}}},
	}, nil, &px)

	args := map[string]any{"service_id": px.ID, "paths": []string{"/v/b.mp4", "/v/a.mp4"}}
	pv := ed.preview("eridian_delivery_purge", args)
	var p mcpdelivery.PurgePreview
	must(t, json.Unmarshal(pv.Preview, &p))
	if !p.Effect.Applies || p.Effect.NextSeq != 1 || p.Effect.Scope != apiv1.PurgeScopePaths || p.Request.Paths[0] != "/v/a.mp4" ||
		!strings.Contains(strings.Join(pv.Impact.Summary, "|"), "2 exact paths") {
		t.Fatalf("preview: %+v %+v", p.Effect, pv.Impact)
	}
	var sc apiv1.ServiceCache
	f.owner.ok("GET", "/api/v1/services/"+px.ID+"/purges", nil, nil, &sc)
	if sc.Seq != 0 {
		t.Fatalf("preview recorded a purge: %+v", sc)
	}
	var res apiv1.CachePurge
	ed.confirm("eridian_delivery_purge", args, pv, &res)
	if res.Seq != 1 {
		t.Fatalf("purge: %+v", res)
	}

	share := ed.preview("eridian_delivery_purge", map[string]any{"service_id": f.newService(ed), "all": true})
	must(t, json.Unmarshal(share.Preview, &p))
	if p.Effect.Applies || len(share.Impact.Warnings) != 1 || !strings.Contains(share.Impact.Warnings[0], "local share copy") {
		t.Fatalf("share preview: %+v %+v", p.Effect, share.Impact)
	}
}

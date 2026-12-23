package publish

import (
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestOnlyAddedProblemsRefuse: a write is refused for what it adds, not for
// a state it finds. The edges fail closed either way.
func TestOnlyAddedProblemsRefuse(t *testing.T) {
	f := newEdgeFixture(t, 3, nil)
	n := f.nodes
	db := map[string]string{n[0]: "a", n[1]: "a", n[2]: ""}
	old := map[string]bool{}
	f.pub.opts.EdgeReports = func(id string) (apiv1.EdgeReport, bool) {
		rep := apiv1.EdgeReport{Features: apiv1.EdgeFeatureList, GeoIPSHA256: db[id]}
		if old[id] {
			rep = apiv1.EdgeReport{}
		}
		return rep, true
	}
	spec := proxyRequest("web", []string{"www.example.test"}, n[:2])
	spec.Access = &apiv1.AccessRules{DenyCountries: []string{"FR"}, DenyIPs: []string{"192.0.2.1"}}
	sv, err := f.pub.CreateService(f.ctx, f.owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	put := func(edit func(r *apiv1.ServiceRequest), opts ...WriteOption) error {
		r := specOf(sv)
		r.EdgeFeatures = r.CloneFeatures()
		edit(&r)
		next, err := f.pub.UpdateService(f.ctx, f.owner, sv.ID, sv.Revision, r, opts...)
		if err == nil {
			sv = next
		}
		return err
	}
	// One edge loses its database: other settings can still change.
	db[n[1]] = ""
	more := func(r *apiv1.ServiceRequest) { r.Access.DenyIPs = append(r.Access.DenyIPs, "192.0.2.2") }
	d := f.draft(sv.ID, func() apiv1.ServiceRequest {
		r := specOf(sv)
		r.EdgeFeatures = r.CloneFeatures()
		more(&r)
		return r
	}())
	if pv := f.preview(d); !pv.Valid || find(pv, "country_database_loading") == nil || find(pv, "country_database_loading").Severity != apiv1.SeverityWarning {
		t.Errorf("preview valid %v: %+v", pv.Valid, pv.Problems)
	}
	if err := put(more); err != nil {
		t.Errorf("adding an address: %v", err)
	}
	// A server without the database that the change adds is a new problem.
	// A refused write does not start the loading, so the error says what does.
	err = put(func(r *apiv1.ServiceRequest) { r.Targets.NodeIDs = n })
	wantRefusal(t, err, "access.deny_countries", "country_database_loading")
	if err != nil && !strings.Contains(err.Error(), "save this change as a draft") {
		t.Errorf("no way out named: %v", err)
	}

	// Every edge old: the description still changes; one more protection
	// that they lack does not.
	old[n[0]], old[n[1]] = true, true
	if err := put(func(r *apiv1.ServiceRequest) { r.Description = "x" }); err != nil {
		t.Errorf("description: %v", err)
	}
	wantRefusal(t, put(func(r *apiv1.ServiceRequest) { r.SignedURLs = signedBy(1).SignedURLs }), "signed_urls", "unsupported")
}

// TestOldParentStaysEditable: a parent whose edges are all old is served
// nowhere, but that is no reason to refuse an unrelated change.
func TestOldParentStaysEditable(t *testing.T) {
	f := newEdgeFixture(t, 2, map[int][]apiv1.EdgeFeature{1: nil, 2: apiv1.EdgeFeatureList})
	root, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("root", []string{"www.example.test"}, f.nodes[:1]))
	if err != nil {
		t.Fatal(err)
	}
	private := proxyRequest("private", []string{"www.example.test"}, f.nodes[1:])
	private.PathPrefix, private.EdgeFeatures = "/private/", signedBy(1)
	if _, err := f.pub.CreateService(f.ctx, f.owner, private); err != nil {
		t.Fatal(err)
	}
	r := specOf(root)
	r.Description = "x"
	if _, err := f.pub.UpdateService(f.ctx, f.owner, root.ID, 1, r); err != nil {
		t.Error(err)
	}
	r.Name, r.Domains, r.PathPrefix = "second", []string{"www.example.test", "b.example.test"}, "/p/"
	if _, err := f.pub.CreateService(f.ctx, f.owner, r); err != nil {
		t.Errorf("a service without a protected path below it: %v", err)
	}
}

// TestRollbackIsNeverRefusedForEdges: restoring protection beats serving.
func TestRollbackIsNeverRefusedForEdges(t *testing.T) {
	f := newEdgeFixture(t, 1, nil)
	rep := apiv1.EdgeReport{Features: apiv1.EdgeFeatureList, GeoIPSHA256: "a"}
	f.pub.opts.EdgeReports = func(string) (apiv1.EdgeReport, bool) { return rep, true }
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	spec.EdgeFeatures = signedBy(1)
	spec.Access = &apiv1.AccessRules{DenyCountries: []string{"FR"}}
	sv, err := f.pub.CreateService(f.ctx, f.owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []apiv1.EdgeReport{{Features: apiv1.EdgeFeatureList}, {}} {
		rep.GeoIPSHA256, rep.Features = "a", apiv1.EdgeFeatureList
		open := spec
		open.EdgeFeatures = apiv1.EdgeFeatures{}
		d := f.draft(sv.ID, open)
		ro, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{}, AllowUnprotect)
		if err != nil {
			t.Fatal(err)
		}
		rep = state
		if _, err := f.pub.ActOnRollout(f.ctx, f.owner, sv.ID, ro.Revision, ActionRollback); err != nil {
			t.Errorf("edges report %+v: %v", state, err)
		}
		if got, _ := f.pub.GetService(f.ctx, sv.ID); got.SignedURLs == nil || !got.Access.Countries() {
			t.Error("the protection is not back")
		}
	}
}

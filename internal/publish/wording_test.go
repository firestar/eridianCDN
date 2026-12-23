package publish

import (
	"regexp"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestPreviewCountsServersInWords: one server "runs", several "run".
func TestPreviewCountsServersInWords(t *testing.T) {
	all := apiv1.EdgeFeatureList
	one, many := regexp.MustCompile(`\b1 servers|\b1 server (run|need|are) |upgrade them`), regexp.MustCompile(`\b[2-9] server |servers (runs|needs|is) |upgrade it`)
	for _, c := range []struct {
		have map[int][]apiv1.EdgeFeature
		bad  *regexp.Regexp
		says string
	}{
		{map[int][]apiv1.EdgeFeature{1: all, 2: all, 3: nil}, one, "1 server runs a version without"},
		{map[int][]apiv1.EdgeFeature{1: all, 2: nil, 3: nil}, many, "2 servers run a version without"},
	} {
		f := newEdgeFixture(t, 3, c.have)
		if _, err := f.pub.CreateService(f.ctx, f.owner, proxyRequest("root", []string{"www.example.test"}, f.nodes)); err != nil {
			t.Fatal(err)
		}
		spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
		spec.PathPrefix, spec.EdgeFeatures = "/private/", signedBy(1)
		spec.RateLimit = &apiv1.RateLimit{Requests: 1, WindowSeconds: 1}
		found := 0
		for _, p := range f.preview(f.draft("", spec)).Problems {
			if c.bad.MatchString(p.Message) {
				t.Errorf("%s", p.Message)
			}
			if regexp.MustCompile(c.says + "|" + regexp.QuoteMeta(c.says[:len(c.says)-len("a version without")]+"an older version")).MatchString(p.Message) {
				found++
			}
		}
		if found != 3 { // the protection, the limit, and the parent
			t.Errorf("%d messages say %q", found, c.says)
		}
		// Nobody can serve it.
		spec.Targets.NodeIDs = f.nodes[2:]
		if p := find(f.preview(f.draft("", spec)), "unsupported"); p == nil || !regexp.MustCompile(`: \S+ runs a version without .*upgrade it first`).MatchString(p.Message) {
			t.Errorf("only old: %+v", p)
		}
	}
	f := newEdgeFixture(t, 2, nil)
	for n, want := range map[int]string{1: `^1 server needs the country database \(\d+ MB\);`, 2: `^2 servers need the country database \(\d+ MB each\);`} {
		spec := proxyRequest("web", []string{"www.example.test"}, f.nodes[:n])
		spec.Access = &apiv1.AccessRules{DenyCountries: []string{"FR"}}
		if p := find(f.preview(f.draft("", spec)), "country_database_traffic"); p == nil || !regexp.MustCompile(want).MatchString(p.Message) {
			t.Errorf("%d: %+v", n, p)
		}
	}
}

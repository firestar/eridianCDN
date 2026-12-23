package publish

import (
	"io"
	"net/http"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestGuardedPathVariants: some origin servers drop a ";parameter", a
// stream name, or dots and spaces at the end of a segment, so
// "/private;x/" is "/private/" to them.
func TestGuardedPathVariants(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.URL.EscapedPath()) })
	const host = "p.example.test"
	sv := proxyService(1, host, "/", policy(60), upstream("o", o.URL))
	sv.GuardedPrefixes = []string{"/private/deep/", "/a;b/"}
	f := newProxyFixture(t, "", sv)
	for _, p := range []string{"/private;x/deep/f", "/private/deep;/f", "/private/deep;x=1", "/private./deep/f", "/private/deep%20/f", "/private/deep..%20./f",
		"/PRIVATE;X/Deep.;y/f", "/private%3Bx/deep/f", "/x/..;/private/deep/f", "/;x/private/deep/f", "/private/.;x/deep/f", "/private/deep::$INDEX_ALLOCATION/f", "/a;b/f",
		// Dot segments in another spelling, or decoded once more by a proxy
		// in front of the origin.
		"/x/..%252Fprivate/deep/f", "/x/%252e%252e/private/deep/f", "/x/%25252e%25252e/private/deep/f",
		"/x/%25c0%25ae%25c0%25ae/private/deep/f", "/x/%25u002e%25u002e/private/deep/f", "/x/%EF%BC%8E%EF%BC%8E/private/deep/f"} {
		if r := rawPath(t, f.srv, host, p); !protected(r) {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	if n := o.count(); n != 0 {
		t.Errorf("%d requests reached the origin", n)
	}
	for _, p := range []string{"/private;x/other", "/privat.e/deep/f", "/private/deeper;x/f", "/a/f;v=1", "/img./x.", "/100%25/private/deep.txt"} {
		if r := rawPath(t, f.srv, host, p); r.code != 200 {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	// Without guarded prefixes nothing changes.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].GuardedPrefixes = nil })
	if r := rawPath(t, f.srv, host, "/private;x/deep/f"); r.code != 200 {
		t.Errorf("no guards: %d %s", r.code, r.body)
	}
}

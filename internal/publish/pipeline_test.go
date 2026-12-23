package publish

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// rawPath asks f's server for path exactly as written, without the
// client's cleaning.
func rawPath(t *testing.T, srv *httptest.Server, host, path string) resp {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", path, host)
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, string(b), res.Header}
}

func protected(r resp) bool {
	return r.code == http.StatusForbidden && strings.Contains(r.body, `"reason":"path_protected"`) && r.h.Get("Cache-Control") == "no-store"
}

// TestGuardedPrefixes: the service that covers a protected path refuses it
// in every spelling, whether the protected service is missing on this edge
// or only bound to the other listener.
func TestGuardedPrefixes(t *testing.T) {
	f := newFixture(t)
	const host = "a.example.test"
	for _, p := range []string{"private/x.txt", "Private/x.txt", "privateer/x.txt", "private.txt"} {
		write(t, filepath.Join(f.dirA, "site", p), "content of "+p)
	}
	if r := f.do("GET", host, "/private/x.txt"); r.code != 200 {
		t.Fatalf("before: %+v", r)
	}
	guard := func(s *apiv1.ClusterSnapshot) {
		s.Services[0].GuardedPrefixes, s.Services[0].Requires = []string{"/private/", "/\u212Aeys/"}, []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes}
	}
	f.snap.update(guard)
	for _, p := range []string{"/private/x.txt", "/private/", "/private", "/PRIVATE/x.txt", "/Private/x.txt", "/%70rivate/x.txt", "/private%2Fx.txt",
		"/private%2fx.txt", "/private/missing", "/private/x.txt?a=1", "/Keys/a", "/keys/a", "/%E2%84%AAeys/a"} {
		if r := rawPath(t, f.srv, host, p); !protected(r) {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	// Spellings the path check refuses anyway must never get through.
	for _, p := range []string{"//private/x.txt", "/./private/x.txt", "/docs/../private/x.txt", "/docs%2F..%2Fprivate/x.txt", `/private\x.txt`, "/private./x.txt",
		"/private%00/x.txt"} {
		if r := rawPath(t, f.srv, host, p); r.code == 200 || strings.Contains(r.body, "content of") {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	for _, p := range []string{"/privateer/x.txt", "/private.txt", "/docs/guide.txt"} {
		if r := f.do("GET", host, p); r.code != 200 {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	if r := f.do("HEAD", host, "/private/x.txt"); r.code != 403 {
		t.Errorf("HEAD: %d", r.code)
	}
	if ok, why := f.edge.ServiceStatus(id(apiv1.PrefixService, 1)); !ok {
		t.Errorf("the parent itself is not serving: %s", why)
	}

	// The protected service is here, but on HTTPS only.
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[0].Listeners = []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}
		child := nodeService(3, id(apiv1.PrefixShare, 2), []string{host}, "/private/", apiv1.ListenerHTTPS)
		s.Services = append(s.Services, child)
	})
	if r := f.do("GET", host, "/private/data.bin"); !protected(r) {
		t.Errorf("http: %d %s", r.code, r.body)
	}
	tls := httptest.NewServer(f.edge.Handler(apiv1.ListenerHTTPS))
	defer tls.Close()
	if r := rawPath(t, tls, host, "/private/data.bin"); r.code != 200 {
		t.Errorf("https: %d %s", r.code, r.body)
	}
	if r := rawPath(t, tls, host, "/PRIVATE/data.bin"); !protected(r) { // the child's prefix has letter case, the guard has not
		t.Errorf("https, other letter case: %d %s", r.code, r.body)
	}
}

// TestGuardedProxyParent: a refused path never reaches the origin, with an
// encoded slash neither.
func TestGuardedProxyParent(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.URL.EscapedPath()) })
	sv := proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL))
	sv.GuardedPrefixes = []string{"/private/"} // Requires left out: the edge finds out itself
	f := newProxyFixture(t, "", sv)
	for _, p := range []string{"/private/x", "/private%2Fx", "/PRIVATE%2fx", "/private"} {
		if r := rawPath(t, f.srv, "p.example.test", p); !protected(r) {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	if n := o.count(); n != 0 {
		t.Errorf("%d requests reached the origin", n)
	}
	// Encoded twice is another name, and stays one at the origin.
	if r := rawPath(t, f.srv, "p.example.test", "/%2570rivate/x"); r.code != 200 || r.body != "/%2570rivate/x" {
		t.Errorf("double encoding: %d %s", r.code, r.body)
	}
}

// TestUnknownProtectionIsRefused: what an edge cannot protect it does not
// serve, not even in the drain grace; ordinary services are not affected.
func TestUnknownProtectionIsRefused(t *testing.T) {
	f := newFixture(t)
	f.edge.Features = []apiv1.EdgeFeature{apiv1.FeatureGuardedPrefixes} // a build with none of the others
	const host = "a.example.test"
	for name, c := range map[string]struct {
		edit func(sv *apiv1.NodeService)
		want string
	}{
		"a future feature": {func(sv *apiv1.NodeService) { sv.Requires = []apiv1.EdgeFeature{"signed_cookies"} }, "this edge does not support signed_cookies"},
		"signed URLs": {func(sv *apiv1.NodeService) {
			sv.SignedURLs = &apiv1.SignedURLs{KeyIDs: []string{vid(apiv1.PrefixStoredCredential, 1)}, MaxLifetimeSeconds: 60}
		}, "this edge does not support signed_urls"},
		"IP rules": {func(sv *apiv1.NodeService) { sv.Access = &apiv1.AccessRules{DenyIPs: []string{"192.0.2.1"}} }, "this edge does not support access_rules"},
	} {
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services[0].Requires, s.Services[0].EdgeFeatures = nil, apiv1.EdgeFeatures{}
			c.edit(&s.Services[0])
		})
		if r := f.do("GET", host, "/"); r.code != 503 || !strings.Contains(r.body, c.want) || r.h.Get("Retry-After") == "" {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
		if ok, why := f.edge.ServiceStatus(id(apiv1.PrefixService, 1)); ok || why != c.want {
			t.Errorf("%s: status %v %q", name, ok, why)
		}
		if r := f.do("GET", "b.example.test", "/files/data.bin"); r.code != 200 {
			t.Errorf("%s: another service answers %d", name, r.code)
		}
	}
	f.edge.Grace = func() bool { return true }
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Node.Delivery = apiv1.DeliveryDraining })
	if r := f.do("GET", host, "/"); r.code != 503 {
		t.Errorf("in the drain grace: %d", r.code)
	}
	if r := f.do("GET", "b.example.test", "/files/data.bin"); r.code != 200 {
		t.Errorf("the grace does not hold for ordinary services: %d", r.code)
	}
}

// TestUnreadableProtection: an edge that has the features but cannot read a
// protecting setting answers 503 and keeps the path; it does not leave it
// to a shorter prefix. Another unreadable setting is only switched off.
func TestUnreadableProtection(t *testing.T) {
	f := newFixture(t)
	f.edge.Features = apiv1.EdgeFeatureList
	const host = "a.example.test"
	write(t, filepath.Join(f.dirA, "site", "in", "x.txt"), "parent's")
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		child := nodeService(3, id(apiv1.PrefixShare, 2), []string{host}, "/in/", apiv1.ListenerHTTP)
		child.Access = &apiv1.AccessRules{DenyIPs: []string{"not an address"}}
		s.Services = append(s.Services, child)
	})
	if r := f.do("GET", host, "/in/x.txt"); r.code != 503 || !strings.Contains(r.body, errEdgeSettings.Error()) {
		t.Errorf("broken protection: %d %s", r.code, r.body)
	}
	if ok, _ := f.edge.ServiceStatus(id(apiv1.PrefixService, 3)); ok {
		t.Error("broken protection reported as serving")
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[2].EdgeFeatures = apiv1.EdgeFeatures{Compression: &apiv1.Compression{Mode: "zstd"}, RateLimit: &apiv1.RateLimit{}}
	})
	if r := f.do("GET", host, "/in/data.bin"); r.code != 200 {
		t.Errorf("unreadable compression stops the service: %d %s", r.code, r.body)
	}
	// A protection the service names but does not have.
	for _, name := range []apiv1.EdgeFeature{apiv1.FeatureSignedURLs, apiv1.FeatureAccessRules, apiv1.FeatureCountryRules, apiv1.FeatureGuardedPrefixes, apiv1.FeatureUnreadable} {
		f.snap.update(func(s *apiv1.ClusterSnapshot) {
			s.Services[2].EdgeFeatures, s.Services[2].Requires = apiv1.EdgeFeatures{}, []apiv1.EdgeFeature{name}
		})
		if r := f.do("GET", host, "/in/data.bin"); r.code != 503 {
			t.Errorf("requires %s without settings: %d", name, r.code)
		}
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[2].Requires = nil })
	// Features on, but the steps are not built: still nothing is served.
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[2].EdgeFeatures = apiv1.EdgeFeatures{SignedURLs: &apiv1.SignedURLs{KeyIDs: []string{vid(apiv1.PrefixStoredCredential, 1)}, MaxLifetimeSeconds: 60}}
	})
	if r := f.do("GET", host, "/in/data.bin"); r.code != 503 {
		t.Errorf("signed service without keys: %d", r.code)
	}
}

// TestSignedServiceRefusesEncodedSlash: %2F and / are two objects of an
// upstream but one path to a signature.
func TestSignedServiceRefusesEncodedSlash(t *testing.T) {
	e := &Edge{}
	signed := apiv1.NodeService{EdgeFeatures: apiv1.EdgeFeatures{SignedURLs: &apiv1.SignedURLs{}}}
	for _, c := range []struct {
		svc    apiv1.NodeService
		target string
		refuse bool
	}{
		{signed, "/a%2Fb?eri_sig=x", true}, {signed, "/a%2fb", true}, {signed, "/a/%2F", true},
		{signed, "/a/b?u=%2F", false}, {signed, "/a%252Fb", false}, {signed, "/a%20b", false}, {apiv1.NodeService{}, "/a%2Fb", false},
	} {
		w, r := httptest.NewRecorder(), httptest.NewRequest("GET", c.target, nil)
		st := &reqState{edge: e, rt: &route{svc: c.svc, rules: &edgeRules{}}}
		if got := e.checkEncodedSlash(w, r, st); got != c.refuse {
			t.Errorf("%s: refused %v", c.target, got)
		}
		if c.refuse && (w.Code != 403 || !strings.Contains(w.Body.String(), `"reason":"encoded_slash"`) || st.reason != "encoded_slash") {
			t.Errorf("%s: %d %s", c.target, w.Code, w.Body)
		}
	}
}

func TestBuiltFeatures(t *testing.T) {
	built := BuiltFeatures()
	if !slices.Contains(built, apiv1.FeatureGuardedPrefixes) {
		t.Error("guarded_prefixes is not reported")
	}
	for _, f := range built {
		if !slices.Contains(apiv1.EdgeFeatureList, f) {
			t.Errorf("unknown feature %q", f)
		}
	}
	rep := (&Edge{}).Report()
	if !slices.Equal(rep.Features, built) {
		t.Errorf("report %v, built %v", rep.Features, built)
	}
	built[0] = "changed"
	if BuiltFeatures()[0] == "changed" {
		t.Error("BuiltFeatures hands out its own slice")
	}
}

// ---- writers and content ----

// sendfileWriter stands in for net/http's writer: it records what ReadFrom
// gets, which decides whether the kernel copies the file.
type sendfileWriter struct {
	*httptest.ResponseRecorder
	from []io.Reader
}

func (w *sendfileWriter) ReadFrom(r io.Reader) (int64, error) {
	w.from = append(w.from, r)
	return io.Copy(struct{ io.Writer }{w.ResponseRecorder}, r)
}

func (w *sendfileWriter) sentFile() bool {
	if len(w.from) != 1 {
		return false
	}
	l, ok := w.from[0].(*io.LimitedReader)
	if !ok {
		return false
	}
	_, ok = l.R.(*os.File)
	return ok
}

func TestPipelineKeepsSendfile(t *testing.T) {
	f := newFixture(t)
	get := func(h http.Handler, host, path string) *sendfileWriter {
		w := &sendfileWriter{ResponseRecorder: httptest.NewRecorder()}
		r := httptest.NewRequest("GET", path, nil)
		r.Host = host
		h.ServeHTTP(w, r)
		return w
	}
	if w := get(f.edge.Handler(apiv1.ListenerHTTP), "b.example.test", "/files/data.bin"); w.Code != 200 || w.Body.String() != "0123456789abcdef" || !w.sentFile() {
		t.Errorf("share file: %d %q, ReadFrom got %T", w.Code, w.Body, w.from)
	}
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "cached body") })
	p := newProxyFixture(t, "", proxyService(1, "p.example.test", "/", policy(60), upstream("o", o.URL)))
	for _, state := range []string{"MISS", "HIT"} {
		if w := get(p.edge.Handler(apiv1.ListenerHTTP), "p.example.test", "/x"); w.Code != 200 || w.Header().Get("X-Cache") != state || !w.sentFile() {
			t.Errorf("cache %s: %d %s, ReadFrom got %T", state, w.Code, w.Header().Get("X-Cache"), w.from)
		}
	}
	// A hookWriter in between, as header and log steps use it.
	calls := 0
	base := &sendfileWriter{ResponseRecorder: httptest.NewRecorder()}
	hw := &hookWriter{ResponseWriter: base, before: func(h http.Header, status int) {
		calls++
		h.Set("X-Status", http.StatusText(status))
	}}
	r := httptest.NewRequest("GET", "/files/data.bin", nil)
	r.Host = "b.example.test"
	f.edge.Handler(apiv1.ListenerHTTP).ServeHTTP(hw, r)
	if !base.sentFile() || calls != 1 || base.Header().Get("X-Status") != "OK" {
		t.Errorf("hookWriter: ReadFrom got %T, %d calls, header %q", base.from, calls, base.Header().Get("X-Status"))
	}
}

func TestHookWriter(t *testing.T) {
	var got []int
	rec := httptest.NewRecorder()
	w := &hookWriter{ResponseWriter: rec, before: func(h http.Header, status int) { got = append(got, status); h.Set("X-A", "1") }}
	w.WriteHeader(http.StatusEarlyHints)
	if len(got) != 0 {
		t.Error("an interim answer ran the hook")
	}
	w = &hookWriter{ResponseWriter: httptest.NewRecorder(), before: w.before}
	w.WriteHeader(404)
	io.WriteString(w, "x")
	io.Copy(w, strings.NewReader("y"))
	if !slices.Equal(got, []int{404}) || w.Header().Get("X-A") != "1" {
		t.Errorf("hook ran with %v", got)
	}
	if http.NewResponseController(w).Flush() != nil {
		t.Error("the writer below is not reachable")
	}
}

func TestEntityIdentity(t *testing.T) {
	at := time.Unix(1, 0)
	a := entity{path: "/s/a", size: 1, mod: at}
	for _, b := range []entity{{path: "/s/b", size: 1, mod: at}, {path: "/s/a", size: 2, mod: at}, {path: "/s/a", size: 1, mod: at.Add(1)}, {body: "/s/a", size: 1, mod: at}} {
		if a.identity() == b.identity() {
			t.Errorf("%+v and %+v have one identity", a, b)
		}
	}
	// A revalidated cache entry has new headers but the same body.
	if (&entity{body: "k-1", mod: at}).identity() != (&entity{body: "k-1", mod: at.Add(time.Hour)}).identity() {
		t.Error("revalidation changes the identity")
	}
}

func TestFoldPath(t *testing.T) {
	for _, c := range [][2]string{{"/Private/", "/private/"}, {"/\u212Aeys", "/keys"}, {"/STRA\u1E9EE", "/stra\u00DFe"}, {"/\u00C9t\u00E9", "/\u00E9T\u00C9"}, {"/\u03A3", "/\u03C2"}} {
		if foldPath(c[0]) != foldPath(c[1]) {
			t.Errorf("%q and %q fold to %q and %q", c[0], c[1], foldPath(c[0]), foldPath(c[1]))
		}
	}
	if foldPath("/a") == foldPath("/b") || foldPath("/plain") != "/plain" {
		t.Error("foldPath")
	}
}

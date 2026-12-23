package publish

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/secrets"
	"eridian/internal/store"
	"eridian/internal/urlsign"
)

// keyring is an edge's signing keys.
type keyring struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (k *keyring) URLKey(id string) ([]byte, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	b, ok := k.m[id]
	return b, ok
}

func (k *keyring) set(m map[string][]byte) { k.mu.Lock(); k.m = m; k.mu.Unlock() }

var (
	keyID1, keyID2 = vid(apiv1.PrefixStoredCredential, 1), vid(apiv1.PrefixStoredCredential, 2)
	signKey1       = bytes.Repeat([]byte{1}, 32)
	signKey2       = bytes.Repeat([]byte{2}, 64)
)

func signing(keys ...string) apiv1.EdgeFeatures {
	return apiv1.EdgeFeatures{SignedURLs: &apiv1.SignedURLs{KeyIDs: keys, MaxLifetimeSeconds: 3600}}
}

// link signs path for service until 10 minutes after t0.
func link(service, path, query string, key []byte, mod ...func(*urlsign.Link)) string {
	l := urlsign.Link{ServiceID: service, Expires: t0.Add(10 * time.Minute).Unix(), Path: path, Query: query}
	for _, m := range mod {
		m(&l)
	}
	return l.Target(key)
}

func folder(p string) func(*urlsign.Link) {
	return func(l *urlsign.Link) { l.Prefix, l.Path = true, p }
}

// below moves the parameters of a folder link to another path.
func below(target, path string) string {
	_, q, _ := strings.Cut(target, "?")
	return path + "?" + q
}

func refusedLink(t *testing.T, what string, r resp, reason urlsign.Reason) {
	t.Helper()
	if r.code != 403 || !strings.Contains(r.body, `"reason":"`+string(reason)+`"`) || !strings.Contains(r.body, `"permission_denied"`) ||
		r.h.Get("Cache-Control") != "no-store" || strings.Contains(r.body, "eri_") {
		t.Errorf("%s: %d %s %v, want %s", what, r.code, r.body, r.h, reason)
	}
}

// noTrace fails when a signature parameter is in any file below dir.
func noTrace(t *testing.T, dir string) {
	t.Helper()
	files := 0
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		files++
		if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("eri_")) || strings.Contains(p, "eri_") {
			t.Errorf("%s has signature parameters", p)
		}
		return nil
	})
	if files == 0 {
		t.Errorf("nothing was stored in %s", dir)
	}
}

func TestSignedProxyService(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.String()+" "+fmt.Sprint(r.Header))
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/gone") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3000, s-maxage=9000")
		fmt.Fprintf(w, "%s?%s", r.URL.Path, r.URL.RawQuery)
	})
	const host = "s.example.test"
	svc := proxyService(1, host, "/media/", policy(0), upstream("o", o.URL))
	svc.EdgeFeatures = signing(keyID1)
	dir := t.TempDir()
	f := newProxyFixture(t, dir, svc)
	var logs syncBuffer
	f.edge.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.proxy.Log = f.edge.Log
	sid := svc.ServiceID
	good := link(sid, "/media/a b.txt", "v=2", signKey1)

	// Without keys: 503, for a good link and for none; never the content.
	status := func(want bool) {
		t.Helper()
		if ok, why := f.edge.ServiceStatus(sid); ok != want {
			t.Errorf("status %v %q", ok, why)
		}
	}
	keys := &keyring{}
	for _, k := range []URLKeys{nil, keys} {
		f.edge.Keys = k
		for _, p := range []string{good, "/media/a%20b.txt"} {
			if r := f.do("GET", host, p); r.code != 503 || r.h.Get("Retry-After") == "" {
				t.Errorf("no keys: %d %s %v", r.code, r.body, r.h)
			}
		}
		status(false)
	}
	keys.set(map[string][]byte{keyID1: signKey1})
	status(true)

	// All valid links share one entry; the origin sees the query alone.
	r := f.do("GET", host, good)
	f.expect(r, 200, "/a b.txt?v=2", "MISS")
	if cc := r.h.Get("Cache-Control"); cc != "private, max-age=600" {
		t.Errorf("Cache-Control %q", cc)
	}
	f.advance(100 * time.Second)
	for what, p := range map[string]string{
		"another expiry": link(sid, "/media/a b.txt", "v=2", signKey1, func(l *urlsign.Link) { l.Expires += 60 }),
		"bound":          link(sid, "/media/a b.txt", "v=2", signKey1, func(l *urlsign.Link) { l.IP = "127.0.0.1" }),
		"folder":         below(link(sid, "", "", signKey1, folder("/media/")), "/media/a%20b.txt") + "&v=2",
	} {
		r := f.do("GET", host, p)
		f.expect(r, 200, "/a b.txt?v=2", "HIT")
		if r.h.Get("Age") != "" || !strings.HasPrefix(r.h.Get("Cache-Control"), "private, max-age=5") {
			t.Errorf("%s: %v", what, r.h)
		}
	}
	if r := f.do("HEAD", host, good); r.code != 200 || r.h.Get("Cache-Control") != "private, max-age=500" {
		t.Errorf("HEAD: %d %v", r.code, r.h)
	}
	if r := f.do("GET", host, good, "Range", "bytes=0-1"); r.code != 206 || r.body != "/a" {
		t.Errorf("range: %d %q", r.code, r.body)
	}
	if n := o.count(); n != 1 {
		t.Errorf("%d origin requests", n)
	}
	// The origin's own error page is content.
	if r := f.do("GET", host, link(sid, "/media/gone", "", signKey1)); r.code != 404 || r.h.Get("Cache-Control") != "private, max-age=300" {
		t.Errorf("404: %d %v", r.code, r.h)
	}

	// Every reason; no refusal reaches the origin.
	before := o.count()
	refusedLink(t, "unsigned", f.do("GET", host, "/media/a%20b.txt"), urlsign.Missing)
	refusedLink(t, "tampered path", f.do("GET", host, strings.Replace(good, "b.txt", "c.txt", 1)), urlsign.Invalid)
	refusedLink(t, "tampered query", f.do("GET", host, strings.Replace(good, "v=2", "v=3", 1)), urlsign.Invalid)
	refusedLink(t, "retired key", f.do("GET", host, link(sid, "/media/a b.txt", "", signKey2)), urlsign.Invalid)
	refusedLink(t, "another service", f.do("GET", host, link(id(apiv1.PrefixService, 2), "/media/a b.txt", "", signKey1)), urlsign.Invalid)
	refusedLink(t, "expired", f.do("GET", host, link(sid, "/media/a b.txt", "", signKey1, func(l *urlsign.Link) { l.Expires = t0.Unix() })), urlsign.Expired)
	refusedLink(t, "too long", f.do("GET", host, link(sid, "/media/a b.txt", "", signKey1, func(l *urlsign.Link) { l.Expires = t0.Add(3 * time.Hour).Unix() })), urlsign.TooLong)
	refusedLink(t, "address", f.do("GET", host, link(sid, "/media/a b.txt", "", signKey1, func(l *urlsign.Link) { l.IP = "192.0.2.1" }),
		"X-Forwarded-For", "192.0.2.1"), urlsign.WrongAddress)
	for _, p := range []string{"/media/a%2Fb", "/media/a%2fb"} {
		if r := rawPath(t, f.srv, host, below(link(sid, "/media/a/b", "", signKey1), p)); r.code != 403 || !strings.Contains(r.body, `"encoded_slash"`) {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	// A folder link does not lead out of its folder at a lenient origin.
	show := link(sid, "", "", signKey1, folder("/media/show/"))
	for _, p := range []string{"..;/", "..;x=1/", "..%20/", "..%252F", "%252e%252e/", ".;/", "a/..;/../"} {
		if r := rawPath(t, f.srv, host, below(show, "/media/show/"+p+"other/secret.txt")); r.code != 403 || !strings.Contains(r.body, `"dot_segment"`) {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	if o.count() != before {
		t.Error("a refused request reached the origin")
	}

	// Rotation. While the second key is on its way, links of the first work
	// and unknown signatures get 503, not a wrong 403.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].EdgeFeatures = signing(keyID1, keyID2) })
	second := link(sid, "/media/a b.txt", "v=2", signKey2)
	f.expect(f.do("GET", host, good), 200, "", "HIT")
	if r := f.do("GET", host, second); r.code != 503 || r.h.Get("Cache-Control") != "no-store" {
		t.Errorf("key not here yet: %d %s", r.code, r.body)
	}
	refusedLink(t, "unsigned, key not here yet", f.do("GET", host, "/media/a%20b.txt"), urlsign.Missing)
	keys.set(map[string][]byte{keyID1: signKey1, keyID2: signKey2})
	f.expect(f.do("GET", host, good), 200, "", "HIT")
	f.expect(f.do("GET", host, second), 200, "", "HIT")
	// A key the service no longer names opens nothing, even if still held.
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[0].EdgeFeatures = signing(keyID2) })
	refusedLink(t, "removed key", f.do("GET", host, good), urlsign.Invalid)
	f.expect(f.do("GET", host, second), 200, "", "HIT")

	mu.Lock()
	defer mu.Unlock()
	if all := strings.Join(seen, "\n"); strings.Contains(all, "eri_") {
		t.Errorf("the origin saw the signature:\n%s", all)
	}
	noTrace(t, dir)
	if l := logs.String(); strings.Contains(l, "eri_") {
		t.Errorf("log: %s", l)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *syncBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// TestSignedCopiesHaveNoSignature: what goes to peers and into a share.
func TestSignedCopiesHaveNoSignature(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=300")
		io.WriteString(w, "body "+r.URL.RawQuery)
	})
	keys := &keyring{m: map[string][]byte{keyID1: signKey1}}

	dir := t.TempDir()
	svc := shareSvc(dir, true, o.URL)
	svc.EdgeFeatures = signing(keyID1)
	f := shareFixture(t, 1, svc)
	f.edge.Keys = keys
	f.expect(f.do("GET", "c.example.test", link(svc.ServiceID, "/v/x", "v=2", signKey1)), 200, "body v=2", "MISS")
	shareIdle(t, f)
	noTrace(t, dir)

	c := newSyncCluster(t, o.URL, 2)
	c.publish(func(sv *apiv1.NodeService) { sv.EdgeFeatures = signing(keyID1) })
	for _, e := range c.edges {
		e.edge.Keys = keys
	}
	a, b := c.edges[0], c.edges[1]
	soon := func(l *urlsign.Link) { l.Expires = time.Now().Add(time.Minute).Unix() }
	later := func(l *urlsign.Link) { l.Expires = time.Now().Add(2 * time.Minute).Unix() }
	if r := a.get(t, link(c.svc.ServiceID, "/v/x", "v=2", signKey1, soon)); r.code != 200 {
		t.Fatalf("A: %d %s", r.code, r.body)
	}
	waitFor(t, "B to store the synced entry", func() bool { return counters(b).SyncIn == 1 })
	if r := b.get(t, link(c.svc.ServiceID, "/v/x", "v=2", signKey1, later)); r.code != 200 || r.h.Get("X-Cache") != "HIT" || r.h.Get(apiv1.HeaderCacheFill) != "peer" {
		t.Errorf("B: %d %s %v", r.code, r.body, r.h)
	}
	if r := b.get(t, "/v/x?v=2"); r.code != 403 {
		t.Errorf("B serves a synced copy unsigned: %d", r.code)
	}
	noTrace(t, b.proxy.Dir)
}

// TestSignedShareService: files, and the redirects that keep the signature:
// all lead to the same service.
func TestSignedShareService(t *testing.T) {
	f := newFixture(t)
	f.edge.Keys = &keyring{m: map[string][]byte{keyID1: signKey1}}
	const host = "b.example.test"
	sid := id(apiv1.PrefixService, 2)
	write(t, filepath.Join(f.dirB, "sub", "index.html"), "index")
	f.snap.update(func(s *apiv1.ClusterSnapshot) {
		s.Services[1].EdgeFeatures, s.Services[1].IndexDocument = signing(keyID1), "index.html"
	})
	r := f.do("GET", host, link(sid, "/files/data.bin", "", signKey1))
	if r.code != 200 || r.body != "0123456789abcdef" || r.h.Get("Cache-Control") != "private, max-age=300" {
		t.Errorf("file: %d %v", r.code, r.h)
	}
	refusedLink(t, "unsigned", f.do("GET", host, "/files/data.bin"), urlsign.Missing)
	refusedLink(t, "unsigned, missing file", f.do("GET", host, "/files/none"), urlsign.Missing)
	if r := f.do("GET", "a.example.test", "/"); r.code != 200 || r.h.Get("Cache-Control") != "" {
		t.Errorf("an ordinary service changed: %d %v", r.code, r.h)
	}
	if r := f.do("POST", host, "/files/data.bin"); r.code != 405 {
		t.Errorf("POST: %d %v", r.code, r.h)
	}

	all := link(sid, "", "", signKey1, folder("/files/"))
	_, params, _ := strings.Cut(all, "?")
	if r := f.do("GET", host, "/files?"+params); r.code != 308 || r.h.Get("Location") != "/files/?"+params {
		t.Errorf("prefix redirect: %d %q", r.code, r.h.Get("Location"))
	}
	r = f.do("GET", host, "/files/sub?"+params)
	if r.code != 301 || r.h.Get("Location") != "/files/sub/?"+params || !strings.HasPrefix(r.h.Get("Cache-Control"), "private") {
		t.Errorf("folder redirect: %d %q %v", r.code, r.h.Get("Location"), r.h)
	}
	if r := f.do("GET", host, r.h.Get("Location")); r.code != 200 || r.body != "index" {
		t.Errorf("after the redirect: %d %s", r.code, r.body)
	}
	f.snap.update(func(s *apiv1.ClusterSnapshot) { s.Services[1].TLS = &apiv1.ServiceTLS{RedirectHTTP: true} })
	if r := f.do("GET", host, all); r.code != 308 || r.h.Get("Location") != "https://"+host+all {
		t.Errorf("HTTPS redirect: %d %q", r.code, r.h.Get("Location"))
	}
}

// TestSignedAnswersStayPrivate: package B's last header step on signed answers, in
// the whole pipeline and with a custom header that says otherwise.
func TestSignedAnswersStayPrivate(t *testing.T) {
	var mu sync.Mutex
	cc := ""
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if cc != "" {
			w.Header().Set("Cache-Control", cc)
		}
		io.WriteString(w, "x")
	})
	svc := proxyService(1, "s.example.test", "/", policy(60), upstream("o", o.URL))
	svc.EdgeFeatures = signing(keyID1)
	custom := svc
	custom.ServiceID, custom.Domains = id(apiv1.PrefixService, 4), []string{"c.example.test"}
	custom.Headers = &apiv1.HeaderRules{HeaderEdits: apiv1.HeaderEdits{Set: []apiv1.HeaderValue{{Name: "Cache-Control", Value: "public, max-age=9999"}}}}
	f := newProxyFixture(t, "", svc, custom)
	f.edge.Keys = &keyring{m: map[string][]byte{keyID1: signKey1}}
	for i, c := range [][3]string{ // origin, plain service, custom header
		{"", "private, max-age=300", "private, max-age=600"},
		{"public, max-age=20", "private, max-age=20", "private, max-age=600"},
		{"public, max-age=7200", "private, max-age=600", "private, max-age=600"},
		{"no-store", "no-store", "private, max-age=600"},
		{"no-cache", "no-cache", "private, max-age=600"},
	} {
		mu.Lock()
		cc = c[0]
		mu.Unlock()
		p := fmt.Sprint("/", i)
		for _, again := range []string{"first", "again"} {
			r1 := f.do("GET", "s.example.test", link(svc.ServiceID, p, "", signKey1))
			r2 := f.do("GET", "c.example.test", link(custom.ServiceID, p, "", signKey1))
			if a, b := r1.h.Get("Cache-Control"), r2.h.Get("Cache-Control"); r1.code != 200 || r2.code != 200 || a != c[1] || b != c[2] || r1.h.Get("Age") != "" {
				t.Errorf("origin %q, %s: %d %q, custom %d %q", c[0], again, r1.code, a, r2.code, b)
			}
		}
	}
	if r := f.do("GET", "c.example.test", "/0"); r.code != 403 || r.h.Get("Cache-Control") != "no-store" {
		t.Errorf("a refusal may be cached: %d %v", r.code, r.h)
	}
}

// ---- controller ----

func TestSigningPreview(t *testing.T) {
	f := newEdgeFixture(t, 1, nil)
	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	spec.EdgeFeatures = signedBy(1)
	if p := find(f.preview(f.draft("", spec)), "signed_over_http"); p == nil || p.Severity != apiv1.SeverityWarning {
		t.Errorf("no warning for plain HTTP: %+v", p)
	}
	for what, edit := range map[string]func(r *apiv1.ServiceRequest){
		"https only": func(r *apiv1.ServiceRequest) { r.Listeners = []apiv1.ListenerKind{apiv1.ListenerHTTPS} },
		"redirect": func(r *apiv1.ServiceRequest) {
			r.Listeners, r.TLS = []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS}, &apiv1.ServiceTLS{RedirectHTTP: true}
		},
		"not signed": func(r *apiv1.ServiceRequest) { r.SignedURLs = nil },
	} {
		s := spec
		edit(&s)
		if p := find(f.preview(f.draft("", s)), "signed_over_http"); p != nil {
			t.Errorf("%s: %+v", what, p)
		}
	}
}

// TestSigningKeyRules: key IDs must name signing keys, and a key in use,
// also only by the previous version during a rollout, is neither replaced
// nor deleted.
func TestSigningKeyRules(t *testing.T) {
	f := newEdgeFixture(t, 2, nil)
	sec := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(t.TempDir(), "secrets")})
	f.pub.RegisterURLKeys(sec)
	secretText := urlsign.FormatKey(signKey1)
	create := func(name, data string) (apiv1.StoredCredential, error) {
		e, _, err := sec.Create(f.ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
			Kind: apiv1.CredentialKindURLSigning, Name: name, Data: json.RawMessage(data)}, "password")
		return e, err
	}
	for _, bad := range []string{`{}`, `{"key":"c2hvcnQ"}`, `{"key":"` + secretText + `","x":1}`, `["` + secretText + `"]`, `{"key":"` + secretText + `!"}`,
		`{"key":"` + strings.Repeat(secretText, 3) + `"}`} {
		if _, err := create("bad", bad); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument || strings.Contains(err.Error(), secretText) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	k1, err := create("one", `{"key":"`+secretText+`="}`)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := create("two", `{"key":"`+urlsign.FormatKey(signKey2)+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := f.pub.URLSigningKey(f.ctx, k1.ID); err != nil || !bytes.Equal(b, signKey1) {
		t.Fatalf("read back: %v", err)
	}
	other := vid(apiv1.PrefixStoredCredential, 7)
	f.put(apiv1.ResourceStoredCredential, other, apiv1.StoredCredential{Schema: apiv1.SchemaStoredCredential, ID: other, Kind: apiv1.CredentialKindOriginS3, Name: "s3"})

	spec := proxyRequest("web", []string{"www.example.test"}, f.nodes)
	for i, wrong := range []string{other, vid(apiv1.PrefixStoredCredential, 9)} {
		spec.EdgeFeatures = signing(k1.ID, wrong)
		_, err := f.pub.CreateService(f.ctx, f.owner, spec)
		var ae *apiv1.Error
		if !errors.As(err, &ae) || ae.Field != "signed_urls.key_ids[1]" {
			t.Errorf("wrong key %d: %v", i, err)
		}
	}
	rotate := func(k apiv1.StoredCredential) error {
		cur, err := sec.Get(f.ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = sec.Rotate(f.ctx, f.owner, k.ID, cur.Revision, apiv1.StoredCredentialRotation{Schema: apiv1.SchemaStoredCredentialRotation,
			Data: json.RawMessage(`{"key":"` + urlsign.FormatKey(bytes.Repeat([]byte{9}, 32)) + `"}`)}, "password")
		return err
	}
	inUse := func(what string, k apiv1.StoredCredential) {
		t.Helper()
		before, _ := f.pub.URLSigningKey(f.ctx, k.ID)
		for _, err := range []error{rotate(k), sec.Delete(f.ctx, f.owner, k.ID, 0)} {
			var ae *apiv1.Error
			if !errors.As(err, &ae) || ae.Details["reason"] != "credential_in_use" {
				t.Errorf("%s: %v", what, err)
			}
		}
		if b, err := f.pub.URLSigningKey(f.ctx, k.ID); err != nil || !bytes.Equal(b, before) {
			t.Errorf("%s: the key changed: %v", what, err)
		}
	}
	spec.EdgeFeatures = signing(k1.ID)
	sv, err := f.pub.CreateService(f.ctx, f.owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	inUse("in use", k1)
	if err := rotate(k2); err != nil {
		t.Errorf("a key nobody uses: %v", err)
	}
	// During a rollout away from k1 edges still check links with it.
	spec.EdgeFeatures = signing(k2.ID)
	d := f.draft(sv.ID, spec)
	if _, err := f.pub.StartRollout(f.ctx, f.owner, d.ID, d.Revision, apiv1.RolloutRequest{Strategy: apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{Percent: 50}, {Percent: 100}}}}); err != nil {
		t.Fatal(err)
	}
	inUse("previous version", k1)
	inUse("next version", k2)
}

func TestCreateSignedLink(t *testing.T) {
	f := newEdgeFixture(t, 1, nil)
	sec := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(t.TempDir(), "secrets")})
	f.pub.RegisterURLKeys(sec)
	var keys []string
	for i, k := range [][]byte{signKey1, signKey2} {
		e, _, err := sec.Create(f.ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: apiv1.CredentialKindURLSigning,
			Name: fmt.Sprint("key ", i), Data: json.RawMessage(`{"key":"` + urlsign.FormatKey(k) + `"}`)}, "password")
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, e.ID)
	}
	spec := proxyRequest("web", []string{"www.example.test", "alt.example.test"}, f.nodes)
	spec.PathPrefix = "/media/"
	plain := spec
	plain.Name, plain.PathPrefix = "plain", "/open/"
	spec.EdgeFeatures = signing(keys...)
	sv, err := f.pub.CreateService(f.ctx, f.owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	open, err := f.pub.CreateService(f.ctx, f.owner, plain)
	if err != nil {
		t.Fatal(err)
	}
	f.put(apiv1.ResourceZone, vid(apiv1.PrefixZone, 1), apiv1.ZoneRoute{Schema: apiv1.SchemaZoneRoute, ID: vid(apiv1.PrefixZone, 1), ServiceID: sv.ID, Hostname: "sfo.cdn.example.test"})
	f.put(apiv1.ResourceZone, vid(apiv1.PrefixZone, 2), apiv1.ZoneRoute{Schema: apiv1.SchemaZoneRoute, ID: vid(apiv1.PrefixZone, 2), ServiceID: open.ID, Hostname: "other.cdn.example.test"})

	req := func(edit func(r *apiv1.SignedLinkRequest)) apiv1.SignedLinkRequest {
		r := apiv1.SignedLinkRequest{Schema: apiv1.SchemaSignedLinkRequest, Path: "/media/a b.txt", ExpiresInSeconds: 600}
		if edit != nil {
			edit(&r)
		}
		return r
	}
	made := 0
	for _, c := range []struct {
		edit func(r *apiv1.SignedLinkRequest)
		want string
	}{
		{nil, "http://www.example.test" + link(sv.ID, "/media/a b.txt", "", signKey1)},
		{func(r *apiv1.SignedLinkRequest) {
			r.Query, r.ClientIP, r.Host = "v=2", "2001:db8:1:2::7", "SFO.cdn.example.test"
		}, "http://sfo.cdn.example.test" + link(sv.ID, "/media/a b.txt", "v=2", signKey1, func(l *urlsign.Link) { l.IP = "2001:db8:1:2::/64" })},
		{func(r *apiv1.SignedLinkRequest) {
			r.Scope, r.Path, r.Host = "prefix", "/media/show/", "alt.example.test"
		},
			"http://alt.example.test" + link(sv.ID, "", "", signKey1, folder("/media/show/"))},
	} {
		l, err := f.pub.CreateSignedLink(f.ctx, f.owner, sv.ID, req(c.edit))
		if err != nil || l.URL != c.want || !l.ExpiresAt.Equal(t0.Add(10*time.Minute)) {
			t.Errorf("got %+v %v, want %s", l, err, c.want)
			continue
		}
		made++
	}
	for field, edit := range map[string]func(r *apiv1.SignedLinkRequest){
		"path":               func(r *apiv1.SignedLinkRequest) { r.Path = "/media/a%2Fb" },
		"path#outside":       func(r *apiv1.SignedLinkRequest) { r.Path = "/open/x" },
		"path#dots":          func(r *apiv1.SignedLinkRequest) { r.Path = "/media/../open/x" },
		"path#folder":        func(r *apiv1.SignedLinkRequest) { r.Scope = "prefix" },
		"path#none":          func(r *apiv1.SignedLinkRequest) { r.Path = "" },
		"scope":              func(r *apiv1.SignedLinkRequest) { r.Scope = "all" },
		"query":              func(r *apiv1.SignedLinkRequest) { r.Query = "a=1&%65ri_exp=9" },
		"expires_in_seconds": func(r *apiv1.SignedLinkRequest) { r.ExpiresInSeconds = 3601 },
		"expires_in_seconds#none": func(r *apiv1.SignedLinkRequest) {
			r.ExpiresInSeconds = 0
		},
		"client_ip":    func(r *apiv1.SignedLinkRequest) { r.ClientIP = "192.0.2.0/24" },
		"host":         func(r *apiv1.SignedLinkRequest) { r.Host = "other.cdn.example.test" },
		"host#evil":    func(r *apiv1.SignedLinkRequest) { r.Host = "evil.example" },
		"host#with it": func(r *apiv1.SignedLinkRequest) { r.Host = "www.example.test/x" },
	} {
		want, _, _ := strings.Cut(field, "#")
		_, err := f.pub.CreateSignedLink(f.ctx, f.owner, sv.ID, req(edit))
		var ae *apiv1.Error
		if !errors.As(err, &ae) || ae.Code != apiv1.CodeInvalidArgument || ae.Field != want {
			t.Errorf("%s: %v", field, err)
		}
	}
	if _, err := f.pub.CreateSignedLink(f.ctx, f.owner, open.ID, req(func(r *apiv1.SignedLinkRequest) { r.Path = "/open/x" })); apiv1.CodeOf(err) != apiv1.CodeFailedPrecondition {
		t.Errorf("unsigned service: %v", err)
	}

	evs := f.eventsOf("service.link_created")
	if len(evs) != made {
		t.Errorf("%d events for %d links", len(evs), made)
	}
	all, err := f.st.Events(f.ctx, store.EventQuery{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(all)
	for _, secret := range []string{"eri_", "v=2", urlsign.FormatKey(signKey1), "http://www"} {
		if bytes.Contains(b, []byte(secret)) {
			t.Errorf("events contain %q", secret)
		}
	}
	if !bytes.Contains(b, []byte(`"path":"/media/show/"`)) || !bytes.Contains(b, []byte(`"client_bound":true`)) {
		t.Errorf("events: %s", mustJSON(evs))
	}
}

// TestEdgeCheckSignature: the check verifies with the stored keys, says when
// it cannot, and leaves no trace.
func TestEdgeCheckSignature(t *testing.T) {
	f := newRolloutFixture(t, 1)
	sec := secrets.New(auth.Static(f.st), secrets.Options{Dir: filepath.Join(t.TempDir(), "secrets")})
	f.pub.RegisterURLKeys(sec)
	k, _, err := sec.Create(f.ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: apiv1.CredentialKindURLSigning,
		Name: "one", Data: json.RawMessage(`{"key":"` + urlsign.FormatKey(signKey1) + `"}`)}, "password")
	if err != nil {
		t.Fatal(err)
	}
	store1 := func(name string, keys ...string) apiv1.Service {
		spec := proxyRequest(name, []string{name + ".example.test"}, f.nodes)
		spec.PathPrefix, spec.EdgeFeatures = "/s/", signing(keys...)
		return f.stored(spec)
	}
	sv := store1("full", k.ID)
	seq := func() (n uint64) {
		f.st.View(f.ctx, func(r *store.ReadTx) error { n, _ = r.LastSeq(); return nil })
		return n
	}
	before := seq()
	check := func(sv apiv1.Service, target, ip string) apiv1.EdgeCheck {
		t.Helper()
		c := f.check(sv, apiv1.EdgeCheckRequest{URL: "http://" + sv.Domains[0] + target, ClientIP: ip})
		if strings.Contains(string(mustJSON(c)), "eri_sig") {
			t.Errorf("the answer repeats the signature: %s", mustJSON(c))
		}
		return c
	}
	bound := func(l *urlsign.Link) { l.IP = "192.0.2.1" }
	bound6 := func(l *urlsign.Link) { l.IP = "2001:db8:1:2::/64" }
	nobody := func(l *urlsign.Link) { l.IP = "192.0.2.0/24" }
	for _, c := range []struct{ target, ip string }{{link(sv.ID, "/s/a", "v=2", signKey1), ""}, {link(sv.ID, "/s/a", "", signKey1, bound), "192.0.2.1"},
		{link(sv.ID, "/s/a", "", signKey1, bound6), "2001:db8:1:2::9"}} {
		if r := check(sv, c.target, c.ip); r.Status != 200 || !r.Complete || checkStep(r, apiv1.EdgeStepSignature).Result != apiv1.EdgeCheckPass {
			t.Errorf("good link from %q: %+v", c.ip, r)
		}
	}
	// Bound, but the check does not know the client: unknown, not refused.
	for _, m := range []func(*urlsign.Link){bound, bound6} {
		r := check(sv, link(sv.ID, "/s/a", "", signKey1, m), "")
		if s := checkStep(r, apiv1.EdgeStepSignature); s.Result != apiv1.EdgeCheckNotChecked || s.Reason != "client_ip_missing" || r.Status != 200 || r.Complete {
			t.Errorf("no client_ip: %+v", r)
		}
	}
	for what, c := range map[string]struct {
		target, ip string
		want       urlsign.Reason
	}{
		"unsigned":           {"/s/a", "", urlsign.Missing},
		"tampered":           {strings.Replace(link(sv.ID, "/s/a", "", signKey1), "/s/a", "/s/b", 1), "", urlsign.Invalid},
		"tampered, bound":    {strings.Replace(link(sv.ID, "/s/a", "", signKey1, bound), "/s/a", "/s/b", 1), "", urlsign.Invalid},
		"expired, bound":     {link(sv.ID, "/s/a", "", signKey1, bound, func(l *urlsign.Link) { l.Expires = t0.Unix() - 100 }), "", urlsign.Expired},
		"other address":      {link(sv.ID, "/s/a", "", signKey1, bound), "192.0.2.9", urlsign.WrongAddress},
		"bound to no client": {link(sv.ID, "/s/a", "", signKey1, nobody), "", urlsign.WrongAddress},
	} {
		r := check(sv, c.target, c.ip)
		if s := r.Steps[len(r.Steps)-1]; s.Step != apiv1.EdgeStepSignature || s.Result != apiv1.EdgeCheckStop || s.Reason != string(c.want) || r.Status != 403 {
			t.Errorf("%s: %d %+v", what, r.Status, s)
		}
	}
	// A key the controller cannot read: unknown signatures are not judged.
	half, none := store1("half", k.ID, keyID2), store1("none", keyID2)
	if r := check(half, link(half.ID, "/s/a", "", signKey1), ""); r.Status != 200 || !r.Complete {
		t.Errorf("the readable key: %+v", r)
	}
	for _, sv := range []apiv1.Service{half, none} {
		r := check(sv, link(sv.ID, "/s/a", "", signKey2), "")
		if s := checkStep(r, apiv1.EdgeStepSignature); s.Result != apiv1.EdgeCheckNotChecked || s.Reason != "signing_keys_missing" || r.Complete {
			t.Errorf("%s: %+v", sv.Name, r)
		}
	}
	if seq() != before+2 { // the two services stored above
		t.Error("a check wrote an event")
	}
}

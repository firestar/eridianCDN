package urlsign

import (
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	testService = "svc_00000000000000000000000000"
	testKeyText = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	testExpires = 1800000000
	vectorPath  = "YCWemj_Mp4am64D6YT8IQIQDVMQGmu_hRZY11DI4PXU"
	vectorDir   = "RXdseLNXmd0h6Guei6kzUQicALOwbweW9PAf8quPtto"
)

func testKey(t testing.TB) []byte {
	t.Helper()
	k, err := ParseKey(testKeyText)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// TestVectors: the two signatures of the contract.
func TestVectors(t *testing.T) {
	key := testKey(t)
	l := Link{ServiceID: testService, Expires: testExpires, Path: "/media/file one.mp4", Query: "v=2"}
	if got := l.Signature(key); got != vectorPath {
		t.Errorf("path link: %s", got)
	}
	if got, want := l.Target(key), "/media/file%20one.mp4?v=2&eri_exp=1800000000&eri_sig="+vectorPath; got != want {
		t.Errorf("target %s", got)
	}
	l = Link{ServiceID: testService, Expires: testExpires, Prefix: true, Path: "/media/show/", IP: "2001:db8:1:2::/64", Query: "ignored=1"}
	if got := l.Signature(key); got != vectorDir {
		t.Errorf("prefix link: %s", got)
	}
}

func request(target string) *Request {
	u, err := url.ParseRequestURI(target)
	if err != nil {
		panic(err)
	}
	return &Request{ServiceID: testService, PathPrefix: "/media/", MaxLifetime: time.Hour, Path: u.Path, RawQuery: u.RawQuery,
		Client: netip.MustParseAddr("192.0.2.7"), Now: time.Unix(testExpires-600, 0)}
}

func check(t *testing.T, what string, r *Request, keys [][]byte, want Reason) string {
	t.Helper()
	q, exp, got := Verify(r, keys)
	if got != want {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
	if got == OK && exp.Unix() != testExpires || got != OK && (q != "" || !exp.IsZero()) {
		t.Errorf("%s: query %q, expires %v", what, q, exp)
	}
	return q
}

func TestVerify(t *testing.T) {
	key := testKey(t)
	keys := [][]byte{key}
	other := []byte(strings.Repeat("k", 32))
	link := Link{ServiceID: testService, Expires: testExpires, Path: "/media/a b+c.txt", Query: "v=2&w=%20x"}
	good := link.Target(key)
	if q := check(t, "good", request(good), keys, OK); q != "v=2&w=%20x" {
		t.Errorf("query left: %q", q)
	}
	// Rotation: either key opens, whatever its position; none does not.
	check(t, "second key", request(good), [][]byte{other, key}, OK)
	check(t, "first key", request(good), [][]byte{key, other}, OK)
	check(t, "retired key", request(good), [][]byte{other}, Invalid)
	check(t, "no keys", request(good), nil, Invalid)

	at := func(d time.Duration) *Request { r := request(good); r.Now = time.Unix(testExpires, 0).Add(d); return r }
	check(t, "at the end of the skew", at(Skew), keys, OK)
	check(t, "after the skew", at(Skew+1), keys, Expired)
	check(t, "longest life", at(-time.Hour-Skew), keys, OK)
	check(t, "too long", at(-time.Hour-Skew-1), keys, TooLong)

	r := request(good)
	r.ServiceID = "svc_00000000000000000000000001"
	check(t, "another service", r, keys, Invalid)

	// A refusal of a wrong signature tells nothing about the rest.
	r = at(48 * time.Hour)
	r.RawQuery = strings.Replace(r.RawQuery, "eri_exp=18", "eri_exp=19", 1)
	check(t, "changed expiry", r, keys, Invalid)

	for what, target := range map[string]string{
		"no parameters":    "/media/a%20b+c.txt?v=2",
		"no query":         "/media/a%20b+c.txt",
		"expiry only":      "/media/a%20b+c.txt?eri_exp=1800000000",
		"other path":       strings.Replace(good, "c.txt", "d.txt", 1),
		"letter case":      strings.Replace(good, "c.txt", "C.txt", 1),
		"plus is no space": strings.Replace(good, "a%20b", "a+b", 1),
	} {
		want := Invalid
		if !strings.Contains(target, "eri_sig") {
			want = Missing
		}
		check(t, what, request(target), keys, want)
	}
}

// TestQueryTricks: every other way to write, repeat or hide a parameter is
// refused, and what is refused never depends on the key.
func TestQueryTricks(t *testing.T) {
	key := testKey(t)
	link := Link{ServiceID: testService, Expires: testExpires, Path: "/media/x", Query: "v=2"}
	good := strings.TrimPrefix(link.Target(key), "/media/x?")
	sig := "eri_sig=" + link.Signature(key)
	noSig := strings.TrimSuffix(good, "&"+sig)
	dir := Link{ServiceID: testService, Expires: testExpires, Prefix: true, Path: "/media/"}
	goodDir := strings.TrimPrefix(dir.Target(key), "/media/?")
	run := func(what, query string, want Reason) string {
		t.Helper()
		r := request("/media/x")
		r.RawQuery = query
		return check(t, what, r, [][]byte{key}, want)
	}
	run("good", good, OK)
	run("good, folder", goodDir, OK)
	for what, extra := range map[string]string{
		"signature twice":         sig,
		"expiry twice":            "eri_exp=1800000000",
		"a later expiry":          "eri_exp=1900000000",
		"empty expiry":            "eri_exp=",
		"empty signature":         "eri_sig=",
		"bare name":               "eri_sig",
		"empty prefix":            "eri_prefix=",
		"empty address":           "eri_ip=",
		"unknown name":            "eri_foo=1",
		"the reserved prefix":     "eri_=1",
		"upper case":              "ERI_EXP=1900000000",
		"mixed case":              "Eri_Sig=x",
		"encoded letter":          "%65ri_exp=1900000000",
		"encoded underscore":      "eri%5Fexp=1900000000",
		"encoded, lower-case hex": "eri%5fsig=x",
		"all encoded":             "%65%72%69%5f%73%69%67=x",
		"encoded equals sign":     "eri_exp%3D1900000000",
		"space before":            "%20eri_exp=1",
		"plus before":             "+eri_exp=1",
		"behind a semicolon":      "a=1;eri_exp=1900000000",
		"semicolon, encoded name": "a=1;%65ri_exp=1900000000",
		"leading semicolon":       ";eri_sig=x",
	} {
		for _, base := range []string{good, goodDir} {
			run(what+", behind", base+"&"+extra, Invalid)
			run(what+", in front", extra+"&"+base, Invalid)
		}
	}
	for what, q := range map[string]string{
		"semicolons for ampersands": strings.ReplaceAll(good, "&", ";"),
		"expiry with a sign":        strings.Replace(good, "eri_exp=", "eri_exp=+", 1),
		"expiry with a zero":        strings.Replace(good, "eri_exp=", "eri_exp=0", 1),
		"expiry encoded":            strings.Replace(good, "eri_exp=1", "eri_exp=%31", 1),
		"negative expiry":           strings.Replace(good, "eri_exp=", "eri_exp=-", 1),
		"huge expiry":               strings.Replace(good, "eri_exp=", "eri_exp=99999999999999999999", 1),
		"padded signature":          good + "=",
		"short signature":           good[:len(good)-1],
		"signature encoded":         strings.Replace(good, sig, "eri_sig=%"+"59"+sig[len("eri_sig=")+1:], 1),
		"parameter added":           "w=1&" + good,
		"parameter added behind":    good + "&w=1",
		"parameter gone":            strings.Replace(good, "v=2&", "", 1),
		"plus for %20":              strings.Replace(good, "v=2", "v=2+", 1),
		"empty piece":               good + "&",
		"very long":                 good + "&w=" + strings.Repeat("a", MaxQueryLen),
	} {
		run(what, q, Invalid)
	}
	run("signature gone", noSig, Missing)
	// The query of a folder link is free, but still cleaned.
	if q := run("free query", "a=1;b=2&"+goodDir+"&c=+%20&&d", OK); q != "a=1;b=2&c=+%20&&d" {
		t.Errorf("query left: %q", q)
	}
	// A base64 character has spare bits at the end: one spelling only.
	last := sig[len(sig)-1]
	for _, c := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_" {
		if byte(c) != last {
			run("last character "+string(c), good[:len(good)-1]+string(c), Invalid)
		}
	}
	// %20 and + in the signed query are different bytes.
	l := Link{ServiceID: testService, Expires: testExpires, Path: "/media/x", Query: "q=a%20b"}
	run("%20", strings.TrimPrefix(l.Target(key), "/media/x?"), OK)
	run("+", strings.Replace(strings.TrimPrefix(l.Target(key), "/media/x?"), "a%20b", "a+b", 1), Invalid)
}

func TestPrefixLinks(t *testing.T) {
	key := testKey(t)
	for _, c := range []struct {
		prefix, path string
		want         Reason
	}{
		{"/media/show one/", "/media/show%20one/1.ts", OK},
		{"/media/show one/", "/media/show%20one/", OK},
		{"/media/show one/", "/media/show%20one/a/b/c.ts", OK},
		{"/media/a+b/", "/media/a+b/x", OK}, // written as %2B in the parameter
		{"/media/", "/media/x", OK},
		{"/media/show one/", "/media/show%20one", Invalid},
		{"/media/show one/", "/media/show%20one2/x", Invalid},
		{"/media/show one/", "/media/Show%20one/x", Invalid},
		{"/media/show one/", "/media/show%20one/../x", Invalid},
		{"/media/show one/", "/media/show%20one/%2e%2e/x", Invalid},
		{"/media/show one/", "/media/show%20one/..%5Cx", Invalid},
		{"/media/show one/", "/media/show%20one/a%0Ab", Invalid},
		{"/media/show one/", "/media/show%20one/%FF", Invalid},
		// Signed by the application, but not a folder of this service.
		{"/", "/media/x", Invalid},
		{"/med", "/media/x", Invalid},
		{"/media", "/media/x", Invalid},
		{"/media/x", "/media/x", Invalid},
	} {
		l := Link{ServiceID: testService, Expires: testExpires, Prefix: true, Path: c.prefix}
		_, q, _ := strings.Cut(l.Target(key), "?")
		check(t, c.prefix+" for "+c.path, request(c.path+"?"+q), [][]byte{key}, c.want)
	}
	// A path signature is no prefix signature, and the other way round.
	l := Link{ServiceID: testService, Expires: testExpires, Path: "/media/"}
	check(t, "path as prefix", request("/media/x?eri_exp=1800000000&eri_prefix=%2Fmedia%2F&eri_sig="+l.Signature(key)), [][]byte{key}, Invalid)
	l.Prefix = true
	check(t, "prefix as path", request("/media/?eri_exp=1800000000&eri_sig="+l.Signature(key)), [][]byte{key}, Invalid)
	// Unescaped slashes and "+" for a space are ordinary encodings.
	l.Path = "/media/show one/"
	check(t, "form encoding", request("/media/show%20one/x?eri_exp=1800000000&eri_prefix=/media/show+one/&eri_sig="+l.Signature(key)), [][]byte{key}, OK)
	check(t, "bad escape", request("/media/show%20one/x?eri_exp=1800000000&eri_prefix=/media/%2&eri_sig="+l.Signature(key)), [][]byte{key}, Invalid)
}

func TestAddresses(t *testing.T) {
	key := testKey(t)
	for _, c := range []struct {
		bound, client string
		want          Reason
	}{
		{"192.0.2.7", "192.0.2.7", OK},
		{"192.0.2.7", "::ffff:192.0.2.7", OK},
		{"192.0.2.7", "192.0.2.8", WrongAddress},
		{"192.0.2.7", "2001:db8::7", WrongAddress},
		{"2001:db8:1:2::/64", "2001:db8:1:2:aaaa::1", OK},
		{"2001:db8:1:2::/64", "2001:db8:1:3::1", WrongAddress},
		{"192.0.2.7", "", WrongAddress},
		// Signed, but not in the form that is compared: opens for nobody.
		{"2001:db8:1:2::1", "2001:db8:1:2::1", WrongAddress},
		{"192.0.2.0/24", "192.0.2.7", WrongAddress},
	} {
		l := Link{ServiceID: testService, Expires: testExpires, Path: "/media/x", IP: c.bound}
		r := request(l.Target(key))
		r.Client = netip.Addr{}
		if c.client != "" {
			r.Client = netip.MustParseAddr(c.client)
		}
		check(t, c.bound+" from "+c.client, r, [][]byte{key}, c.want)
	}
	// Taking the binding away, or moving it, breaks the signature.
	l := Link{ServiceID: testService, Expires: testExpires, Path: "/media/x", IP: "192.0.2.7"}
	good := l.Target(key)
	check(t, "binding removed", request(strings.Replace(good, "&eri_ip=192.0.2.7", "", 1)), [][]byte{key}, Invalid)
	r := request(strings.Replace(good, "192.0.2.7", "192.0.2.8", 1))
	r.Client = netip.MustParseAddr("192.0.2.8")
	check(t, "binding changed", r, [][]byte{key}, Invalid)
	if got := CanonicalIP(netip.MustParseAddr("fe80::1:2:3:4%eth0")); got != "fe80::/64" {
		t.Errorf("zone kept: %s", got)
	}
}

func TestParseKey(t *testing.T) {
	for _, s := range []string{testKeyText, testKeyText + "=", " " + testKeyText + "\n"} {
		if k, err := ParseKey(s); err != nil || FormatKey(k) != testKeyText {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"", "AAEC", "not base64 at all, but long enough to be a key!", strings.Repeat("A", 200)} {
		if _, err := ParseKey(s); err == nil || s != "" && strings.Contains(err.Error(), s) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

func TestNewLinkChecks(t *testing.T) {
	for p, want := range map[string]bool{"/a b/ü.txt": true, "/100%.txt": true, "/a%2Fb": false, "/a%2fb": false, "a": false, "": false,
		"/a/../b": false, "/./a": false, "/a\nb": false, `/a\b`: false, "/a\x7f": false, "/\xff": false} {
		if err := CheckNewPath(p, false); (err == nil) != want {
			t.Errorf("path %q: %v", p, err)
		}
	}
	if CheckNewPath("/a", true) == nil || CheckNewPath("/a/", true) != nil {
		t.Error("folder check")
	}
	for q, want := range map[string]bool{"": true, "a=1&b=%20": true, "a b": false, "a#b": false, "eri_x=1": false, "a=1;ERI_sig=1": false, "ü": false} {
		if err := CheckNewQuery(q); (err == nil) != want {
			t.Errorf("query %q: %v", q, err)
		}
	}
}

// FuzzVerify: no input panics, only the genuine signature opens, and no
// reserved name is left in the query that goes on to cache and origin.
func FuzzVerify(f *testing.F) {
	key := testKey(f)
	path := Link{ServiceID: testService, Expires: testExpires, Path: "/media/x", Query: "v=2"}
	dir := Link{ServiceID: testService, Expires: testExpires, Prefix: true, Path: "/media/show/", IP: "192.0.2.7"}
	for _, l := range []Link{path, dir} {
		_, q, _ := strings.Cut(l.Target(key), "?")
		f.Add(l.Path, q)
		f.Add(l.Path, q+"&eri_exp=1")
		f.Add(l.Path+"y", "a=1;%65ri_sig=2&"+q)
	}
	f.Add("/media/\n", "eri_sig=%zz&&;=;")
	f.Fuzz(func(t *testing.T, p, q string) {
		r := &Request{ServiceID: testService, PathPrefix: "/media/", MaxLifetime: time.Hour, Path: p, RawQuery: q,
			Client: netip.MustParseAddr("192.0.2.7"), Now: time.Unix(testExpires-600, 0)}
		rest, expires, why := Verify(r, [][]byte{key})
		if why != OK {
			if rest != "" || !expires.IsZero() {
				t.Fatalf("a refusal returns %q %v", rest, expires)
			}
			return
		}
		for piece := range strings.SplitSeq(rest, "&") {
			if reserved(piece) {
				t.Fatalf("reserved name left in %q", rest)
			}
		}
		// Only the two links that were signed exist, so nothing else opens.
		onPath := p == path.Path && rest == path.Query && strings.Contains(q, path.Signature(key))
		inDir := strings.HasPrefix(p, dir.Path) && strings.Contains(q, dir.Signature(key))
		if !onPath && !inDir || expires.Unix() != testExpires {
			t.Fatalf("opened by %q %q", p, q)
		}
	})
}

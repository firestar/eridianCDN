package v1

import (
	"strings"
	"testing"
)

func TestSignedLinkRequest(t *testing.T) {
	good := SignedLinkRequest{Schema: SchemaSignedLinkRequest, Path: "/a b", ExpiresInSeconds: 60, ClientIP: "2001:db8::1", Host: "CDN.example.test."}
	if err := good.Validate(); err != nil || good.Scope != SignedLinkPath || good.Host != "cdn.example.test" {
		t.Errorf("%+v %v", good, err)
	}
	for field, edit := range map[string]func(r *SignedLinkRequest){
		"schema": func(r *SignedLinkRequest) { r.Schema = "" }, "path": func(r *SignedLinkRequest) { r.Path = "a" },
		"scope": func(r *SignedLinkRequest) { r.Scope = "folder" }, "expires_in_seconds": func(r *SignedLinkRequest) { r.ExpiresInSeconds = -1 },
		"client_ip": func(r *SignedLinkRequest) { r.ClientIP = "fe80::1%eth0" }, "host": func(r *SignedLinkRequest) { r.Host = "a/b" },
	} {
		r := good
		edit(&r)
		if err, ok := r.Validate().(*Error); !ok || err.Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
}

func TestURLKeyFetch(t *testing.T) {
	id := NewID(PrefixStoredCredential)
	for _, c := range []struct {
		ids []string
		ok  bool
	}{{[]string{id}, true}, {nil, false}, {[]string{"x"}, false}, {make([]string, MaxNodeURLKeys+1), false}} {
		if err := (&URLKeyFetch{Schema: SchemaURLKeyFetch, IDs: c.ids}).Validate(); (err == nil) != c.ok {
			t.Errorf("%d IDs: %v", len(c.ids), err)
		}
	}
}

// TestRouteTestTakesSignedPaths: a signed path is a valid route test path.
func TestRouteTestTakesSignedPaths(t *testing.T) {
	r := RouteTestRequest{Schema: SchemaRouteTestRequest, Path: "/media/a%20b.txt?v=2&eri_exp=1800000000&eri_prefix=%2Fmedia%2F&eri_ip=2001%3Adb8%3A%3A%2F64&eri_sig=" + strings.Repeat("A", 43)}
	if err := r.Validate(); err != nil {
		t.Error(err)
	}
}

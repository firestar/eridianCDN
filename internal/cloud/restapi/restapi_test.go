package restapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

const token = "tok-SECRET-0123456789abcdef"

func client(t *testing.T, url string, o Options) (*Client, *[]time.Duration) {
	t.Helper()
	var waits []time.Duration
	o.Provider, o.BaseURL, o.Token = "hetzner", url+"/v1", token
	o.Sleep = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c, &waits
}

func TestRetryAfterAndIdempotency(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.URL.Path != "/v1/servers" {
			t.Errorf("auth %q path %s", r.Header.Get("Authorization"), r.URL.Path)
		}
		switch n.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`)
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			fmt.Fprint(w, `{"servers":[{"id":1}]}`)
		}
	}))
	defer srv.Close()
	c, waits := client(t, srv.URL, Options{Backoff: time.Second})
	var out struct{ Servers []struct{ ID int } }
	if err := c.Do(context.Background(), http.MethodGet, "/servers", nil, nil, &out); err != nil || len(out.Servers) != 1 {
		t.Fatalf("%v %+v", err, out)
	}
	// Retry-After wins; the backoff keeps doubling (1 s, then 2 s).
	if len(*waits) != 2 || (*waits)[0] != 3*time.Second || (*waits)[1] != 2*time.Second {
		t.Fatalf("waits %v", *waits)
	}
	// POST: a 5xx is not retried (it may have created something) ...
	n.Store(1)
	err := c.Do(context.Background(), http.MethodPost, "/servers", nil, map[string]string{"name": "a"}, nil)
	if e, ok := AsError(err); !ok || e.Status != http.StatusBadGateway || n.Load() != 2 {
		t.Fatalf("POST 502 retried or lost: %v calls=%d", err, n.Load())
	}
	// ... but 429 is (the request was refused before anything happened).
	n.Store(0)
	if err := c.Do(context.Background(), http.MethodPost, "/servers", nil, nil, nil); err == nil || n.Load() != 2 {
		t.Fatalf("POST 429 then 502: %v calls=%d", err, n.Load())
	}
}

func TestStatusMappingAndRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/401":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"message":"token %s is invalid"}`, token) // a provider echoing the token
		case "/v1/422":
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprint(w, `{"errors":[{"field":"type","reason":"invalid"}]}`)
		case "/v1/404":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"itemNotFound":{"message":"Instance x could not be found."}}`)
		case "/v1/503":
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":"maintenance"}`)
		}
	}))
	defer srv.Close()
	c, _ := client(t, srv.URL, Options{Retries: -1})
	for path, want := range map[string]struct {
		code      apiv1.Code
		permanent bool
		msg       string
	}{
		"/401": {apiv1.CodeFailedPrecondition, true, "is invalid"},
		"/422": {apiv1.CodeInvalidArgument, true, "type: invalid"},
		"/404": {apiv1.CodeNotFound, true, "could not be found"},
		"/503": {apiv1.CodeUnavailable, false, "maintenance"},
	} {
		err := c.Do(context.Background(), http.MethodGet, path, nil, nil, nil)
		e, _ := AsError(err)
		api := e.API()
		if apiv1.CodeOf(api) != want.code || cloud.IsPermanent(api) != want.permanent || !strings.Contains(err.Error(), want.msg) {
			t.Errorf("%s: %v code=%s permanent=%v", path, err, apiv1.CodeOf(api), cloud.IsPermanent(api))
		}
		if strings.Contains(err.Error(), token) || strings.Contains(api.Error(), token) {
			t.Errorf("%s: token in error %q", path, err)
		}
	}
}

// No redirect is followed: the credential never reaches another host.
func TestRedirectRefused(t *testing.T) {
	var leaked atomic.Bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
	}))
	defer evil.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, _ := client(t, srv.URL, Options{})
	err := c.Do(context.Background(), http.MethodGet, "/servers", nil, nil, nil)
	if e, ok := AsError(err); !ok || e.Status != http.StatusTemporaryRedirect || !strings.Contains(err.Error(), "not followed") {
		t.Fatalf("redirect: %v", err)
	}
	if leaked.Load() {
		t.Fatal("redirect followed")
	}
}

func TestOptionsAndPaths(t *testing.T) {
	for _, u := range []string{"http://api.hetzner.cloud/v1", "ftp://x", "https://user:pw@api.example/v1", "/v1", "https://api.example/v1?x=1"} {
		if _, err := New(Options{BaseURL: u}); err == nil {
			t.Errorf("%s accepted", u)
		}
	}
	c, err := New(Options{BaseURL: "https://api.hetzner.cloud/v1/"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"servers", "//evil.example/x", "/a?b=1", "/a#b", `/a\b`} {
		if _, err := c.url(p, nil); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
	if u, _ := c.url("/servers/1", map[string][]string{"page": {"2"}}); u.String() != "https://api.hetzner.cloud/v1/servers/1?page=2" {
		t.Errorf("url %s", u)
	}
	// Timeout per request.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(300 * time.Millisecond) }))
	defer srv.Close()
	tc, _ := client(t, srv.URL, Options{Timeout: 50 * time.Millisecond, Retries: -1})
	if err := tc.Do(context.Background(), http.MethodGet, "/slow", nil, nil, nil); err == nil || Status(err) != 0 {
		t.Fatalf("timeout: %v", err)
	}
	if got := retryAfter(time.Now().Add(90*time.Second).UTC().Format(http.TimeFormat), time.Now()); got < 80*time.Second {
		t.Errorf("http-date Retry-After: %s", got)
	}
}

func TestPaging(t *testing.T) {
	var pages []int
	err := Pages(context.Background(), 0, func(_ context.Context, p int) (bool, error) { pages = append(pages, p); return p < 3, nil })
	if err != nil || len(pages) != 3 {
		t.Fatal(err, pages)
	}
	if err := Pages(context.Background(), 2, func(context.Context, int) (bool, error) { return true, nil }); err == nil {
		t.Fatal("page limit not enforced")
	}
	want := errors.New("boom")
	if err := Pages(context.Background(), 0, func(context.Context, int) (bool, error) { return true, want }); !errors.Is(err, want) {
		t.Fatal(err)
	}
	var cursors []string
	err = Cursor(context.Background(), 0, func(_ context.Context, c string) (string, error) {
		cursors = append(cursors, c)
		return map[string]string{"": "b", "b": "c"}[c], nil
	})
	if err != nil || strings.Join(cursors, ",") != ",b,c" {
		t.Fatal(err, cursors)
	}
	if err := Cursor(context.Background(), 0, func(context.Context, string) (string, error) { return "same", nil }); err == nil {
		t.Fatal("cursor loop not detected")
	}
}

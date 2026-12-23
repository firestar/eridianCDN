package cli

import (
	"bytes"
	"context"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"eridian/internal/urlsign"
)

func TestSignURL(t *testing.T) {
	const service = "svc_00000000000000000000000000"
	key := bytes.Repeat([]byte{5}, 32)
	text := urlsign.FormatKey(key)
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte(text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(stdin string, args ...string) (int, string, string) {
		var out, errs bytes.Buffer
		code := (&App{Stdout: &out, Stderr: &errs, Stdin: strings.NewReader(stdin)}).Run(context.Background(), append([]string{"sign-url"}, args...))
		return code, strings.TrimSpace(out.String()), errs.String()
	}
	verify := func(link, path string, client string) urlsign.Reason {
		t.Helper()
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		if path == "" {
			path = u.Path
		}
		_, _, why := urlsign.Verify(&urlsign.Request{ServiceID: service, PathPrefix: "/media/", MaxLifetime: time.Hour, Path: path, RawQuery: u.RawQuery,
			Client: netip.MustParseAddr(client), Now: time.Now()}, [][]byte{key})
		return why
	}
	code, link, errs := run("", "--service", service, "--key-file", file, "--path", "/media/a b.txt", "--query", "v=2", "--expires-in", "1h", "--base-url", "https://cdn.example.test/")
	if code != ExitOK || !strings.HasPrefix(link, "https://cdn.example.test/media/a%20b.txt?v=2&eri_exp=") || verify(link, "", "192.0.2.1") != urlsign.OK {
		t.Errorf("%d %s %s", code, link, errs)
	}
	code, link, errs = run(text, "--service", service, "--key-file", "-", "--path", "/media/show/", "--prefix", "--expires-in", "90s", "--client-ip", "2001:db8::1")
	if code != ExitOK || !strings.HasPrefix(link, "/media/show/?") || verify(link, "/media/show/1.ts", "2001:db8::2") != urlsign.OK ||
		verify(link, "/media/show/1.ts", "2001:db9::1") != urlsign.WrongAddress {
		t.Errorf("%d %s %s", code, link, errs)
	}
	good := map[string]string{"--service": service, "--key-file": file, "--path": "/media/a", "--expires-in": "1h"}
	for what, change := range map[string][2]string{
		"no service": {"--service", ""}, "no key": {"--key-file", ""}, "no path": {"--path", ""}, "encoded slash": {"--path", "/media/a%2Fb"},
		"no time": {"--expires-in", "0"}, "too long": {"--expires-in", "9000h"}, "reserved": {"--query", "eri_exp=1"}, "address": {"--client-ip", "x"},
		"base": {"--base-url", "cdn.example.test"}, "base with a path": {"--base-url", "https://cdn.example.test/x"},
	} {
		var args []string
		for k, v := range good {
			if k != change[0] {
				args = append(args, k, v)
			}
		}
		if code, out, _ := run("", append(args, change[0], change[1])...); code != ExitUsage || out != "" {
			t.Errorf("%s: %d %q", what, code, out)
		}
	}
	// Errors never show what was read.
	for _, bad := range []string{text + text + text, "secret but no key", ""} {
		code, out, errs := run(bad, "--service", service, "--key-file", "-", "--path", "/media/a", "--expires-in", "1h")
		if code != ExitError || out != "" || bad != "" && strings.Contains(errs, bad) {
			t.Errorf("%q: %d %q %q", bad, code, out, errs)
		}
	}
	if code, _, _ := run("", "--service", service, "--key-file", file+"x", "--path", "/media/a", "--expires-in", "1h"); code != ExitError {
		t.Errorf("missing file: %d", code)
	}
}

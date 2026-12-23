package samples

import (
	"encoding/json"
	"net/netip"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"eridian/internal/urlsign"
)

const (
	service = "svc_00000000000000000000000000"
	keyText = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	expires = 1800000000
)

type call struct {
	Path, Query, IP string
	Prefix          bool
	sig             string // a vector of the contract; empty: only checked with Verify
}

var calls = []call{
	{Path: "/media/file one.mp4", Query: "v=2", sig: "YCWemj_Mp4am64D6YT8IQIQDVMQGmu_hRZY11DI4PXU"},
	{Path: "/media/show/", IP: "2001:db8:1:2::/64", Prefix: true, sig: "RXdseLNXmd0h6Guei6kzUQicALOwbweW9PAf8quPtto"},
	{Path: "/media/ünï + (1)&'a'=100%;x?.txt", Query: "a=%20&b=+"},
	{Path: "/media/ü + b;c/", Query: "free=1", Prefix: true},
	{Path: "/media/plain", IP: "192.0.2.7"},
}

// TestSamples runs every sample as a customer would and checks the vectors,
// and that an edge accepts the whole URL.
func TestSamples(t *testing.T) {
	// The scripts print one URL per call; their clock is fixed.
	const py = `
import json, sys, time
sys.dont_write_bytecode = True
time.time = lambda: 1800000000 - 600
from sign_url import signed_url
for c in json.load(sys.stdin):
    print(signed_url("https://cdn.example.test", sys.argv[1], sys.argv[2], c["Path"], 600, c["Query"], c["IP"], c["Prefix"]))
`
	const js = `
Date.now = () => (1800000000 - 600) * 1000;
const { signedUrl } = require("./sign_url.js");
const [service, key] = process.argv.slice(1);
for (const c of JSON.parse(require("fs").readFileSync(0, "utf8")))
  console.log(signedUrl("https://cdn.example.test", service, key, c.Path, 600, { query: c.Query, ip: c.IP, prefix: c.Prefix }));
`
	in, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	script := func(name string, args ...string) func(t *testing.T) []string {
		return func(t *testing.T) []string {
			if _, err := exec.LookPath(name); err != nil {
				t.Skipf("%s is not installed", name)
			}
			cmd := exec.Command(name, append(args, service, keyText)...)
			cmd.Stdin = strings.NewReader(string(in))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			return strings.Split(strings.TrimSpace(string(out)), "\n")
		}
	}
	for name, run := range map[string]func(t *testing.T) []string{
		"python":     script("python3", "-c", py),
		"javascript": script("node", "-e", js),
		"go": func(t *testing.T) (out []string) {
			for _, c := range calls {
				u, err := SignedURL("https://cdn.example.test", service, keyText, c.Path, time.Unix(expires, 0), c.Query, c.IP, c.Prefix)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, u)
			}
			return out
		},
	} {
		t.Run(name, func(t *testing.T) {
			urls := run(t)
			if len(urls) != len(calls) {
				t.Fatalf("%d URLs: %q", len(urls), urls)
			}
			key, _ := urlsign.ParseKey(keyText)
			for i, c := range calls {
				if c.sig != "" && !strings.HasSuffix(urls[i], "&eri_sig="+c.sig) {
					t.Errorf("%s: %s", c.Path, urls[i])
				}
				u, err := url.Parse(urls[i])
				if err != nil {
					t.Errorf("%s: %v", c.Path, err)
					continue
				}
				client := netip.MustParseAddr("192.0.2.7")
				if strings.Contains(c.IP, ":") {
					client = netip.MustParseAddr("2001:db8:1:2::99")
				}
				q, _, why := urlsign.Verify(&urlsign.Request{ServiceID: service, PathPrefix: "/media/", MaxLifetime: time.Hour, Path: u.Path,
					RawQuery: u.RawQuery, Client: client, Now: time.Unix(expires-600, 0)}, [][]byte{key})
				if why != urlsign.OK || u.Path != c.Path || q != c.Query {
					t.Errorf("%s: %q, path %q, query %q", urls[i], why, u.Path, q)
				}
			}
		})
	}
}

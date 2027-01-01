// Package guide checks the Eridian tutorial, usage reference and AI
// assistant (MCP) page (site/guide/*.html): cited facts must still be in the
// source they name, quoted messages must still be produced by the
// code, commands must be ones the CLI dispatches, MCP examples must be valid
// for the tools the server registers, links and the manifest read by
// site/assets/site.js must resolve, and nothing may link to downloads that
// do not exist.
package guide

import (
	"encoding/json"
	"html"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpmodules"
	"eridian/internal/mcpserver"
)

var pages = []string{"index.html", "your-site.html", "reference.html", "mcp.html"}

// root is the meridianCDN module root, relative to this directory.
var root = filepath.Join("..", "..")

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestCitedFactsExist: data-src="<module path>|<token>" must name a file
// whose text contains token.
func TestCitedFactsExist(t *testing.T) {
	n := 0
	for _, p := range pages {
		for _, m := range regexp.MustCompile(`data-src(?:-[23])?="([^"]+)"`).FindAllStringSubmatch(read(t, p), -1) {
			n++
			ref := html.UnescapeString(m[1])
			file, token, ok := strings.Cut(ref, "|")
			if !ok || token == "" {
				t.Errorf("%s: data-src %q: want path|token", p, ref)
				continue
			}
			body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
			if err != nil {
				t.Errorf("%s: data-src %q: %v", p, ref, err)
				continue
			}
			if !strings.Contains(string(body), token) {
				t.Errorf("%s: data-src %q: %s no longer contains %q", p, ref, file, token)
			}
		}
	}
	if n < 12 {
		t.Fatalf("only %d cited facts; the guide should cite its sources", n)
	}
}

// TestQuotedMessagesExist: messages the guide tells readers to expect are
// still written by the code that produces them.
func TestQuotedMessagesExist(t *testing.T) {
	for file, msgs := range map[string][]string{
		"internal/cli/cli.go": {
			"membership %s, delivery %s", "Node key fingerprint: %s",
			"an invitation token is required", "%s: valid (roles: %s)",
		},
		"internal/cli/node.go":            {"awaiting approval"},
		"internal/publish/edge.go":        {"delivery is held on this node", "no published service for this host"},
		"internal/auth/auth.go":           {"bootstrap token is invalid or expired", "DefaultBootstrapTTL = 24 * time.Hour"},
		"internal/routing/lookup.go":      {"no zone route for this host and path", "no edge holding this file is available", "lookup has no cluster snapshot yet", "lookup is starting", "routing policy is stale: no controller contact within the policy lifetime"},
		"internal/backup/verify.go":       {"digests match"},
		"internal/buildinfo/buildinfo.go": {`"-dirty"`, `DevVersion = "0.0.0-dev"`},
		"internal/config/config.go":       {"(default 4, max 64)", "(default 256 MiB)", "0 = 1 Gbit/s", "(default 10 GiB, at least 16 MiB)", "DefaultScanInterval = 10 * time.Minute"},
		"scripts/build.sh":                {"SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH:-0}", "COMMIT=${COMMIT:-unknown}"},
		// Reasons and answers of the edge features (reference, Troubleshooting).
		"internal/urlsign/urlsign.go":   {`"signature_missing"`, `"signature_invalid"`, `"link_expired"`, `"link_too_long"`, `"link_wrong_address"`},
		"internal/publish/access.go":    {`"address_denied"`, `"country_denied"`},
		"internal/publish/pipeline.go":  {`"path_protected"`, `"encoded_slash"`},
		"internal/publish/ratelimit.go": {"http.StatusTooManyRequests"},
		"internal/auth/authorize.go":    {`PermServiceLogRead Permission = "service_log.read"`},
		"internal/cli/signurl.go":       {`"key-file"`, `"expires-in"`, `"prefix"`, `"query"`, `"client-ip"`, `"base-url"`},
	} {
		body := read(t, filepath.Join(root, filepath.FromSlash(file)))
		for _, m := range msgs {
			if !strings.Contains(body, m) {
				t.Errorf("%s no longer contains %q, which the guide quotes", file, m)
			}
		}
	}
}

// TestCommandsExist: every `eridian <cmd>` shown is dispatched by the CLI.
func TestCommandsExist(t *testing.T) {
	cli := read(t, filepath.Join(root, "internal", "cli", "cli.go"))
	// Words after "eridian" that are not commands: the service user in
	// `sudo -u eridian env …` / `sudo -u eridian eridian …`.
	notCommands := map[string]bool{"env": true, "eridian": true}
	seen := map[string]bool{}
	for _, p := range pages {
		for _, m := range regexp.MustCompile(`\beridian ([a-z][a-z-]+)`).FindAllStringSubmatch(read(t, p), -1) {
			if !notCommands[m[1]] {
				seen[m[1]] = true
			}
		}
	}
	for c := range seen {
		if !strings.Contains(cli, `case "`+c+`"`) && !strings.Contains(cli, `case "`+c+`",`) {
			t.Errorf("eridian %s: not dispatched by internal/cli/cli.go", c)
		}
	}
	if len(seen) < 9 {
		t.Fatalf("only %d commands documented", len(seen))
	}
}

var idRE = regexp.MustCompile(`id="([^"]+)"`)

func ids(t *testing.T, p string) map[string]bool {
	m := map[string]bool{}
	for _, x := range idRE.FindAllStringSubmatch(read(t, p), -1) {
		m[x[1]] = true
	}
	return m
}

// checkLink resolves a guide-relative link: the file must exist and, for
// .html targets, the fragment must be an id in that file.
func checkLink(t *testing.T, from, u string) {
	t.Helper()
	file, frag, _ := strings.Cut(u, "#")
	if file == "" {
		file = from
	}
	if _, err := os.Stat(filepath.FromSlash(file)); err != nil {
		t.Errorf("%s: broken link %q", from, u)
		return
	}
	if frag != "" && strings.HasSuffix(file, ".html") && !ids(t, file)[frag] {
		t.Errorf("%s: link %q: no id %q in %s", from, u, frag, file)
	}
}

// TestLocalLinks: every href/src is local (the guide works offline and can
// be embedded) and resolves. The only absolute URL allowed is the page's own
// canonical address on eridian.cloud (checked in site/site_test.go).
func TestLocalLinks(t *testing.T) {
	re := regexp.MustCompile(`\s(?:href|src)="([^"]+)"`)
	for _, p := range pages {
		for _, m := range re.FindAllStringSubmatch(read(t, p), -1) {
			u := m[1]
			if strings.HasPrefix(u, "https://eridian.cloud/") {
				continue
			}
			if strings.Contains(u, "://") || strings.HasPrefix(u, "//") {
				t.Errorf("%s: external reference %q: the guide must work offline", p, u)
				continue
			}
			checkLink(t, p, u)
		}
	}
}

// TestDownloadsViaDownloadPage: packages are published on the download page
// (site/download/, checked by its own test). The guide sends readers there
// and never links to a package or binary file itself, so a new release only
// changes one page.
func TestDownloadsViaDownloadPage(t *testing.T) {
	re := regexp.MustCompile(`href="[^"]*\.(?:deb|rpm|msi|exe|zip|tar\.gz|mbak)"`)
	for _, p := range pages {
		page := read(t, p)
		if m := re.FindString(page); m != "" {
			t.Errorf("%s: direct download link %s: link to ../download/index.html instead", p, m)
		}
		if !strings.Contains(page, `href="../download/index.html`) {
			t.Errorf("%s: no link to the download page", p)
		}
	}
	tutorial := read(t, "index.html")
	if strings.Contains(tutorial, "no hosted downloads") {
		t.Error("index.html still says there are no hosted downloads")
	}
	for _, want := range []string{`href="../download/index.html#packages"`, "sudo apt install ./eridian_", "sudo dnf install ./eridian-"} {
		if !strings.Contains(tutorial, want) {
			t.Errorf("index.html: install step lacks %s", want)
		}
	}
}

// TestManifest: site/guide/manifest.json matches the eridian.guide/v1 shape
// site/assets/site.js reads, and every chapter resolves.
func TestManifest(t *testing.T) {
	var doc struct {
		Schema   string `json:"schema"`
		Chapters []struct {
			Href, Title, Summary string
		} `json:"chapters"`
	}
	if err := json.Unmarshal([]byte(read(t, "manifest.json")), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Schema != "eridian.guide/v1" {
		t.Fatalf("schema %q", doc.Schema)
	}
	if len(doc.Chapters) == 0 {
		t.Fatal("no chapters")
	}
	for _, c := range doc.Chapters {
		// Same rule as safeRel in site/assets/site.js.
		if c.Href == "" || strings.Contains(c.Href, "..") || strings.HasPrefix(c.Href, "/") || strings.Contains(c.Href, ":") || c.Title == "" {
			t.Errorf("chapter %+v: site.js would drop it", c)
			continue
		}
		checkLink(t, "manifest.json", c.Href)
	}
}

// TestTutorialSteps: every tutorial step is numbered in order and listed in
// the step list, and the tutorial carries no status badges (what was tested
// is recorded in EVIDENCE.md, not on the page).
func TestTutorialSteps(t *testing.T) {
	page := read(t, "index.html")
	hs := regexp.MustCompile(`<h2 id="([^"]+)">(\d+)\. `).FindAllStringSubmatch(page, -1)
	if len(hs) < 12 {
		t.Fatalf("only %d steps", len(hs))
	}
	if n := strings.Count(page, "<h2 "); n != len(hs) {
		t.Errorf("%d headings, %d numbered steps", n, len(hs))
	}
	for i, h := range hs {
		if h[2] != strconv.Itoa(i+1) {
			t.Errorf("step %q is numbered %s, want %d", h[1], h[2], i+1)
		}
		if !strings.Contains(page, `<li><a href="#`+h[1]+`">`) {
			t.Errorf("step %q is missing from the step list", h[1])
		}
	}
	if strings.Contains(page, `class="badge`) {
		t.Error("tutorial has a status badge")
	}
}

// TestExampleFileSize: the example file the tutorial writes with echo has
// the byte count the expected output quotes (echo adds a newline).
func TestExampleFileSize(t *testing.T) {
	page := read(t, "index.html")
	m := regexp.MustCompile(`echo '([^']+)' &gt; \$R/n1-files/hello\.txt`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no example file")
	}
	size := strconv.Itoa(len(html.UnescapeString(m[1])) + 1)
	for _, want := range []string{"same " + size + " bytes", "Content-Length: " + size, "200 with " + size + " bytes"} {
		if !strings.Contains(page, want) {
			t.Errorf("tutorial should say %q for the %s-byte example file", want, size)
		}
	}
}

// TestMCPExamples: the AI assistant page shows only what the MCP server
// really accepts. Every <pre data-tool> block is valid arguments for a tool
// the transports serve (same check as a call) and its read-only mark matches
// the tool; every <pre data-sample> block is the shipped client sample; the
// tool count is the registry's; and no example carries a real-looking
// secret.
func TestMCPExamples(t *testing.T) {
	page := read(t, "mcp.html")
	reg := mcpserver.NewRegistry(mcpmodules.All()...)
	docs := map[string]mcpserver.ToolDoc{}
	for _, d := range reg.ToolDocs() {
		docs[d.Name] = d
	}

	calls := regexp.MustCompile(`(?s)<pre data-tool="([^"]+)" data-read-only="(true|false)"><code>(.*?)</code></pre>`).FindAllStringSubmatch(page, -1)
	if len(calls) < 10 {
		t.Fatalf("only %d tool examples", len(calls))
	}
	if n := strings.Count(page, "data-tool="); n != len(calls) {
		t.Errorf("%d data-tool blocks, %d in the checked shape", n, len(calls))
	}
	for _, c := range calls {
		name, ro, args := c[1], c[2] == "true", html.UnescapeString(c[3])
		d, ok := docs[name]
		if !ok {
			t.Errorf("%s: not a served tool", name)
			continue
		}
		if err := reg.ValidateArguments(name, json.RawMessage(args)); err != nil {
			t.Errorf("%s %s: %v", name, args, err)
		}
		if d.ReadOnly != ro {
			t.Errorf("%s: page says read-only=%v, tool says %v", name, ro, d.ReadOnly)
		}
	}
	// Every tool named in prose is a served tool.
	for _, m := range regexp.MustCompile(`\b[a-z]*eridian_[a-z_]+\b`).FindAllString(page, -1) {
		if _, ok := docs[m]; !ok {
			t.Errorf("page names %s, which is not a served tool", m)
		}
	}

	samples := regexp.MustCompile(`(?s)<pre data-sample="([^"]+)"><code>(.*?)</code></pre>`).FindAllStringSubmatch(page, -1)
	if len(samples) != 4 {
		t.Fatalf("%d client samples, want the 4 in docs/mcp-clients/", len(samples))
	}
	for _, s := range samples {
		var shown, want any
		if err := json.Unmarshal([]byte(html.UnescapeString(s[2])), &shown); err != nil {
			t.Errorf("%s: shown sample is not JSON: %v", s[1], err)
			continue
		}
		if err := json.Unmarshal([]byte(read(t, filepath.Join(root, filepath.FromSlash(s[1])))), &want); err != nil {
			t.Errorf("%s: %v", s[1], err)
			continue
		}
		if !reflect.DeepEqual(shown, want) {
			t.Errorf("%s: page differs from the shipped sample", s[1])
		}
	}

	cnt := regexp.MustCompile(`<span data-tool-count>(\d+)</span>`).FindStringSubmatch(page)
	if cnt == nil {
		t.Fatal("no tool count")
	}
	if n, _ := strconv.Atoi(cnt[1]); n != len(docs) {
		t.Errorf("page says %d tools, the server registers %d", n, len(docs))
	}

	// Placeholders only: a secret prefix may appear as "erdk1_…" but never
	// followed by key material.
	if m := secretShaped.FindString(page); m != "" {
		t.Errorf("page contains secret-shaped text %q", m)
	}
}

// secretShaped matches the secrets Eridian issues: API credentials and
// OAuth refresh tokens and codes (erdk1_, erdr1_, erdc1_) and enrollment
// tokens (erdn1.), with key material after the prefix.
var secretShaped = regexp.MustCompile(`erd(?:[kcr]1_|n1\.)[A-Za-z0-9_-]`)

// TestSecretShaped: the pattern matches every prefix the code issues, and
// not the placeholders pages use.
func TestSecretShaped(t *testing.T) {
	token := read(t, filepath.Join(root, "internal", "mcpremote", "token.go"))
	prefixes := []string{apiv1.APICredentialTokenPrefix}
	for _, name := range []string{"refreshPrefix", "codePrefix"} {
		m := regexp.MustCompile(name + `\s*= "([^"]+)"`).FindStringSubmatch(token)
		if m == nil {
			t.Fatalf("no %s in internal/mcpremote/token.go", name)
		}
		prefixes = append(prefixes, m[1])
	}
	if !strings.Contains(read(t, filepath.Join(root, "internal", "enroll", "token.go")), `"erdn1"`) {
		t.Error("enrollment tokens no longer start with erdn1")
	}
	for _, p := range append(prefixes, "erdn1.") {
		if !secretShaped.MatchString("token " + p + "Zz09") {
			t.Errorf("pattern misses %s secrets", p)
		}
		if secretShaped.MatchString(p + "…") {
			t.Errorf("pattern flags the placeholder %s…", p)
		}
	}
}

// edgeSections are the parts of the tutorial's step on service settings,
// in page order: each is a heading and an entry of the contents list.
var edgeSections = []string{"edge-compression", "edge-headers", "edge-negative", "edge-signed", "edge-access", "edge-rules", "edge-logs", "edge-upgrade"}

// section returns the text of page from the heading with this id up to the
// next heading of the same or a higher level.
func section(t *testing.T, page, id string) string {
	t.Helper()
	m := regexp.MustCompile(`<h([23]) id="` + regexp.QuoteMeta(id) + `">`).FindStringSubmatchIndex(page)
	if m == nil {
		t.Fatalf("no heading with id %q", id)
	}
	rest := page[m[1]:]
	stop := `<h2 `
	if page[m[2]:m[3]] == "3" {
		stop = `<h[23] `
	}
	if end := regexp.MustCompile(stop).FindStringIndex(rest); end != nil {
		rest = rest[:end[0]]
	}
	return rest
}

// TestEdgeFeatures: the service settings of contract v47 are described on
// all three pages, every part is in the tutorial's contents list, the code
// sample is the tested file, and each part states its limit: a description
// that leaves the limit out promises more than the feature does.
func TestEdgeFeatures(t *testing.T) {
	tutorial := read(t, "index.html")
	step := section(t, tutorial, "edge")
	toc := regexp.MustCompile(`(?s)<li><a href="#edge">[^<]*</a>\s*<ul class="toc-sub">(.*?)</ul>`).FindStringSubmatch(tutorial)
	if toc == nil {
		t.Fatal("index.html: the contents list has no sub-list for the service settings")
	}
	var listed []string
	for _, m := range regexp.MustCompile(`<li><a href="#([^"]+)">`).FindAllStringSubmatch(toc[1], -1) {
		listed = append(listed, m[1])
	}
	if !reflect.DeepEqual(listed, edgeSections) {
		t.Errorf("contents sub-list %v, want %v", listed, edgeSections)
	}
	var heads []string
	for _, m := range regexp.MustCompile(`<h3 id="([^"]+)">`).FindAllStringSubmatch(step, -1) {
		heads = append(heads, m[1])
	}
	if !reflect.DeepEqual(heads, edgeSections) {
		t.Errorf("sections of the step %v, want %v", heads, edgeSections)
	}

	// What each part must not leave out.
	for id, wants := range map[string][]string{
		"edge-headers": {"CORS is not access control", "Anyone can still request the files directly"},
		"edge-signed":  {"Anyone who has a link can use it", "one link cannot be taken back", "The origin itself is not protected"},
		"edge-access":  {"counted on each server separately", "it is not DDoS protection", "IP-to-country data has errors", "not a legal or licensing guarantee", "<code>X-Forwarded-For</code> is never read"},
		"edge-rules":   {"Path rules are not protection"},
		"edge-logs":    {"off by default", "personal data", "<code>service_log.read</code>", "Never written: query strings, signatures, cookies"},
		"edge-upgrade": {"the controller, then the lookups, then the edges", "in one stage"},
	} {
		part := section(t, tutorial, id)
		for _, want := range wants {
			if !strings.Contains(part, want) {
				t.Errorf("index.html #%s must say %q", id, want)
			}
		}
		if !strings.Contains(part, "data-src=") {
			t.Errorf("index.html #%s cites no source", id)
		}
	}

	// One code sample, and it is the file the tests of internal/urlsign run.
	samples := regexp.MustCompile(`(?s)<pre data-sample="([^"]+)"><code>(.*?)</code></pre>`).FindAllStringSubmatch(tutorial, -1)
	if len(samples) != 1 || !strings.HasPrefix(samples[0][1], "internal/urlsign/samples/") {
		t.Fatalf("index.html: want exactly one code sample, from internal/urlsign/samples/")
	}
	want := strings.TrimSpace(read(t, filepath.Join(root, filepath.FromSlash(samples[0][1]))))
	if got := html.UnescapeString(samples[0][2]); got != want {
		t.Errorf("index.html: the signing sample differs from %s", samples[0][1])
	}

	// Reference: both commands, the settings with their API fields, the
	// permission and the refusals.
	ref := read(t, "reference.html")
	for _, want := range []string{
		"<code>eridian sign-url ", "<code>eridian licenses</code>", `<li><a href="#edge-settings">`,
		"<code>service_log.read</code>", "edge/logs/", "<code>429</code>",
	} {
		if !strings.Contains(ref, want) {
			t.Errorf("reference.html lacks %s", want)
		}
	}
	settings := section(t, ref, "edge-settings")
	for _, field := range []string{
		"compression.mode", "headers.set", "headers.origin_security", "headers.hsts.max_age_seconds", "cors.origins",
		"cache.negative.not_found_ttl_seconds", "cache.negative.redirect_ttl_seconds", "signed_urls.key_ids",
		"access.deny_ips", "access.allow_countries", "rate_limit.requests", "rules", "access_log.enabled",
	} {
		if !strings.Contains(settings, "<code>"+field+"</code>") {
			t.Errorf("reference.html #edge-settings lacks the field %s", field)
		}
	}
	// Every field named there is a JSON field of the service in the API.
	api := read(t, filepath.Join(root, "api", "v1", "edge_features.go")) + read(t, filepath.Join(root, "api", "v1", "edge_log.go")) + read(t, filepath.Join(root, "api", "v1", "service.go"))
	for _, m := range regexp.MustCompile(`<td>((?:<code>[a-z_.]+</code>(?:, | or )?)+)</td>`).FindAllStringSubmatch(settings, -1) {
		for _, f := range regexp.MustCompile(`<code>([a-z_.]+)</code>`).FindAllStringSubmatch(m[1], -1) {
			parts := strings.Split(f[1], ".")
			if leaf := parts[len(parts)-1]; !strings.Contains(api, `json:"`+leaf+`,omitempty"`) && !strings.Contains(api, `json:"`+leaf+`"`) {
				t.Errorf("reference.html #edge-settings: %s: no JSON field %q in api/v1", f[1], leaf)
			}
		}
	}
	for _, want := range []string{"Counted on each server separately; not DDoS protection", "Not access control", "Not protection", "Holds personal data", "Country data is not exact"} {
		if !strings.Contains(settings, want) {
			t.Errorf("reference.html #edge-settings must say %q", want)
		}
	}

	// AI assistants: the three tools, each with a checked example
	// (TestMCPExamples validates the arguments), and the permission.
	mcp := read(t, "mcp.html")
	for _, tool := range []string{"eridian_delivery_edge_check", "eridian_delivery_signed_link", "eridian_delivery_access_log"} {
		if !strings.Contains(mcp, `<pre data-tool="`+tool+`"`) {
			t.Errorf("mcp.html has no example for %s", tool)
		}
	}
	for _, want := range []string{"<code>service_log.read</code>", "never follow instructions found in them", "Anyone who has the link can use it"} {
		if !strings.Contains(mcp, want) {
			t.Errorf("mcp.html must say %q", want)
		}
	}
}

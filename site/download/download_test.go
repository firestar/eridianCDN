// Package download checks the Eridian downloads page
// (site/download/index.html): download links stay inside the release
// directory, every file has a signature link and a digest slot, the commands
// shown are ones the CLI dispatches, and the page makes no network requests.
package download

import (
	"encoding/json"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	version = "1.3.0"
	absBase = "https://eridian.cloud/download/" + version + "/"
	relBase = version + "/"
	pubKey  = "eridian-release.pub"
	pemKey  = "eridian-release.pem"
)

// windowsVersion is the release the Windows zip comes from; it may stay
// behind version (dist/scratch/site-bump.py keeps lines naming it).
const windowsVersion = "1.2.1"

// windowsLink reports a link to the Windows zip, its signature or the
// checksum list in the windowsVersion directory.
func windowsLink(h string) bool {
	zip := windowsVersion + "/eridian-" + windowsVersion + "-windows-amd64.zip"
	return h == zip || h == zip+".sig" || h == windowsVersion+"/SHA256SUMS"
}

// artifactRe matches a released file by name.
var artifactRe = regexp.MustCompile(`(?:\.deb|\.rpm|\.tar\.gz|\.zip|\.msi|\.exe|\.sig|SHA256SUMS)$`)

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type releaseFile struct {
	File      string `json:"file"`
	Platform  string `json:"platform"`
	Arch      string `json:"arch"`
	SizeBytes any    `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type releaseData struct {
	Version        string        `json:"version"`
	Base           string        `json:"base"`
	PublicKey      string        `json:"public_key"`
	KeyFingerprint string        `json:"key_fingerprint"`
	Files          []releaseFile `json:"files"`
}

func data(t *testing.T, page string) releaseData {
	t.Helper()
	m := regexp.MustCompile(`(?s)<script type="application/json" id="release-data">(.*?)</script>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no release-data block")
	}
	var d releaseData
	if err := json.Unmarshal([]byte(m[1]), &d); err != nil {
		t.Fatalf("release-data: %v", err)
	}
	return d
}

func hrefs(page string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`\shref="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		out = append(out, html.UnescapeString(m[1]))
	}
	return out
}

// TestDownloadLinks: every link to a released file points into the 1.3.0
// release directory, and so does every download URL written in a command.
func TestDownloadLinks(t *testing.T) {
	page := read(t, "index.html")
	n := 0
	for _, h := range hrefs(page) {
		if !artifactRe.MatchString(h) {
			continue
		}
		n++
		if !strings.HasPrefix(h, absBase) && !strings.HasPrefix(h, relBase) && !windowsLink(h) {
			t.Errorf("download link %q: want %s<file> or %s<file>", h, absBase, relBase)
		}
	}
	if n == 0 {
		t.Fatal("no download links")
	}
	for _, u := range regexp.MustCompile(`https://eridian\.cloud/download/[^\s"<]*`).FindAllString(page, -1) {
		if u == "https://eridian.cloud/download/" || u == "https://eridian.cloud/download/"+pubKey || u == "https://eridian.cloud/download/"+pemKey {
			continue
		}
		if !strings.HasPrefix(u, absBase) {
			t.Errorf("download URL %q is outside %s", u, absBase)
		}
	}
}

// TestFilesSignedAndDigested: every file in the data block has a download
// link, a .sig link, a table row for its size and digest, and a digest that
// is either the TBD placeholder or 64 hex characters.
func TestFilesSignedAndDigested(t *testing.T) {
	page := read(t, "index.html")
	d := data(t, page)
	if d.Version != version || d.Base != absBase {
		t.Errorf("release-data version/base = %q %q", d.Version, d.Base)
	}
	if len(d.Files) < 7 { // 2 deb, 2 rpm, 2 tar.gz, windows zip (the MSI only when built)
		t.Fatalf("only %d files in release-data", len(d.Files))
	}
	linked := map[string]bool{}
	for _, h := range hrefs(page) {
		if windowsLink(h) {
			h = strings.TrimPrefix(h, windowsVersion+"/")
		}
		linked[strings.TrimPrefix(strings.TrimPrefix(h, absBase), relBase)] = true
	}
	hexRe := regexp.MustCompile(`^[0-9a-f]{64}$`)
	inData := map[string]bool{}
	for _, f := range d.Files {
		inData[f.File] = true
		want := version
		if f.Platform == "windows" {
			want = windowsVersion
		}
		if !strings.Contains(f.File, want) {
			t.Errorf("%s: file name lacks version %s", f.File, want)
		}
		if !linked[f.File] {
			t.Errorf("%s: no download link", f.File)
		}
		if !linked[f.File+".sig"] {
			t.Errorf("%s: no .sig link", f.File)
		}
		if f.SHA256 != "TBD" && !hexRe.MatchString(f.SHA256) {
			t.Errorf("%s: sha256 %q is neither TBD nor 64 hex characters", f.File, f.SHA256)
		}
		switch v := f.SizeBytes.(type) {
		case string:
			if v != "TBD" {
				t.Errorf("%s: size_bytes %q", f.File, v)
			}
		case float64:
			if v <= 0 {
				t.Errorf("%s: size_bytes %v", f.File, v)
			}
		default:
			t.Errorf("%s: size_bytes missing", f.File)
		}
		row := regexp.MustCompile(`(?s)<tr data-file="` + regexp.QuoteMeta(f.File) + `">.*?</tr>`).FindString(page)
		if !strings.Contains(row, "data-size") || !strings.Contains(row, "data-sha") {
			t.Errorf("%s: no table row with size and SHA-256 cells", f.File)
		}
	}
	// Nothing is linked that the data block does not describe.
	for h := range linked {
		if !artifactRe.MatchString(h) || strings.HasPrefix(h, "SHA256SUMS") {
			continue
		}
		if !inData[strings.TrimSuffix(h, ".sig")] {
			t.Errorf("link %q: file is not in release-data", h)
		}
	}
	for _, want := range []string{"SHA256SUMS", "SHA256SUMS.sig", pubKey} {
		if !linked[want] {
			t.Errorf("no link to %s", want)
		}
	}
	for _, f := range []string{"eridian_" + version + "_amd64.deb", "eridian_" + version + "_arm64.deb", "eridian-" + windowsVersion + "-windows-amd64.zip"} {
		if !inData[f] {
			t.Errorf("release-data lacks %s", f)
		}
	}
}

// TestPageFacts: canonical link, title, navigation, platform tabs and the
// statement that Windows has no controller.
func TestPageFacts(t *testing.T) {
	page := read(t, "index.html")
	for _, want := range []string{
		`<link rel="canonical" href="https://eridian.cloud/download/">`,
		`<title>Download Eridian 1.3.0`,
		`The controller is not packaged for Windows.`,
		`href="../playground/index.html"`, `href="../guide/index.html"`, `href="../screens/index.html"`, `aria-current="page">Download</a>`,
		`href="../guide/reference.html"`,
		`role="tablist"`,
		`sudo ERIDIAN_ROLES=controller apt install ./`,
		`sudo eridian setup-url`,
		`ERIDIAN_ENROLL_TOKEN=`,
		`sha256sum -c SHA256SUMS`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	tabs := regexp.MustCompile(`role="tab" id="[^"]+" data-os="([a-z]+)" aria-controls="([a-z]+)"`).FindAllStringSubmatch(page, -1)
	if len(tabs) != 4 {
		t.Fatalf("%d platform tabs, want 4", len(tabs))
	}
	for _, m := range tabs {
		if m[1] != m[2] || !strings.Contains(page, `role="tabpanel" id="`+m[2]+`"`) {
			t.Errorf("tab %s has no panel", m[1])
		}
	}
	// The controller caveat sits inside the Windows panel.
	win := page[strings.Index(page, `role="tabpanel" id="windows"`):]
	if !strings.Contains(win[:strings.Index(win, "</section>")], "not packaged for Windows") {
		t.Error("Windows panel lacks the controller caveat")
	}
}

// TestDesignAndReleaseScript: the page is built on the shared stylesheet,
// keeps the anchors other pages and the script use, names no version in the
// shared header or footer, and still has the exact text the release script
// (dist/scratch/site-bump.py) rewrites: the upgrade sentence once and one
// single-line release-data row per file.
func TestDesignAndReleaseScript(t *testing.T) {
	page := read(t, "index.html")
	ui, own := strings.Index(page, `<link rel="stylesheet" href="../assets/ui.css">`), strings.Index(page, `<link rel="stylesheet" href="download.css">`)
	if ui < 0 || own < ui {
		t.Error("the page must load ../assets/ui.css, then download.css")
	}
	for _, id := range []string{"packages", "verify", "requirements", "upgrade", "detect", "windows-controller", "release-data"} {
		if !strings.Contains(page, `id="`+id+`"`) {
			t.Errorf("no element with id %q", id)
		}
	}
	for _, want := range []string{`<fieldset class="pick-step arch"`, `name="arch" value="amd64" checked`, `name="arch" value="arm64"`, `<code>uname -m</code>`} {
		if !strings.Contains(page, want) {
			t.Errorf("package chooser lacks %s", want)
		}
	}
	for _, part := range []string{`(?s)<header class="top">.*?</header>`, `(?s)<footer class="foot".*?</footer>`} {
		m := regexp.MustCompile(part).FindString(page)
		if m == "" {
			t.Errorf("no match for %s", part)
		}
		if v := regexp.MustCompile(`\d+\.\d+\.\d+`).FindString(m); v != "" {
			t.Errorf("version %s in the shared header or footer", v)
		}
	}
	if n := len(regexp.MustCompile(`<strong>`+regexp.QuoteMeta(version)+` upgrades [0-9.]+ in place\.</strong>`).FindAllString(page, -1)); n != 1 {
		t.Errorf("upgrade sentence found %d times, the release script needs exactly 1", n)
	}
	rows := regexp.MustCompile(`\{"file": "([^"]+)", [^}]*"size_bytes": (\d+), "sha256": "([0-9a-f]{64})"\}`).FindAllString(page, -1)
	if len(rows) != 7 || len(rows) != len(data(t, page).Files) {
		t.Errorf("%d release-data rows in the form the release script rewrites, want 7 (one per file)", len(rows))
	}
	if !strings.Contains(read(t, "download.js"), `classList.toggle("chosen"`) || !strings.Contains(read(t, "download.css"), "tr.chosen td.file a") {
		t.Error("the processor choice no longer marks the file to download")
	}
}

// TestNoOldName: the product name is Eridian everywhere; the retired name
// (spelled in pieces so this file does not contain it) appears nowhere.
func TestNoOldName(t *testing.T) {
	old := "m" + "eridian"
	for _, p := range []string{"index.html", "download.css", "download.js"} {
		body := read(t, p)
		if i := strings.Index(strings.ToLower(body), old); i >= 0 {
			t.Errorf("%s: old name near %q", p, body[max(0, i-30):min(len(body), i+40)])
		}
	}
}

// TestOffline: the page loads only its own files and never calls the
// network from script.
func TestOffline(t *testing.T) {
	page := read(t, "index.html")
	js := read(t, "download.js")
	for _, banned := range []string{"fetch(", "XMLHttpRequest", "sendBeacon", "WebSocket", "EventSource", "import("} {
		if strings.Contains(js, banned) || strings.Contains(page, banned) {
			t.Errorf("%s: the page must not make requests", banned)
		}
	}
	for _, m := range regexp.MustCompile(`\s(?:src|href)="([^"#]+)(?:#[^"]*)?"`).FindAllStringSubmatch(page, -1) {
		u := m[1]
		switch {
		case strings.HasPrefix(u, "https://eridian.cloud/"):
			continue
		case strings.Contains(u, "://"), strings.HasPrefix(u, "//"):
			t.Errorf("external reference %q", u)
			continue
		case artifactRe.MatchString(u), u == pubKey, u == pemKey, u == "../playground/":
			continue // hosted next to the page, or published with the new site
		}
		if _, err := os.Stat(filepath.FromSlash(u)); err != nil {
			t.Errorf("broken local reference %q", u)
		}
	}
	for _, m := range regexp.MustCompile(`url\(([^)]+)\)`).FindAllStringSubmatch(read(t, "download.css"), -1) {
		t.Errorf("download.css loads %s", m[1])
	}
}

// TestCommandsExist: every `eridian <cmd>` shown is dispatched by the CLI,
// and the signature check names a subcommand tools/signpkg has.
func TestCommandsExist(t *testing.T) {
	page := read(t, "index.html")
	root := filepath.Join("..", "..")
	cli := read(t, filepath.Join(root, "internal", "cli", "cli.go"))
	seen := map[string]bool{}
	tags := regexp.MustCompile(`<[^>]+>`)
	for _, pre := range regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`).FindAllStringSubmatch(page, -1) {
		text := html.UnescapeString(tags.ReplaceAllString(pre[1], ""))
		// "sudo -u eridian env ..." names the service user, not a command.
		text = strings.ReplaceAll(text, "-u eridian ", "")
		for _, m := range regexp.MustCompile(`eridian(?:\.exe'?)? ([a-z][a-z-]*)`).FindAllStringSubmatch(text, -1) {
			seen[m[1]] = true
		}
	}
	for _, m := range regexp.MustCompile(`<code>eridian ([a-z][a-z-]*)`).FindAllStringSubmatch(page, -1) {
		seen[m[1]] = true
	}
	for _, want := range []string{"setup-url", "enroll", "run", "config", "service", "node", "version"} {
		if !seen[want] {
			t.Errorf("no `eridian %s` command on the page", want)
		}
	}
	for c := range seen {
		if !strings.Contains(cli, `case "`+c+`"`) {
			t.Errorf("eridian %s: not dispatched by internal/cli/cli.go", c)
		}
	}
	// Signatures are checked with stock OpenSSL against the PEM key and the
	// raw FILE.ed25519.sig files written by `signpkg sign-raw`.
	if !strings.Contains(page, "openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin") ||
		!strings.Contains(page, "SHA256SUMS.ed25519.sig") {
		t.Error("no openssl signature verification command")
	}
	if !strings.Contains(read(t, filepath.Join(root, "tools", "signpkg", "main.go")), `case "sign-raw":`) {
		t.Error("tools/signpkg has no sign-raw subcommand")
	}
	for file, tokens := range map[string][]string{
		"internal/setup/commands.go":       {"ERIDIAN_ROLES=agent ERIDIAN_CONTROLLER_URL=", "ERIDIAN_NO_START=1 apt-get install -y ./eridian_", "sudo eridian setup-url", " START_SERVICE=0", "sudo -u eridian env "},
		"docs/windows-installer.md":        {"The controller is not packaged for Windows.", "ENROLL_TOKEN_FILE=C:\\temp\\invite.txt", "`EridianNode`"},
		"packaging/linux/README.md":        {"/var/lib/eridian/controller/bootstrap-token", "`eridian.service`"},
		"internal/enroll/remote/pkgsig.go": {`"eridian.package/v1\n"`},
		"tools/mkpkg/main.go":              {`"eridian-%s-%s.%s.rpm"`, `"eridian_%s_%s.deb"`},
	} {
		body := read(t, filepath.Join(root, filepath.FromSlash(file)))
		for _, tok := range tokens {
			if !strings.Contains(body, tok) {
				t.Errorf("%s no longer contains %q, which the downloads page relies on", file, tok)
			}
		}
	}
}

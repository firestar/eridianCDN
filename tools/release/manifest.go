package main

import (
	"bufio"
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"eridian/internal/enroll/remote"
)

// ManifestSchema identifies release-manifest.json.
const ManifestSchema = "eridian.release_manifest/v1"

// Publication and rollout are never decided by tooling: a candidate is
// always withheld until a human release owner approves it out of band.
// PublicationPublished is only written when the release owner passes
// manifest -approve-publication (release key only); verify accepts it only
// with -published. Fleet production rollout stays not_approved either way.
const (
	PublicationWithheld  = "withheld"
	PublicationPublished = "published"
	RolloutNotApproved   = "not_approved"
)

// Manifest is release-manifest.json.
type Manifest struct {
	Schema            string     `json:"schema"`
	Version           string     `json:"version"`
	Commit            string     `json:"commit"`
	SourceDateEpoch   int64      `json:"source_date_epoch"`
	Publication       string     `json:"publication"`
	ProductionRollout string     `json:"production_rollout"`
	Signing           Signing    `json:"signing"`
	Artifacts         []Artifact `json:"artifacts"`
	Targets           []Target   `json:"targets"`
	Checks            []Check    `json:"checks"`
	Gaps              []string   `json:"gaps"`
}

// Signing describes how artifacts were signed.
type Signing struct {
	Scheme      string `json:"scheme"`
	KeyKind     string `json:"key_kind"` // "test" or "release"
	PublicKey   string `json:"public_key"`
	Fingerprint string `json:"fingerprint"`
}

// Artifact is one file of the candidate.
type Artifact struct {
	Name            string `json:"name"`
	Size            int64  `json:"size"`
	SHA256          string `json:"sha256"`
	Signature       string `json:"signature,omitempty"` // detached .sig file name
	Signed          bool   `json:"signed"`              // .sig verifies against signing.public_key
	NativeSignature string `json:"native_signature"`    // format-native signature (Authenticode, rpm GPG, debsig)
}

// Target is one supported platform/package combination.
type Target struct {
	ID       string   `json:"id"`
	Platform string   `json:"platform"`
	Kind     string   `json:"kind"`
	Artifact string   `json:"artifact,omitempty"`
	Signed   bool     `json:"signed"`
	Status   string   `json:"status"` // verified | partially_verified | untested | failed | not_built
	Passed   []string `json:"passed,omitempty"`
	Failed   []string `json:"failed,omitempty"`
	Untested []string `json:"untested,omitempty"`
}

// Check is one verification result line.
type Check struct {
	ID     string `json:"id"`
	Status string `json:"status"` // pass | fail | skip
	Detail string `json:"detail,omitempty"`
}

type targetSpec struct {
	id, platform, kind string
	match              func(name, version string) bool
	checks             []string
}

func exact(f string) func(string, string) bool {
	return func(n, v string) bool { return n == strings.ReplaceAll(f, "{v}", v) }
}

// anyOf matches any of the name patterns (raw binary or its download archive).
func anyOf(fs ...string) func(string, string) bool {
	return func(n, v string) bool {
		for _, f := range fs {
			if exact(f)(n, v) {
				return true
			}
		}
		return false
	}
}

func rpmFor(arch string) func(string, string) bool {
	return func(n, _ string) bool {
		return strings.HasPrefix(n, "eridian-") && strings.HasSuffix(n, "."+arch+".rpm")
	}
}

// supportedTargets is the platform matrix from the project brief: Linux
// amd64/arm64 controller and nodes (deb, rpm, plain binary) and Windows x64
// nodes (MSI, plain binary). Each lists the checks that make it "verified".
var supportedTargets = []targetSpec{
	{"linux-amd64-deb", "linux/amd64", "deb", exact("eridian_{v}_amd64.deb"),
		[]string{"package-static:linux-amd64-deb", "lifecycle:linux-amd64-deb", "upgrade-rollback:linux-amd64-deb"}},
	{"linux-arm64-deb", "linux/arm64", "deb", exact("eridian_{v}_arm64.deb"),
		[]string{"package-static:linux-arm64-deb", "lifecycle:linux-arm64-deb", "upgrade-rollback:linux-arm64-deb"}},
	{"linux-amd64-rpm", "linux/amd64", "rpm", rpmFor("x86_64"),
		[]string{"package-static:linux-amd64-rpm", "lifecycle:linux-amd64-rpm", "upgrade-rollback:linux-amd64-rpm"}},
	{"linux-arm64-rpm", "linux/arm64", "rpm", rpmFor("aarch64"),
		[]string{"package-static:linux-arm64-rpm", "lifecycle:linux-arm64-rpm", "upgrade-rollback:linux-arm64-rpm"}},
	{"linux-amd64-bin", "linux/amd64", "binary", anyOf("eridian-{v}-linux-amd64", "eridian-{v}-linux-amd64.tar.gz"),
		[]string{"smoke:linux-amd64-bin"}},
	{"linux-arm64-bin", "linux/arm64", "binary", anyOf("eridian-{v}-linux-arm64", "eridian-{v}-linux-arm64.tar.gz"),
		[]string{"smoke:linux-arm64-bin"}},
	{"windows-amd64-exe", "windows/amd64", "binary", anyOf("eridian-{v}-windows-amd64.exe", "eridian-{v}-windows-amd64.zip"),
		[]string{"smoke:windows-amd64-exe"}},
	{"windows-amd64-msi", "windows/amd64", "msi", exact("Eridian-Node-{v}-x64.msi"),
		[]string{"lifecycle:windows-amd64-msi", "upgrade-rollback:windows-amd64-msi"}},
}

// readChecks parses "<id>\t<pass|fail|skip>\t<detail>" lines. Later lines
// for the same id win. Blank lines and # comments are ignored.
func readChecks(path string) ([]Check, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	idx := map[string]int{}
	var out []Check
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 2 {
			return nil, fmt.Errorf("%s:%d: want <id>TAB<status>[TAB<detail>]", path, n)
		}
		c := Check{ID: parts[0], Status: parts[1]}
		if len(parts) == 3 {
			c.Detail = parts[2]
		}
		switch c.Status {
		case "pass", "fail", "skip":
		default:
			return nil, fmt.Errorf("%s:%d: status %q (want pass, fail or skip)", path, n, c.Status)
		}
		if i, ok := idx[c.ID]; ok {
			out[i] = c
			continue
		}
		idx[c.ID] = len(out)
		out = append(out, c)
	}
	return out, sc.Err()
}

// metaFiles are generated per run and excluded from the artifact list.
var metaFiles = map[string]bool{
	"SHA256SUMS": true, "release-manifest.json": true, "RELEASE-NOTES.md": true, "checks.tsv": true,
}

// buildManifest inspects dir (artifacts and their .sig files) and the check
// results, and classifies every supported target.
func buildManifest(dir, version, commit string, epoch int64, pubText, keyKind string, pub ed25519.PublicKey, checks []Check) (*Manifest, error) {
	m := &Manifest{
		Schema: ManifestSchema, Version: version, Commit: commit, SourceDateEpoch: epoch,
		Publication: PublicationWithheld, ProductionRollout: RolloutNotApproved,
		Signing: Signing{
			Scheme:      "eridian.package/v1 detached Ed25519 (<file>.sig), same format as controller.remote_enroll.trusted_keys",
			KeyKind:     keyKind,
			PublicKey:   pubText,
			Fingerprint: remote.KeyFingerprint(pub),
		},
		Checks: checks,
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || strings.HasSuffix(name, remote.SigSuffix) || metaFiles[name] {
			continue
		}
		p := filepath.Join(dir, name)
		sum, size, err := sha256File(p)
		if err != nil {
			return nil, err
		}
		a := Artifact{Name: name, Size: size, SHA256: sum, NativeSignature: "none"}
		if _, err := os.Stat(p + remote.SigSuffix); err == nil {
			a.Signature = name + remote.SigSuffix
			a.Signed = remote.VerifyPackageFile(p, pub) == nil
		}
		m.Artifacts = append(m.Artifacts, a)
	}
	sort.Slice(m.Artifacts, func(i, j int) bool { return m.Artifacts[i].Name < m.Artifacts[j].Name })

	status := map[string]string{}
	for _, c := range checks {
		status[c.ID] = c.Status
	}
	for _, ts := range supportedTargets {
		t := Target{ID: ts.id, Platform: ts.platform, Kind: ts.kind}
		for _, a := range m.Artifacts {
			if ts.match(a.Name, version) {
				t.Artifact, t.Signed = a.Name, a.Signed
				break
			}
		}
		for _, id := range ts.checks {
			switch status[id] {
			case "pass":
				t.Passed = append(t.Passed, id)
			case "fail":
				t.Failed = append(t.Failed, id)
			default:
				t.Untested = append(t.Untested, id)
			}
		}
		switch {
		case t.Artifact == "":
			t.Status = "not_built"
		case len(t.Failed) > 0:
			t.Status = "failed"
		case len(t.Untested) == 0:
			t.Status = "verified"
		case len(t.Passed) > 0:
			t.Status = "partially_verified"
		default:
			t.Status = "untested"
		}
		m.Targets = append(m.Targets, t)
	}
	m.Gaps = gaps(m)
	return m, nil
}

func gaps(m *Manifest) []string {
	var g []string
	if m.Signing.KeyKind != "release" {
		g = append(g, fmt.Sprintf("signed with a %s key (%s), not a release key: signatures prove integrity of this candidate only", strings.ToUpper(m.Signing.KeyKind), m.Signing.Fingerprint))
	}
	var unsigned []string
	for _, a := range m.Artifacts {
		if !a.Signed {
			unsigned = append(unsigned, a.Name)
		}
	}
	if len(unsigned) > 0 {
		g = append(g, "UNSIGNED artifacts (no valid .sig): "+strings.Join(unsigned, ", "))
	}
	g = append(g, "no format-native signatures: .deb has no debsig/dpkg-sig, .rpm has no GPG header signature, .exe/.msi have no Authenticode; only detached Ed25519 .sig files")
	for _, t := range m.Targets {
		switch t.Status {
		case "verified":
		case "not_built":
			g = append(g, fmt.Sprintf("%s: NOT BUILT; untested: %s", t.ID, strings.Join(t.Untested, ", ")))
		case "failed":
			g = append(g, fmt.Sprintf("%s: FAILED %s", t.ID, strings.Join(t.Failed, ", ")))
		default:
			g = append(g, fmt.Sprintf("%s: %s; untested: %s", t.ID, strings.ToUpper(t.Status), strings.Join(t.Untested, ", ")))
		}
	}
	if base, _, pre := strings.Cut(m.Version, "-"); pre {
		for _, t := range m.Targets {
			if t.Kind == "msi" && t.Artifact != "" {
				g = append(g, fmt.Sprintf("%s: MSI ProductVersion drops the pre-release (%s -> %s), so the final %s MSI is not a major upgrade of this candidate; uninstall the candidate (data kept) before installing the final", t.ID, m.Version, base, base))
			}
		}
	}
	targetCheck := map[string]bool{}
	for _, ts := range supportedTargets {
		for _, id := range ts.checks {
			targetCheck[id] = true
		}
	}
	for _, c := range m.Checks {
		if c.Status == "fail" && !targetCheck[c.ID] { // target checks are reported per target above
			g = append(g, "check FAILED: "+c.ID+" "+c.Detail)
		}
	}
	if m.Publication == PublicationPublished {
		g = append(g, "publication PUBLISHED (approved by the release owner); fleet production rollout NOT APPROVED by this tooling")
	} else {
		g = append(g, "publication WITHHELD and production rollout NOT APPROVED: nothing was uploaded, tagged or deployed")
	}
	return g
}

// releaseNotes renders RELEASE-NOTES.md: the hand-written notes followed by
// generated artifact, verification and gap sections.
func releaseNotes(m *Manifest, handwritten string) string {
	var b strings.Builder
	if m.Publication == PublicationPublished {
		fmt.Fprintf(&b, "# Eridian %s — release\n\n", m.Version)
		fmt.Fprintf(&b, "> **Status: published release.** Publication: **%s**. Production rollout: **%s**.\n", strings.ToUpper(m.Publication), strings.ToUpper(strings.ReplaceAll(m.ProductionRollout, "_", " ")))
	} else {
		fmt.Fprintf(&b, "# Eridian %s — release candidate\n\n", m.Version)
		fmt.Fprintf(&b, "> **Status: candidate only.** Publication: **%s**. Production rollout: **%s**.\n", strings.ToUpper(m.Publication), strings.ToUpper(strings.ReplaceAll(m.ProductionRollout, "_", " ")))
	}
	if m.Signing.KeyKind != "release" {
		fmt.Fprintf(&b, "> Signed with a **%s KEY**. Do not trust these signatures outside verification drills.\n", strings.ToUpper(m.Signing.KeyKind))
	}
	fmt.Fprintf(&b, "\nCommit `%s`, SOURCE_DATE_EPOCH `%d`.\n\n", m.Commit, m.SourceDateEpoch)
	if s := strings.TrimSpace(handwritten); s != "" {
		b.WriteString(s + "\n\n")
	}
	b.WriteString("## Artifacts\n\n| File | Size | SHA-256 | Ed25519 .sig |\n| --- | ---: | --- | --- |\n")
	for _, a := range m.Artifacts {
		sig := "UNSIGNED"
		if a.Signed {
			sig = "valid"
		}
		fmt.Fprintf(&b, "| `%s` | %d | `%s` | %s |\n", a.Name, a.Size, a.SHA256, sig)
	}
	fmt.Fprintf(&b, "\nSigning key (%s): `%s` (%s)\n\n", m.Signing.KeyKind, m.Signing.PublicKey, m.Signing.Fingerprint)
	b.WriteString("Verify: `go run ./tools/release verify -dir <dir> -pub <key>` or per file `go run ./tools/signpkg verify -pub <key> <file>`.\n\n")
	b.WriteString("## Platform verification\n\n| Target | Artifact | Signed | Status | Passed | Untested / failed |\n| --- | --- | --- | --- | --- | --- |\n")
	for _, t := range m.Targets {
		art := t.Artifact
		if art == "" {
			art = "—"
		}
		fmt.Fprintf(&b, "| %s | %s | %v | **%s** | %s | %s |\n", t.ID, art, t.Signed, t.Status,
			strings.Join(t.Passed, ", "), strings.Join(append(append([]string(nil), t.Failed...), t.Untested...), ", "))
	}
	b.WriteString("\n## Checks\n\n")
	for _, c := range m.Checks {
		fmt.Fprintf(&b, "- `%s` **%s** %s\n", c.ID, c.Status, c.Detail)
	}
	b.WriteString("\n## Unsigned, untested and publication status\n\n")
	for _, g := range m.Gaps {
		fmt.Fprintf(&b, "- %s\n", g)
	}
	return b.String()
}

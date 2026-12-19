package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"meridian/internal/enroll/remote"
)

// goBinary builds a tiny Go program so the SBOM has real build info.
func goBinary(t *testing.T, dir, name string) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(filepath.Join(src, "go.mod"), []byte("module example.invalid/hello\n\ngo 1.22\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644))
	out := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, ".")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const lockJSON = `{"lockfileVersion":3,"packages":{
 "":{"name":"x"},
 "node_modules/react":{"version":"19.3.1","resolved":"https://registry.npmjs.org/react/-/react-19.3.1.tgz","integrity":"sha512-AAAA","license":"MIT"},
 "node_modules/@scope/lib":{"version":"1.0.0"},
 "node_modules/vite":{"version":"7.3.8","dev":true}}}`

func TestSBOMDeterministicAndComplete(t *testing.T) {
	dir := t.TempDir()
	bin := goBinary(t, dir, "meridian-1.0.0-rc.1-linux-"+runtime.GOARCH)
	deb := filepath.Join(dir, "meridian_1.0.0-rc.1_"+runtime.GOARCH+".deb")
	must(t, os.WriteFile(deb, []byte("deb"), 0o644))
	lock := filepath.Join(dir, "package-lock.json")
	must(t, os.WriteFile(lock, []byte(lockJSON), 0o644))
	t.Setenv("SOURCE_DATE_EPOCH", "1700000000")

	var outs [2][]byte
	for i := range outs {
		p := filepath.Join(dir, "sbom.json")
		must(t, run([]string{"sbom", "-version", "1.0.0-rc.1", "-lock", lock, "-out", p, deb, bin}, &bytes.Buffer{}))
		b, err := os.ReadFile(p)
		must(t, err)
		outs[i] = b
	}
	if !bytes.Equal(outs[0], outs[1]) {
		t.Fatal("SBOM not deterministic")
	}
	var doc spdxDoc
	must(t, json.Unmarshal(outs[0], &doc))
	if doc.SPDXVersion != "SPDX-2.3" || doc.CreationInfo.Created != "2023-11-14T22:13:20Z" {
		t.Fatalf("header %+v", doc.CreationInfo)
	}
	byName := map[string]spdxPackage{}
	for _, p := range doc.Packages {
		byName[p.Name] = p
	}
	if _, ok := byName["vite"]; ok {
		t.Fatal("dev dependency in SBOM")
	}
	if p := byName["@scope/lib"]; p.ExternalRefs[0].Locator != "pkg:npm/%40scope/lib@1.0.0" {
		t.Fatalf("scoped purl %+v", p.ExternalRefs)
	}
	if p := byName["react"]; p.LicenseDeclared != "MIT" || len(p.Checksums) != 1 || p.Checksums[0].Algorithm != "SHA512" {
		t.Fatalf("react %+v", p)
	}
	if p := byName["stdlib"]; !strings.HasPrefix(p.VersionInfo, "go1") {
		t.Fatalf("stdlib %+v", p)
	}
	b := byName[filepath.Base(bin)]
	if b.Purpose != "APPLICATION" || len(b.Checksums[0].Value) != 64 {
		t.Fatalf("binary %+v", b)
	}
	rel := func(a, typ, c string) bool {
		for _, r := range doc.Relationships {
			if r.Element == a && r.Type == typ && r.Related == c {
				return true
			}
		}
		return false
	}
	if !rel(byName[filepath.Base(deb)].SPDXID, "CONTAINS", b.SPDXID) {
		t.Fatal("deb does not contain the binary")
	}
	if !rel(b.SPDXID, "CONTAINS", byName["react"].SPDXID) || !rel("SPDXRef-DOCUMENT", "DESCRIBES", b.SPDXID) {
		t.Fatal("missing relationships")
	}
}

func testKey(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey, string) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	return priv, pub, "ed25519:" + base64.StdEncoding.EncodeToString(pub)
}

// candidate writes a minimal signed candidate the way release-candidate.sh does.
func candidate(t *testing.T, checks string) (string, ed25519.PrivateKey, string) {
	dir := t.TempDir()
	priv, _, pubText := testKey(t)
	for _, n := range []string{"meridian_1.0.0_amd64.deb", "meridian-1.0.0-1.x86_64.rpm", "meridian-1.0.0-linux-amd64", "sbom.spdx.json"} {
		must(t, os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644))
		must(t, remote.SignPackage(filepath.Join(dir, n), priv))
	}
	// An unsigned artifact must be reported.
	must(t, os.WriteFile(filepath.Join(dir, "meridian-1.0.0-windows-amd64.exe"), []byte("exe"), 0o644))
	cf := filepath.Join(dir, "checks.tsv")
	must(t, os.WriteFile(cf, []byte(checks), 0o644))
	must(t, run([]string{"manifest", "-dir", dir, "-version", "1.0.0", "-pub", pubText, "-checks", cf}, &bytes.Buffer{}))
	return dir, priv, pubText
}

func sumsAndSign(t *testing.T, dir string, priv ed25519.PrivateKey) {
	var b strings.Builder
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		n := e.Name()
		if strings.HasSuffix(n, ".sig") || n == "SHA256SUMS" || n == "checks.tsv" {
			continue
		}
		sum, _, err := sha256File(filepath.Join(dir, n))
		must(t, err)
		b.WriteString(sum + "  " + n + "\n")
		// Like release-candidate.sh: only the generated manifest and notes are signed here.
		if _, err := os.Stat(filepath.Join(dir, n+".sig")); err != nil && metaFiles[n] {
			must(t, remote.SignPackage(filepath.Join(dir, n), priv))
		}
	}
	must(t, os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(b.String()), 0o644))
	must(t, remote.SignPackage(filepath.Join(dir, "SHA256SUMS"), priv))
}

func TestManifestClassifiesTargets(t *testing.T) {
	checks := "# comment\n" +
		"reproducible\tpass\ttwo builds identical\n" +
		"package-static:linux-amd64-deb\tpass\n" +
		"lifecycle:linux-amd64-deb\tpass\n" +
		"upgrade-rollback:linux-amd64-deb\tfail\tfirst\n" +
		"upgrade-rollback:linux-amd64-deb\tpass\tretried\n" +
		"package-static:linux-amd64-rpm\tpass\n" +
		"smoke:linux-amd64-bin\tfail\texit 2\n" +
		"native:windows-amd64-authenticode\tfail\tno cert\n"
	dir, _, pubText := candidate(t, checks)
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, "release-manifest.json"))
	must(t, err)
	must(t, json.Unmarshal(b, &m))
	if m.Publication != "withheld" || m.ProductionRollout != "not_approved" || m.Signing.KeyKind != "test" || m.Signing.PublicKey != pubText {
		t.Fatalf("manifest header %+v", m)
	}
	want := map[string]string{
		"linux-amd64-deb":   "verified",
		"linux-arm64-deb":   "not_built",
		"linux-amd64-rpm":   "partially_verified",
		"linux-amd64-bin":   "failed",
		"windows-amd64-exe": "untested",
		"windows-amd64-msi": "not_built",
	}
	for _, tg := range m.Targets {
		if w, ok := want[tg.ID]; ok && tg.Status != w {
			t.Errorf("%s = %s, want %s", tg.ID, tg.Status, w)
		}
		if tg.ID == "windows-amd64-exe" && tg.Signed {
			t.Error("unsigned exe reported signed")
		}
		if tg.ID == "linux-amd64-deb" && !tg.Signed {
			t.Error("signed deb reported unsigned")
		}
	}
	notes, err := os.ReadFile(filepath.Join(dir, "RELEASE-NOTES.md"))
	must(t, err)
	for _, s := range []string{"Publication: **WITHHELD**", "TEST KEY", "UNSIGNED artifacts (no valid .sig): meridian-1.0.0-windows-amd64.exe",
		"windows-amd64-msi: NOT BUILT", "linux-amd64-bin: FAILED smoke:linux-amd64-bin", "no format-native signatures",
		"check FAILED: native:windows-amd64-authenticode no cert"} {
		if !strings.Contains(string(notes), s) {
			t.Errorf("notes missing %q", s)
		}
	}
}

func TestManifestMSIPrereleaseGap(t *testing.T) {
	dir := t.TempDir()
	_, pub, pubText := testKey(t)
	must(t, os.WriteFile(filepath.Join(dir, "Meridian-Node-1.0.0-rc.2-x64.msi"), []byte("msi"), 0o644))
	checks := []Check{{ID: "lifecycle:windows-amd64-msi", Status: "pass"}, {ID: "upgrade-rollback:windows-amd64-msi", Status: "pass"}}
	m, err := buildManifest(dir, "1.0.0-rc.2", "c", 0, pubText, "test", pub, checks)
	must(t, err)
	var msi Target
	for _, tg := range m.Targets {
		if tg.ID == "windows-amd64-msi" {
			msi = tg
		}
	}
	if msi.Status != "verified" || msi.Artifact != "Meridian-Node-1.0.0-rc.2-x64.msi" {
		t.Fatalf("msi target %+v", msi)
	}
	if !strings.Contains(strings.Join(m.Gaps, "\n"), "windows-amd64-msi: MSI ProductVersion drops the pre-release (1.0.0-rc.2 -> 1.0.0)") {
		t.Errorf("gaps miss the MSI rc -> final note: %q", m.Gaps)
	}
	m, err = buildManifest(dir, "1.0.0", "c", 0, pubText, "test", pub, checks)
	must(t, err)
	if strings.Contains(strings.Join(m.Gaps, "\n"), "ProductVersion") {
		t.Error("final version must not carry the pre-release MSI gap")
	}
}
func TestReadChecksRejectsBadStatus(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.tsv")
	must(t, os.WriteFile(p, []byte("x\tok\n"), 0o644))
	if _, err := readChecks(p); err == nil {
		t.Fatal("accepted status ok")
	}
}

func TestVerifyDir(t *testing.T) {
	dir, priv, pubText := candidate(t, "")
	// The unsigned exe makes verify fail until it is signed too.
	sumsAndSign(t, dir, priv)
	if err := run([]string{"verify", "-dir", dir, "-pub", pubText}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "windows-amd64.exe") {
		t.Fatalf("unsigned exe passed verify: %v", err)
	}
	must(t, remote.SignPackage(filepath.Join(dir, "meridian-1.0.0-windows-amd64.exe"), priv))
	if err := run([]string{"verify", "-dir", dir, "-pub", pubText}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	// Wrong key.
	_, _, other := testKey(t)
	if err := run([]string{"verify", "-dir", dir, "-pub", other}, &bytes.Buffer{}); err == nil {
		t.Fatal("verified with a foreign key")
	}
	// Tampered artifact.
	deb := filepath.Join(dir, "meridian_1.0.0_amd64.deb")
	must(t, os.WriteFile(deb, []byte("evil"), 0o644))
	if err := run([]string{"verify", "-dir", dir, "-pub", pubText}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("tamper not detected: %v", err)
	}
	must(t, os.WriteFile(deb, []byte("meridian_1.0.0_amd64.deb"), 0o644))
	// Unlisted extra file.
	must(t, os.WriteFile(filepath.Join(dir, "extra.bin"), []byte("x"), 0o644))
	if err := run([]string{"verify", "-dir", dir, "-pub", pubText}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "not listed") {
		t.Fatalf("extra file not detected: %v", err)
	}
	must(t, os.Remove(filepath.Join(dir, "extra.bin")))
	// Manifest flipped to published, re-hashed and re-signed: still refused.
	mp := filepath.Join(dir, "release-manifest.json")
	b, _ := os.ReadFile(mp)
	must(t, os.WriteFile(mp, bytes.Replace(b, []byte(`"withheld"`), []byte(`"published"`), 1), 0o644))
	must(t, os.Remove(mp+".sig"))
	sumsAndSign(t, dir, priv)
	if err := run([]string{"verify", "-dir", dir, "-pub", pubText}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "withheld") {
		t.Fatalf("published manifest accepted: %v", err)
	}
}

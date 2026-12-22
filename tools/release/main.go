// Command release assembles and verifies Eridian release candidates.
// Local only: it never uploads, tags or deploys anything.
//
//	go run ./tools/release sbom -version V -lock web/package-lock.json -out sbom.spdx.json ARTIFACT...
//	go run ./tools/release manifest -dir DIR -version V -pub ed25519:... -key-kind test|release -checks checks.tsv [-notes FILE] [-approve-publication]
//	go run ./tools/release verify -dir DIR -pub ed25519:... [-published]
//
// manifest writes DIR/release-manifest.json (eridian.release_manifest/v1)
// and DIR/RELEASE-NOTES.md; -approve-publication records the release
// owner's approval as publication "published" and needs -key-kind release.
// verify checks SHA256SUMS, every detached .sig and that the manifest still
// says publication "withheld", or with -published that it is an approved
// release signed with the release key. See docs/release.md for the whole
// workflow (scripts/release-candidate.sh).
package main

import (
	"bufio"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"eridian/internal/config"
	"eridian/internal/enroll/remote"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func epochEnv() (int64, error) {
	v := os.Getenv("SOURCE_DATE_EPOCH")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("SOURCE_DATE_EPOCH: %w", err)
	}
	return n, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: release sbom|manifest|verify ...")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "sbom":
		version := fs.String("version", "0.0.0-dev", "release version")
		lock := fs.String("lock", "web/package-lock.json", "npm lockfile of the embedded console (\"\" to skip)")
		out := fs.String("out", "", "SPDX JSON file to write")
		if err := fs.Parse(args[1:]); err != nil || *out == "" || fs.NArg() == 0 {
			return errors.New("sbom -version V -out FILE [-lock FILE] ARTIFACT...")
		}
		epoch, err := epochEnv()
		if err != nil {
			return err
		}
		doc, err := buildSBOM(*version, *lock, epoch, fs.Args())
		if err != nil {
			return err
		}
		if err := writeJSON(*out, doc); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "sbom %s: %d packages\n", filepath.Base(*out), len(doc.Packages))
		return nil
	case "manifest":
		dir := fs.String("dir", "", "candidate directory")
		version := fs.String("version", "", "release version")
		commit := fs.String("commit", "unknown", "source commit")
		pubArg := fs.String("pub", "", "signing public key ed25519:<base64>")
		keyKind := fs.String("key-kind", "test", "test or release")
		checksFile := fs.String("checks", "", "check results (<id>TAB<pass|fail|skip>TAB<detail>)")
		notes := fs.String("notes", "", "hand-written release notes (Markdown) to include")
		approve := fs.Bool("approve-publication", false, "release owner approved public release: write publication \"published\" (needs -key-kind release)")
		if err := fs.Parse(args[1:]); err != nil || *dir == "" || *version == "" || *pubArg == "" || fs.NArg() != 0 {
			return errors.New("manifest -dir DIR -version V -pub ed25519:... [-key-kind test|release] [-checks FILE] [-notes FILE] [-approve-publication]")
		}
		if *keyKind != "test" && *keyKind != "release" {
			return fmt.Errorf("-key-kind %q (want test or release)", *keyKind)
		}
		if *approve && *keyKind != "release" {
			return errors.New("-approve-publication needs -key-kind release")
		}
		pub, err := config.ParseTrustedKey(*pubArg)
		if err != nil {
			return err
		}
		epoch, err := epochEnv()
		if err != nil {
			return err
		}
		checks, err := readChecks(*checksFile)
		if err != nil {
			return err
		}
		m, err := buildManifest(*dir, *version, *commit, epoch, *pubArg, *keyKind, pub, checks)
		if err != nil {
			return err
		}
		if *approve {
			m.Publication = PublicationPublished
			m.Gaps = gaps(m)
		}
		hand := ""
		if *notes != "" {
			b, err := os.ReadFile(*notes)
			if err != nil {
				return err
			}
			hand = string(b)
		}
		if err := writeJSON(filepath.Join(*dir, "release-manifest.json"), m); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(*dir, "RELEASE-NOTES.md"), []byte(releaseNotes(m, hand)), 0o644); err != nil {
			return err
		}
		for _, t := range m.Targets {
			fmt.Fprintf(stdout, "%-18s %-18s signed=%v\n", t.ID, t.Status, t.Signed)
		}
		return nil
	case "verify":
		dir := fs.String("dir", "", "candidate directory")
		pubArg := fs.String("pub", "", "trusted key ed25519:<base64>")
		published := fs.Bool("published", false, "expect an approved, release-key-signed published manifest instead of a withheld candidate")
		if err := fs.Parse(args[1:]); err != nil || *dir == "" || *pubArg == "" || fs.NArg() != 0 {
			return errors.New("verify -dir DIR -pub ed25519:... [-published]")
		}
		pub, err := config.ParseTrustedKey(*pubArg)
		if err != nil {
			return err
		}
		n, err := verifyDir(*dir, pub, *published)
		if err != nil {
			return err
		}
		state := "publication withheld"
		if *published {
			state = "published, release key"
		}
		fmt.Fprintf(stdout, "verified %d files, SHA256SUMS signature and manifest (%s)\n", n, state)
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}

// verifyDir checks that SHA256SUMS is signed, every file it lists matches
// its digest and has a valid .sig, every artifact in the directory is
// listed, and the manifest agrees and still withholds publication (or, with
// published, is an approved release signed with a release key).
func verifyDir(dir string, pub ed25519.PublicKey, published bool) (int, error) {
	sums := filepath.Join(dir, "SHA256SUMS")
	if err := remote.VerifyPackageFile(sums, pub); err != nil {
		return 0, fmt.Errorf("SHA256SUMS: %w", err)
	}
	f, err := os.Open(sums)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	listed := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		sum, name, ok := strings.Cut(sc.Text(), "  ")
		if !ok || len(sum) != 64 || name == "" || filepath.Base(name) != name {
			return 0, fmt.Errorf("SHA256SUMS: malformed line %q", sc.Text())
		}
		listed[name] = sum
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	var problems []string
	for name, want := range listed {
		p := filepath.Join(dir, name)
		got, _, err := sha256File(p)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if got != want {
			problems = append(problems, name+": SHA-256 mismatch")
		}
		if err := remote.VerifyPackageFile(p, pub); err != nil {
			problems = append(problems, name+": "+err.Error())
		}
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	for _, e := range ents {
		n := e.Name()
		// files.json is the download-site index, written after SHA256SUMS (it lists
		// SHA256SUMS itself), so it cannot be listed there; it must carry its own .sig.
		if n == "files.json" {
			if err := remote.VerifyPackageFile(filepath.Join(dir, n), pub); err != nil {
				problems = append(problems, n+": "+err.Error())
			}
			continue
		}
		if e.IsDir() || strings.HasPrefix(n, ".") || strings.HasSuffix(n, remote.SigSuffix) || n == "SHA256SUMS" || n == "checks.tsv" {
			continue
		}
		if _, ok := listed[n]; !ok {
			problems = append(problems, n+": not listed in SHA256SUMS")
		}
	}
	var m Manifest
	if b, err := os.ReadFile(filepath.Join(dir, "release-manifest.json")); err != nil {
		problems = append(problems, "release-manifest.json: "+err.Error())
	} else if err := json.Unmarshal(b, &m); err != nil {
		problems = append(problems, "release-manifest.json: "+err.Error())
	} else {
		if m.Schema != ManifestSchema {
			problems = append(problems, "release-manifest.json: schema "+m.Schema)
		}
		if published {
			if m.Publication != PublicationPublished || m.Signing.KeyKind != "release" || m.ProductionRollout != RolloutNotApproved {
				problems = append(problems, "release-manifest.json: -published needs publication published, key_kind release")
			}
		} else if m.Publication != PublicationWithheld || m.ProductionRollout != RolloutNotApproved {
			problems = append(problems, "release-manifest.json: candidate must stay withheld / not approved")
		}
		if m.Signing.Fingerprint != remote.KeyFingerprint(pub) {
			problems = append(problems, "release-manifest.json: signed by a different key")
		}
		for _, a := range m.Artifacts {
			if listed[a.Name] != a.SHA256 {
				problems = append(problems, a.Name+": manifest digest differs from SHA256SUMS")
			}
		}
	}
	if len(problems) > 0 {
		return 0, errors.New(strings.Join(problems, "; "))
	}
	return len(listed), nil
}

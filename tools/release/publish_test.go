package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"eridian/internal/enroll/remote"
)

func TestApprovePublication(t *testing.T) {
	dir, priv, pubText := candidate(t, "")
	must(t, remote.SignPackage(filepath.Join(dir, "eridian-1.0.0-windows-amd64.exe"), priv))
	// A test key can never approve publication.
	if err := run([]string{"manifest", "-dir", dir, "-version", "1.0.0", "-pub", pubText, "-approve-publication"}, &bytes.Buffer{}); err == nil {
		t.Fatal("test key approved publication")
	}
	must(t, run([]string{"manifest", "-dir", dir, "-version", "1.0.0", "-pub", pubText, "-key-kind", "release", "-approve-publication"}, &bytes.Buffer{}))
	sumsAndSign(t, dir, priv)
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, "release-manifest.json"))
	must(t, err)
	must(t, json.Unmarshal(b, &m))
	if m.Publication != PublicationPublished || m.ProductionRollout != RolloutNotApproved {
		t.Fatalf("manifest %s / %s", m.Publication, m.ProductionRollout)
	}
	// Default verify still refuses a published manifest; -published accepts it.
	if err := run([]string{"verify", "-dir", dir, "-pub", pubText}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "withheld") {
		t.Fatalf("published manifest passed default verify: %v", err)
	}
	must(t, run([]string{"verify", "-dir", dir, "-pub", pubText, "-published"}, &bytes.Buffer{}))
	// files.json (site index, written after SHA256SUMS) needs its own valid .sig.
	fj := filepath.Join(dir, "files.json")
	must(t, os.WriteFile(fj, []byte("[]"), 0o644))
	if err := run([]string{"verify", "-dir", dir, "-pub", pubText, "-published"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "files.json") {
		t.Fatalf("unsigned files.json accepted: %v", err)
	}
	must(t, remote.SignPackage(fj, priv))
	must(t, run([]string{"verify", "-dir", dir, "-pub", pubText, "-published"}, &bytes.Buffer{}))
}

func TestPublishedVerifyRefusesWithheld(t *testing.T) {
	dir, priv, pubText := candidate(t, "")
	must(t, remote.SignPackage(filepath.Join(dir, "eridian-1.0.0-windows-amd64.exe"), priv))
	sumsAndSign(t, dir, priv)
	if err := run([]string{"verify", "-dir", dir, "-pub", pubText, "-published"}, &bytes.Buffer{}); err == nil {
		t.Fatal("-published accepted a withheld test-key candidate")
	}
}

func TestArchiveTargets(t *testing.T) {
	dir := t.TempDir()
	_, pub, pubText := testKey(t)
	for _, n := range []string{"eridian-1.0.0-linux-amd64.tar.gz", "eridian-1.0.0-windows-amd64.zip"} {
		must(t, os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644))
	}
	m, err := buildManifest(dir, "1.0.0", "c", 0, pubText, "release", pub, nil)
	must(t, err)
	got := map[string]string{}
	for _, tg := range m.Targets {
		got[tg.ID] = tg.Artifact
	}
	if got["linux-amd64-bin"] != "eridian-1.0.0-linux-amd64.tar.gz" || got["windows-amd64-exe"] != "eridian-1.0.0-windows-amd64.zip" {
		t.Fatalf("archive targets %v", got)
	}
}

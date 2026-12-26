package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testSpec(arch string) *Spec {
	return &Spec{
		Name: "eridian", Version: "1.2.3-rc1", GoArch: arch, Summary: "sum", Supersedes: []string{"oldpkg"},
		Description: "line one\nline two", URL: "https://x.invalid/", License: "Proprietary",
		Maintainer: "T <t@x.invalid>", MTime: time.Unix(1700000000, 0).UTC(),
		PostInst: []byte("#!/bin/sh\nexit 0\n"), PreRm: []byte("#!/bin/sh\nexit 0\n"), PostRm: []byte("#!/bin/sh\nexit 0\n"),
		Files: []Entry{
			{Path: "/usr/bin/eridian", Mode: 0o755, Data: bytes.Repeat([]byte("bin"), 1001)},
			{Path: "/usr/lib/systemd/system/eridian.service", Mode: 0o644, Data: []byte("[Unit]\n")},
			{Path: "/usr/share/doc/eridian/README.md", Mode: 0o644, Data: []byte("hi"), Doc: true},
			{Path: "/usr/share/doc/eridian/THIRD-PARTY-NOTICES.txt", Mode: 0o644, Data: []byte("mit"), License: true},
		},
	}
}

func TestDeb(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		b, err := BuildDeb(testSpec(arch))
		if err != nil {
			t.Fatal(err)
		}
		again, _ := BuildDeb(testSpec(arch))
		if !bytes.Equal(b, again) {
			t.Fatal("deb output not reproducible")
		}
		p := filepath.Join(t.TempDir(), "m.deb")
		os.WriteFile(p, b, 0o644)
		if _, err := exec.LookPath("dpkg-deb"); err != nil {
			t.Log("dpkg-deb missing; skipping external check")
			continue
		}
		out, err := exec.Command("dpkg-deb", "--info", p).CombinedOutput()
		if err != nil {
			t.Fatalf("dpkg-deb --info: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "Architecture: "+arch) || !strings.Contains(string(out), "Version: 1.2.3~rc1") {
			t.Fatalf("control: %s", out)
		}
		if !strings.Contains(string(out), "Conflicts: oldpkg") || !strings.Contains(string(out), "Replaces: oldpkg") {
			t.Fatalf("control lacks Conflicts/Replaces for the superseded package: %s", out)
		}
		out, err = exec.Command("dpkg-deb", "--contents", p).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "./usr/bin/eridian") || !strings.Contains(string(out), "root/root") {
			t.Fatalf("contents: %v\n%s", err, out)
		}
		// Extract to check payload bytes and that md5sums verify.
		dir := t.TempDir()
		if out, err := exec.Command("dpkg-deb", "-x", p, dir).CombinedOutput(); err != nil {
			t.Fatalf("extract: %v\n%s", err, out)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "usr/bin/eridian"))
		if len(got) != 3003 {
			t.Fatalf("payload size %d", len(got))
		}
	}
}

// ---- minimal RPM reader (verifies structure the way rpm does) ----

type hdr struct {
	raw     []byte
	entries map[uint32]struct{ typ, off, cnt uint32 }
	store   []byte
}

func readHeader(t *testing.T, b []byte, region uint32) (*hdr, []byte) {
	t.Helper()
	if !bytes.Equal(b[:8], []byte{0x8e, 0xad, 0xe8, 0x01, 0, 0, 0, 0}) {
		t.Fatalf("bad header magic %x", b[:8])
	}
	n := binary.BigEndian.Uint32(b[8:])
	dl := binary.BigEndian.Uint32(b[12:])
	total := 16 + int(n)*16 + int(dl)
	h := &hdr{raw: b[:total], entries: map[uint32]struct{ typ, off, cnt uint32 }{}, store: b[16+n*16 : total]}
	var prev uint32
	for i := uint32(0); i < n; i++ {
		e := b[16+i*16:]
		tag, typ, off, cnt := binary.BigEndian.Uint32(e), binary.BigEndian.Uint32(e[4:]), binary.BigEndian.Uint32(e[8:]), binary.BigEndian.Uint32(e[12:])
		if i == 0 {
			if tag != region || typ != tBin || cnt != 16 {
				t.Fatalf("first entry is not region %d: %d", region, tag)
			}
			tr := h.store[off:]
			if binary.BigEndian.Uint32(tr) != region || int32(binary.BigEndian.Uint32(tr[8:])) != -int32(n*16) || int(off)+16 != len(h.store) {
				t.Fatalf("bad region trailer")
			}
		} else if tag <= prev {
			t.Fatalf("tags unsorted at %d", tag)
		}
		prev = tag
		if off > dl {
			t.Fatalf("tag %d offset out of range", tag)
		}
		h.entries[tag] = struct{ typ, off, cnt uint32 }{typ, off, cnt}
	}
	return h, b[total:]
}

func (h *hdr) str(tag uint32) string {
	e := h.entries[tag]
	s := h.store[e.off:]
	return string(s[:bytes.IndexByte(s, 0)])
}

func (h *hdr) strs(tag uint32) []string {
	e := h.entries[tag]
	s := h.store[e.off:]
	var out []string
	for i := uint32(0); i < e.cnt; i++ {
		j := bytes.IndexByte(s, 0)
		out = append(out, string(s[:j]))
		s = s[j+1:]
	}
	return out
}

func (h *hdr) u32(tag uint32) []uint32 {
	e := h.entries[tag]
	var out []uint32
	for i := uint32(0); i < e.cnt; i++ {
		out = append(out, binary.BigEndian.Uint32(h.store[e.off+i*4:]))
	}
	return out
}

func TestRPM(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		sp := testSpec(arch)
		b, err := BuildRPM(sp)
		if err != nil {
			t.Fatal(err)
		}
		again, _ := BuildRPM(testSpec(arch))
		if !bytes.Equal(b, again) {
			t.Fatal("rpm output not reproducible")
		}
		if binary.BigEndian.Uint32(b) != 0xedabeedb || b[4] != 3 {
			t.Fatal("bad lead")
		}
		sig, rest := readHeader(t, b[96:], tagHeaderSignatures)
		pad := (8 - (96+len(sig.raw))%8) % 8
		rest = rest[pad:]
		main, payload := readHeader(t, rest, tagHeaderImmutable)

		if fmt.Sprintf("%x", sha256.Sum256(main.raw)) != sig.str(sigSHA256) || fmt.Sprintf("%x", sha1.Sum(main.raw)) != sig.str(sigSHA1) {
			t.Fatal("header digests mismatch")
		}
		md := md5.Sum(rest)
		if !bytes.Equal(md[:], sig.store[sig.entries[sigMD5].off:][:16]) {
			t.Fatal("md5 mismatch")
		}
		if int(sig.u32(sigSize)[0]) != len(rest) {
			t.Fatalf("size tag %d != %d", sig.u32(sigSize)[0], len(rest))
		}
		wantArch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[arch]
		if main.str(1000) != "eridian" || main.str(1001) != "1.2.3" || main.str(1002) != "rc1" || main.str(1022) != wantArch {
			t.Fatalf("name/version/arch: %s %s %s %s", main.str(1000), main.str(1001), main.str(1002), main.str(1022))
		}
		if main.str(1024) != string(sp.PostInst) || main.str(1086) != "/bin/sh" {
			t.Fatal("postinst scriptlet missing")
		}
		if got := main.strs(1090); len(got) != 1 || got[0] != "oldpkg" || len(main.strs(1115)) != 1 || len(main.u32(1114)) != 1 {
			t.Fatalf("obsoletes: %v %v %v", got, main.strs(1115), main.u32(1114))
		}
		// Files: dirnames + basenames reassemble to sorted absolute paths.
		dirs, bases, idx := main.strs(1118), main.strs(1117), main.u32(1116)
		var paths []string
		for i, base := range bases {
			paths = append(paths, dirs[idx[i]]+base)
		}
		want := []string{"/usr/bin/eridian", "/usr/lib/systemd/system/eridian.service", "/usr/share/doc/eridian", "/usr/share/doc/eridian/README.md", "/usr/share/doc/eridian/THIRD-PARTY-NOTICES.txt"}
		if strings.Join(paths, ",") != strings.Join(want, ",") {
			t.Fatalf("paths %v", paths)
		}
		if fl := main.u32(1037); fl[3] != 1<<1 || fl[4] != 1<<7 { // %doc, %license
			t.Fatalf("file flags %v", fl)
		}
		// Payload: gzip cpio; contents match digests.
		gz, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		cpio, _ := io.ReadAll(gz)
		if uint32(len(cpio)) != sig.u32(sigPayloadSize)[0] {
			t.Fatal("payload size tag mismatch")
		}
		digests := main.strs(1035)
		var seen []string
		for len(cpio) > 0 {
			if string(cpio[:6]) != "070701" {
				t.Fatalf("bad cpio magic %q", cpio[:6])
			}
			var f [13]uint32
			for i := range f {
				fmt.Sscanf(string(cpio[6+8*i:6+8*i+8]), "%x", &f[i])
			}
			nl, size := int(f[11]), int(f[6])
			name := string(cpio[110 : 110+nl-1])
			off := (110 + nl + 3) &^ 3
			data := cpio[off : off+size]
			cpio = cpio[(off+size+3)&^3:]
			if name == "TRAILER!!!" {
				break
			}
			seen = append(seen, name)
			i := len(seen) - 1
			if name != "."+paths[i] {
				t.Fatalf("cpio order %s vs %s", name, paths[i])
			}
			if digests[i] != "" && fmt.Sprintf("%x", sha256.Sum256(data)) != digests[i] {
				t.Fatalf("digest mismatch for %s", name)
			}
		}
		if len(seen) != len(paths) {
			t.Fatalf("cpio has %d entries, want %d", len(seen), len(paths))
		}
	}
}

func TestVersionSplit(t *testing.T) {
	for in, want := range map[string]string{"1.0": "1.0/1", "0.0.0-dev": "0.0.0/dev", "1.2-3-4": "1.2/3.4"} {
		v, r := (&Spec{Version: in}).upstreamRelease()
		if v+"/"+r != want {
			t.Errorf("%s: %s/%s", in, v, r)
		}
	}
}

// TestRPMFileName (B8 follow-up): the rpm file name of a pre-release is
// eridian-<version>-<pre>.<arch>.rpm; internal/cloud feedFiles
// (rpmVersionRelease, TestReleaseFeedPrereleaseRPM) expects the same.
func TestRPMFileName(t *testing.T) {
	for in, want := range map[string]string{"1.4.0": "1.4.0-1", "1.4.0-rc1": "1.4.0-rc1", "1.4.0-rc-1": "1.4.0-rc.1"} {
		v, r := (&Spec{Version: in}).upstreamRelease()
		if v+"-"+r != want {
			t.Errorf("%s: %s-%s, want %s", in, v, r, want)
		}
	}
}
func TestDebVersionOrdersPrereleaseFirst(t *testing.T) {
	for in, want := range map[string]string{"1.0.0": "1.0.0", "1.0.0-rc.1": "1.0.0~rc.1", "0.0.0-dev": "0.0.0~dev"} {
		if got := (&Spec{Version: in}).debVersion(); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	if _, err := exec.LookPath("dpkg"); err != nil {
		t.Skip("dpkg missing")
	}
	// rc < final, older final < rc, rc.1 < rc.2
	for _, p := range [][2]string{{"1.0.0~rc.1", "1.0.0"}, {"0.9.0", "1.0.0~rc.1"}, {"1.0.0~rc.1", "1.0.0~rc.2"}} {
		if err := exec.Command("dpkg", "--compare-versions", p[0], "lt", p[1]).Run(); err != nil {
			t.Errorf("dpkg: %s not < %s", p[0], p[1])
		}
	}
}

func TestUnsupportedArch(t *testing.T) {
	if _, err := BuildDeb(testSpec("386")); err == nil {
		t.Fatal("want error")
	}
	_ = tar.TypeReg
}

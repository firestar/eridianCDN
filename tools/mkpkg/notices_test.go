package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"eridian/internal/licenses"
)

// TestEveryPackageHasNotices builds each format twice through the command and
// looks for the notices in it.
func TestEveryPackageHasNotices(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "eridian")
	if err := os.WriteFile(exe, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	build := func(format string) string {
		t.Helper()
		out := t.TempDir()
		if err := run([]string{"--format", format, "--binary", exe, "--version", "1.2.3", "--out", out,
			"--src", "../../packaging/linux", "--readme", "../../README.md"}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for format, file := range map[string]string{
		"deb": "eridian_1.2.3_amd64.deb", "rpm": "eridian-1.2.3-1.x86_64.rpm",
		"tar.gz": "eridian-1.2.3-linux-amd64.tar.gz", "zip": "eridian-1.2.3-windows-amd64.zip",
	} {
		p := filepath.Join(build(format), file)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		again, _ := os.ReadFile(filepath.Join(build(format), file))
		if !bytes.Equal(b, again) {
			t.Errorf("%s: not reproducible", format)
		}
		var got string
		switch format {
		case "deb":
			if _, err := exec.LookPath("dpkg-deb"); err != nil {
				t.Log("dpkg-deb missing; deb content not checked")
				continue
			}
			dir := t.TempDir()
			if out, err := exec.Command("dpkg-deb", "-x", p, dir).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			n, _ := os.ReadFile(filepath.Join(dir, "usr/share/doc/eridian", licenses.FileName))
			got = string(n)
		case "rpm":
			sig, rest := readHeader(t, b[96:], tagHeaderSignatures)
			_, payload := readHeader(t, rest[(8-(96+len(sig.raw))%8)%8:], tagHeaderImmutable)
			gz, err := gzip.NewReader(bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			cpio, _ := io.ReadAll(gz)
			if bytes.Contains(cpio, []byte("./usr/share/doc/eridian/"+licenses.FileName)) && bytes.Contains(cpio, []byte(licenses.Notices)) {
				got = licenses.Notices
			}
		case "tar.gz":
			gz, err := gzip.NewReader(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			for tr := tar.NewReader(gz); ; {
				h, err := tr.Next()
				if err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if h.Name == "eridian-1.2.3-linux-amd64/"+licenses.FileName {
					n, _ := io.ReadAll(tr)
					got = string(n)
				}
			}
		case "zip":
			zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
			if err != nil {
				t.Fatal(err)
			}
			f, err := zr.Open(licenses.FileName)
			if err != nil {
				t.Fatal(err)
			}
			n, _ := io.ReadAll(f)
			got = string(n)
		}
		if got != licenses.Notices {
			t.Errorf("%s: licence notices missing or different (%d bytes)", format, len(got))
		}
	}
}

// TestMSISourceHasNotices: the MSI itself can only be built on Windows.
func TestMSISourceHasNotices(t *testing.T) {
	b, err := os.ReadFile("../../installer/windows/eridian.wxs")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for d := xml.NewDecoder(bytes.NewReader(b)); ; {
		tok, err := d.Token()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if e, ok := tok.(xml.StartElement); ok && e.Name.Local == "File" {
			for _, a := range e.Attr {
				found = found || a.Name.Local == "Name" && a.Value == licenses.FileName
			}
		}
	}
	ps, err := os.ReadFile("../../installer/windows/build-msi.ps1")
	if err != nil {
		t.Fatal(err)
	}
	if !found || !strings.Contains(string(ps), `-d "Notices=$notices"`) {
		t.Error("the MSI source does not install the licence notices")
	}
}

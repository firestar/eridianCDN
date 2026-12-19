package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"fmt"
	"strings"
)

// BuildDeb renders s as a Debian binary package (ar of debian-binary,
// control.tar.gz, data.tar.gz).
func BuildDeb(s *Spec) ([]byte, error) {
	a, err := s.arch()
	if err != nil {
		return nil, err
	}
	files := s.sortedFiles()

	// data.tar.gz: ancestor directories first, then files.
	var data bytes.Buffer
	{
		gz, _ := gzip.NewWriterLevel(&data, gzip.BestCompression)
		tw := tar.NewWriter(gz)
		for _, d := range s.dirsOf() {
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "." + d + "/", Mode: 0o755,
				Uname: "root", Gname: "root", ModTime: s.MTime, Format: tar.FormatGNU}); err != nil {
				return nil, err
			}
		}
		for _, f := range files {
			if f.Dir {
				continue
			}
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "." + f.Path, Mode: int64(f.Mode),
				Size: int64(len(f.Data)), Uname: "root", Gname: "root", ModTime: s.MTime, Format: tar.FormatGNU}); err != nil {
				return nil, err
			}
			if _, err := tw.Write(f.Data); err != nil {
				return nil, err
			}
		}
		if err := tw.Close(); err != nil {
			return nil, err
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
	}

	var sums strings.Builder
	for _, f := range files {
		if !f.Dir {
			fmt.Fprintf(&sums, "%x  %s\n", md5.Sum(f.Data), strings.TrimPrefix(f.Path, "/"))
		}
	}
	desc := strings.ReplaceAll(strings.TrimSpace(s.Description), "\n", "\n ")
	rel := ""
	if len(s.Supersedes) > 0 {
		list := strings.Join(s.Supersedes, ", ")
		rel = "Conflicts: " + list + "\nReplaces: " + list + "\n"
	}
	control := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: %s\nInstalled-Size: %d\n"+
		"Depends: passwd\n%sSection: admin\nPriority: optional\nHomepage: %s\nDescription: %s\n %s\n",
		s.Name, s.debVersion(), a.deb, s.Maintainer, (s.installedSize()+1023)/1024, rel, s.URL, s.Summary, desc)

	var ctl bytes.Buffer
	{
		gz, _ := gzip.NewWriterLevel(&ctl, gzip.BestCompression)
		tw := tar.NewWriter(gz)
		add := func(name string, mode int64, b []byte) error {
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "./" + name, Mode: mode,
				Size: int64(len(b)), Uname: "root", Gname: "root", ModTime: s.MTime, Format: tar.FormatGNU}); err != nil {
				return err
			}
			_, err := tw.Write(b)
			return err
		}
		for _, e := range []struct {
			name string
			mode int64
			b    []byte
		}{
			{"control", 0o644, []byte(control)},
			{"md5sums", 0o644, []byte(sums.String())},
			{"postinst", 0o755, s.PostInst},
			{"prerm", 0o755, s.PreRm},
			{"postrm", 0o755, s.PostRm},
		} {
			if len(e.b) == 0 {
				continue
			}
			if err := add(e.name, e.mode, e.b); err != nil {
				return nil, err
			}
		}
		if err := tw.Close(); err != nil {
			return nil, err
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
	}

	var out bytes.Buffer
	out.WriteString("!<arch>\n")
	for _, m := range []struct {
		name string
		b    []byte
	}{{"debian-binary", []byte("2.0\n")}, {"control.tar.gz", ctl.Bytes()}, {"data.tar.gz", data.Bytes()}} {
		fmt.Fprintf(&out, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", m.name, s.MTime.Unix(), 0, 0, "100644", len(m.b))
		out.Write(m.b)
		if len(m.b)%2 == 1 {
			out.WriteByte('\n')
		}
	}
	return out.Bytes(), nil
}

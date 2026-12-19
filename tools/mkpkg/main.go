package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "mkpkg:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("mkpkg", flag.ContinueOnError)
	binary := fs.String("binary", "", "linux meridian executable for --arch")
	arch := fs.String("arch", "amd64", "amd64 or arm64")
	version := fs.String("version", "0.0.0-dev", "package version")
	src := fs.String("src", "packaging/linux", "directory with the unit, scripts and README")
	out := fs.String("out", "dist", "output directory")
	format := fs.String("format", "both", "deb, rpm or both")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *binary == "" {
		return fmt.Errorf("--binary is required")
	}
	epoch := int64(0)
	if v := os.Getenv("SOURCE_DATE_EPOCH"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("SOURCE_DATE_EPOCH: %w", err)
		}
		epoch = n
	}
	read := func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(*src, p)) }
	exe, err := os.ReadFile(*binary)
	if err != nil {
		return err
	}
	unit, err := read("meridian.service")
	if err != nil {
		return err
	}
	readme, err := read("README.md")
	if err != nil {
		return err
	}
	s := &Spec{
		Name:    "meridian",
		Version: *version,
		GoArch:  *arch,
		Summary: "Self-hosted file replication and CDN",
		Description: "Meridian replicates files across servers and publishes them through a CDN.\n" +
			"One executable runs the controller, agent, lookup and edge roles; the role is\n" +
			"chosen at install time or in /etc/meridian/meridian.json.",
		URL:        "https://meridian.invalid/",
		License:    "Proprietary",
		Maintainer: "Meridian maintainers <maintainers@meridian.invalid>",
		MTime:      time.Unix(epoch, 0).UTC(),
		Files: []Entry{
			{Path: "/usr/bin/meridian", Mode: 0o755, Data: exe},
			{Path: "/usr/lib/systemd/system/meridian.service", Mode: 0o644, Data: unit},
			{Path: "/usr/share/doc/meridian/README.md", Mode: 0o644, Data: readme, Doc: true},
		},
	}
	for _, sc := range []struct {
		dst  *[]byte
		file string
	}{{&s.PostInst, "postinst.sh"}, {&s.PreRm, "prerm.sh"}, {&s.PostRm, "postrm.sh"}} {
		if *sc.dst, err = read(sc.file); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	a, err := s.arch()
	if err != nil {
		return err
	}
	if *format == "deb" || *format == "both" {
		b, err := BuildDeb(s)
		if err != nil {
			return err
		}
		p := filepath.Join(*out, fmt.Sprintf("meridian_%s_%s.deb", *version, a.deb))
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return err
		}
		fmt.Println(p)
	}
	if *format == "rpm" || *format == "both" {
		b, err := BuildRPM(s)
		if err != nil {
			return err
		}
		ver, rel := s.upstreamRelease()
		p := filepath.Join(*out, fmt.Sprintf("meridian-%s-%s.%s.rpm", ver, rel, a.rpm))
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return err
		}
		fmt.Println(p)
	}
	return nil
}

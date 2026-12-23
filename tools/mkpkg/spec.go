// Command mkpkg builds Eridian's Linux .deb and .rpm packages from one file
// manifest using only the Go standard library, so releases need neither
// dpkg-deb, rpmbuild nor a container. Output is reproducible: all timestamps
// come from SOURCE_DATE_EPOCH and ownership is root:root.
package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Entry is one path in a package payload.
type Entry struct {
	Path    string // absolute install path
	Mode    uint32 // permission bits only
	Data    []byte
	Dir     bool
	Doc     bool
	License bool // rpm marks it %license; deb has no such mark
}

// Spec describes a package independent of format.
type Spec struct {
	Name        string
	Version     string // upstream[-revision], e.g. 1.2.3 or 0.0.0-dev
	GoArch      string // amd64 or arm64
	Summary     string
	Description string
	URL         string
	License     string
	Maintainer  string
	Files       []Entry
	PostInst    []byte
	PreRm       []byte
	PostRm      []byte
	// Supersedes names installed packages this one replaces in place: deb
	// Conflicts+Replaces, rpm Obsoletes. Their state is adopted by PostInst.
	Supersedes []string
	MTime      time.Time
}

type archNames struct{ deb, rpm string }

var archs = map[string]archNames{
	"amd64": {"amd64", "x86_64"},
	"arm64": {"arm64", "aarch64"},
}

func (s *Spec) arch() (archNames, error) {
	a, ok := archs[s.GoArch]
	if !ok {
		return a, fmt.Errorf("unsupported architecture %q (want amd64 or arm64)", s.GoArch)
	}
	return a, nil
}

// upstreamRelease splits Version at the first '-'; the release defaults to 1.
func (s *Spec) upstreamRelease() (string, string) {
	if v, r, ok := strings.Cut(s.Version, "-"); ok && r != "" {
		return v, strings.ReplaceAll(r, "-", ".")
	}
	return s.Version, "1"
}

// debVersion maps a semver pre-release (1.2.3-rc.1) to Debian's "~" form
// (1.2.3~rc.1) so dpkg orders it BEFORE the final 1.2.3; with "-" dpkg
// would read rc.1 as a revision and treat rc -> final as a downgrade.
func (s *Spec) debVersion() string {
	if v, pre, ok := strings.Cut(s.Version, "-"); ok && pre != "" {
		return v + "~" + pre
	}
	return s.Version
}

// sortedFiles returns the files ordered by path.
func (s *Spec) sortedFiles() []Entry {
	f := append([]Entry(nil), s.Files...)
	sort.Slice(f, func(i, j int) bool { return f[i].Path < f[j].Path })
	return f
}

// dirsOf returns every ancestor directory of the files, sorted, excluding "/".
func (s *Spec) dirsOf() []string {
	set := map[string]bool{}
	for _, f := range s.Files {
		p := f.Path
		for {
			i := strings.LastIndexByte(p, '/')
			if i <= 0 {
				break
			}
			p = p[:i]
			set[p] = true
		}
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func (s *Spec) installedSize() int64 {
	var n int64
	for _, f := range s.Files {
		n += int64(len(f.Data))
	}
	return n
}

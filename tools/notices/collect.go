package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// releaseTargets are the platforms scripts/build.sh ships.
var releaseTargets = []string{"linux/amd64", "linux/arm64", "windows/amd64"}

// errUnavailable: the sources to read are not on this machine (nothing is
// downloaded). The test then compares versions only.
var errUnavailable = errors.New("not available offline")

const goComponent = "Go standard library and runtime"

// text is one licence or notice text.
type text struct {
	from string // file it was read from, relative to the component
	ids  []string
	body string
	code bool // the source file it was read from declares functions
}

// component is one third-party work in a release.
type component struct {
	name, version, license string
	targets                []string // Go only
	texts                  []text
}

// reviewed copyleft findings. Every other one is an error. notLinked is a
// module that must stay out of the build for the reason to hold; noCode means
// that every file with the notice must be free of functions.
var reviewed = []struct {
	component, from, id, notLinked string
	noCode                         bool
	reason                         string
}{
	{"modernc.org/sqlite", "LICENSE-3RD-PARTY.md", "MPL-2.0", "github.com/hashicorp/golang-lru/v2", false,
		"its list also names golang-lru, which is in the module graph only and not in Eridian"},
	{"modernc.org/sqlite", "LICENSE-3RD-PARTY.md", "GPL", "github.com/hashicorp/golang-lru/v2", false,
		"named inside the MPL-2.0 text above"},
	{"modernc.org/sqlite", "LICENSE-3RD-PARTY.md", "LGPL", "github.com/hashicorp/golang-lru/v2", false,
		"named inside the MPL-2.0 text above"},
	{"modernc.org/sqlite", "LICENSE-3RD-PARTY.md", "AGPL", "github.com/hashicorp/golang-lru/v2", false,
		"named inside the MPL-2.0 text above"},
	{"modernc.org/libc", "source files", "GPL", "", true,
		"comments copied from GCC's C headers with constants and types, no functions; under the GCC Runtime Library Exception"},
	{"modernc.org/libc", "source files", "LGPL", "", true,
		"comments copied from GNU C Library headers with constants and types, no functions"},
	{"modernc.org/sqlite", "source files", "GPL", "", false,
		"comment copied from GCC's stdarg.h, no code; under the GCC Runtime Library Exception"},
}

// skippedFiles are licence-like files about something that is not shipped.
var skippedFiles = map[string]string{
	"modernc.org/memory LICENSE-LOGO":                   "address of the project logo's page; the logo is not in the module's code",
	goComponent + " src/crypto/internal/boring/LICENSE": "BoringSSL is linked only with GOEXPERIMENT=boringcrypto, which scripts/build.sh does not set",
}

var (
	licenceFileRe   = regexp.MustCompile(`(?i)^(.*[-_.])?(licen[sc]e|copying|copyright|notice|patents|unlicense)s?([-_.].*)?$`)
	codeFileRe      = regexp.MustCompile(`(?i)\.(go|s|js|ts|json|py|sh)$`)
	supplementaryRe = regexp.MustCompile(`(?i)(3rd|third)[-_]?party|patents|notice`)
)

// checkText fails for an unknown licence and for copyleft without a review.
func checkText(comp string, t text, linked func(string) bool) error {
	if len(t.ids) == 0 {
		return fmt.Errorf("%s: %s: unknown licence; add its wording to classify.go after reading it", comp, t.from)
	}
	for _, id := range copyleftIn(t.ids) {
		ok := false
		for _, r := range reviewed {
			if r.component == comp && r.from == t.from && r.id == id &&
				(r.notLinked == "" || !linked(r.notLinked)) && !(r.noCode && t.code) {
				ok = true
			}
		}
		if !ok {
			return fmt.Errorf("%s: %s: copyleft licence %s; it must not ship without a review (see reviewed in collect.go)", comp, t.from, id)
		}
	}
	return nil
}

// licenceFiles reads the licence files directly in dir.
func licenceFiles(comp, root, dir string) ([]text, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []text
	for _, e := range ents { // sorted by name
		if e.IsDir() || !licenceFileRe.MatchString(e.Name()) || codeFileRe.MatchString(e.Name()) {
			continue
		}
		rel, err := filepath.Rel(root, filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		rel = filepath.ToSlash(rel)
		if skippedFiles[comp+" "+rel] != "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		body := cleanText(string(b))
		out = append(out, text{from: rel, ids: classify(body), body: body})
	}
	return out, nil
}

func cleanText(s string) string {
	s = strings.ReplaceAll(strings.TrimPrefix(s, "\ufeff"), "\r\n", "\n")
	return strings.Trim(s, "\n")
}

// finish sets the licence of c from its own licence files and checks all texts.
func (c *component) finish(linked func(string) bool) error {
	var ids []string
	for _, t := range c.texts {
		if err := checkText(c.name, t, linked); err != nil {
			return err
		}
		if t.from == "source files" || supplementaryRe.MatchString(t.from) {
			continue
		}
		for _, id := range t.ids {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("%s %s: no licence file", c.name, c.version)
	}
	c.license = strings.Join(ids, " AND ")
	return nil
}

type goPackage struct {
	Dir      string
	Standard bool
	GoFiles  []string
	SFiles   []string
	Module   *struct {
		Path, Version, Dir string
		Main               bool
		Replace            *struct{ Path, Version, Dir string }
	}
}

var toolchainRe = regexp.MustCompile(`(?m)^toolchain (go\S+)$`)

func toolchain(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	m := toolchainRe.FindSubmatch(b)
	if m == nil {
		return "", errors.New("go.mod has no toolchain line")
	}
	return string(m[1]), nil
}

// collectGo lists what the Go linker can put in cmd/eridian for the targets.
func collectGo(root string, targets []string) ([]component, error) {
	tc, err := toolchain(root)
	if err != nil {
		return nil, err
	}
	goCmd := func(target string, args ...string) ([]byte, error) {
		goos, goarch, _ := strings.Cut(target, "/")
		cmd := exec.Command("go", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0", "GOFLAGS=-mod=readonly",
			"GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN="+tc)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go %s (%s): %w: %w: %s", args[0], target, errUnavailable, err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	b, err := goCmd(targets[0], "env", "GOROOT")
	if err != nil {
		return nil, err
	}
	goroot := strings.TrimSpace(string(b))

	type entry struct {
		component
		root  string
		dirs  map[string]bool
		files map[string]bool
	}
	byName := map[string]*entry{}
	for _, target := range targets {
		out, err := goCmd(target, "list", "-deps", "-json=Dir,Standard,GoFiles,SFiles,Module", "./cmd/eridian")
		if err != nil {
			return nil, err
		}
		for dec := json.NewDecoder(bytes.NewReader(out)); ; {
			var p goPackage
			if err := dec.Decode(&p); err == io.EOF {
				break
			} else if err != nil {
				return nil, err
			}
			name, version, dir := goComponent, strings.TrimPrefix(tc, "go"), goroot
			if !p.Standard {
				if p.Module == nil {
					return nil, fmt.Errorf("%s: package without a module", p.Dir)
				}
				if p.Module.Main {
					continue
				}
				name, version, dir = p.Module.Path, p.Module.Version, p.Module.Dir
				if r := p.Module.Replace; r != nil {
					name, version, dir = r.Path, r.Version, r.Dir
				}
			}
			e := byName[name]
			if e == nil {
				e = &entry{component: component{name: name, version: version}, root: dir, dirs: map[string]bool{dir: true}, files: map[string]bool{}}
				byName[name] = e
			}
			if !slices.Contains(e.targets, target) {
				e.targets = append(e.targets, target)
			}
			// A linked package may have its own licence file, also in a parent.
			for d := p.Dir; len(d) > len(dir); d = filepath.Dir(d) {
				e.dirs[d] = true
			}
			for _, f := range slices.Concat(p.GoFiles, p.SFiles) {
				e.files[filepath.Join(p.Dir, f)] = true
			}
		}
	}
	linked := func(m string) bool { return byName[m] != nil }
	var out []component
	for _, e := range byName {
		for _, d := range sortedKeys(e.dirs) {
			ts, err := licenceFiles(e.name, e.root, d)
			if err != nil {
				return nil, err
			}
			e.texts = append(e.texts, ts...)
		}
		seen := map[string]bool{}
		for _, t := range e.texts {
			seen[normalise(t.body)] = true
		}
		for _, f := range sortedKeys(e.files) {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			code := bytes.Contains(b, []byte("\nfunc "))
			for _, body := range sourceNotices(string(b)) {
				if n := normalise(body); !seen[n] {
					seen[n] = true
					ids := classify(body)
					if len(ids) == 0 { // a grant in its own words, such as Sun's
						ids = []string{"notice"}
					}
					e.texts = append(e.texts, text{"source files", ids, body, code})
				}
			}
		}
		if err := e.finish(linked); err != nil {
			return nil, err
		}
		e.texts = mergeCommonTerms(e.texts)
		out = append(out, e.component)
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := out[i].name == goComponent, out[j].name == goComponent; a != b {
			return a
		}
		return out[i].name < out[j].name
	})
	return out, nil
}

// mergeCommonTerms joins source-file notices that differ only in the lines
// before the GNU terms, so that the terms are printed once.
func mergeCommonTerms(in []text) []text {
	var out []text
	heads, at := map[string][]string{}, map[string]int{}
	for _, t := range in {
		i := gnuTermsRe.FindStringIndex(t.body)
		if t.from != "source files" || i == nil {
			out = append(out, t)
			continue
		}
		head, terms := strings.TrimSpace(t.body[:i[0]]), t.body[i[0]:]
		key := normalise(terms)
		if _, ok := at[key]; !ok {
			at[key] = len(out)
			t.body = terms
			out = append(out, t)
		}
		if !slices.Contains(heads[key], head) {
			heads[key] = append(heads[key], head)
		}
	}
	for key, i := range at {
		out[i].body = strings.Join(heads[key], "\n\n") + "\n\n" + out[i].body
	}
	return out
}

var gnuTermsRe = regexp.MustCompile(`(?m)^.*(is free software[;:] you can redistribute)`)

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var (
	importRe  = regexp.MustCompile(`(?m)(?:^\s*import\s*|\bfrom\s*|\bimport\(\s*)["']([^"'\s]+)["']`)
	testSrcRe = regexp.MustCompile(`\.test\.tsx?$`)
)

// npmShipped returns the packages of the console bundle: the lock file's
// non-dev packages. It fails when the console imports anything else.
func npmShipped(web string) ([]component, error) {
	b, err := os.ReadFile(filepath.Join(web, "package-lock.json"))
	if err != nil {
		return nil, err
	}
	var lock struct {
		LockfileVersion int
		Packages        map[string]struct {
			Version string
			Dev     bool
		}
	}
	if err := json.Unmarshal(b, &lock); err != nil {
		return nil, fmt.Errorf("package-lock.json: %w", err)
	}
	if lock.LockfileVersion < 2 {
		return nil, fmt.Errorf("package-lock.json: lockfileVersion %d unsupported", lock.LockfileVersion)
	}
	var out []component
	names := map[string]bool{}
	for key, p := range lock.Packages {
		if key == "" || p.Dev {
			continue
		}
		name := key[strings.LastIndex(key, "node_modules/")+len("node_modules/"):]
		if key != "node_modules/"+name {
			return nil, fmt.Errorf("package-lock.json: nested package %s is not supported", key)
		}
		names[name] = true
		out = append(out, component{name: name, version: p.Version})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	err = filepath.WalkDir(filepath.Join(web, "src"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || testSrcRe.MatchString(p) || !regexp.MustCompile(`\.(tsx?|css)$`).MatchString(p) {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range importRe.FindAllStringSubmatch(string(b), -1) {
			spec := m[1]
			if strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") {
				continue
			}
			parts := strings.SplitN(spec, "/", 3)
			pkg := parts[0]
			if strings.HasPrefix(spec, "@") && len(parts) > 1 {
				pkg += "/" + parts[1]
			}
			if !names[pkg] {
				return fmt.Errorf("%s imports %q, which package-lock.json does not list as a runtime package", p, spec)
			}
		}
		return nil
	})
	return out, err
}

// collectNPM adds the licence texts from an installed node_modules folder.
func collectNPM(web, nodeModules string) ([]component, error) {
	comps, err := npmShipped(web)
	if err != nil {
		return nil, err
	}
	for i := range comps {
		c := &comps[i]
		dir := filepath.Join(nodeModules, filepath.FromSlash(c.name))
		b, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("npm %s: %w: run npm ci in web/ or pass -node-modules", c.name, errUnavailable)
		} else if err != nil {
			return nil, err
		}
		var pj struct{ Version, License string }
		if err := json.Unmarshal(b, &pj); err != nil {
			return nil, fmt.Errorf("npm %s: %w", c.name, err)
		}
		if pj.Version != c.version {
			return nil, fmt.Errorf("npm %s: %s is installed, package-lock.json wants %s: %w", c.name, pj.Version, c.version, errUnavailable)
		}
		if c.texts, err = licenceFiles(c.name, dir, dir); err != nil {
			return nil, err
		}
		if err := c.finish(func(string) bool { return false }); err != nil {
			return nil, fmt.Errorf("npm %w", err)
		}
		if c.license != pj.License {
			return nil, fmt.Errorf("npm %s: package.json says licence %q, its licence file is %s", c.name, pj.License, c.license)
		}
	}
	return comps, nil
}

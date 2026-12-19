package main

import (
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// SPDX 2.3 JSON, the subset Meridian emits.
type spdxDoc struct {
	SPDXVersion       string        `json:"spdxVersion"`
	DataLicense       string        `json:"dataLicense"`
	SPDXID            string        `json:"SPDXID"`
	Name              string        `json:"name"`
	DocumentNamespace string        `json:"documentNamespace"`
	CreationInfo      spdxCreation  `json:"creationInfo"`
	Packages          []spdxPackage `json:"packages"`
	Relationships     []spdxRel     `json:"relationships"`
}

type spdxCreation struct {
	Created  string   `json:"created"`
	Creators []string `json:"creators"`
}

type spdxPackage struct {
	Name             string         `json:"name"`
	SPDXID           string         `json:"SPDXID"`
	VersionInfo      string         `json:"versionInfo,omitempty"`
	PackageFileName  string         `json:"packageFileName,omitempty"`
	DownloadLocation string         `json:"downloadLocation"`
	FilesAnalyzed    bool           `json:"filesAnalyzed"`
	Checksums        []spdxChecksum `json:"checksums,omitempty"`
	LicenseConcluded string         `json:"licenseConcluded"`
	LicenseDeclared  string         `json:"licenseDeclared"`
	CopyrightText    string         `json:"copyrightText"`
	Purpose          string         `json:"primaryPackagePurpose,omitempty"`
	ExternalRefs     []spdxRef      `json:"externalRefs,omitempty"`
	Comment          string         `json:"comment,omitempty"`
}

type spdxChecksum struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"checksumValue"`
}

type spdxRef struct {
	Category string `json:"referenceCategory"`
	Type     string `json:"referenceType"`
	Locator  string `json:"referenceLocator"`
}

type spdxRel struct {
	Element string `json:"spdxElementId"`
	Type    string `json:"relationshipType"`
	Related string `json:"relatedSpdxElement"`
}

var spdxIDUnsafe = regexp.MustCompile(`[^A-Za-z0-9.-]+`)

func spdxID(kind, s string) string {
	return "SPDXRef-" + kind + "-" + strings.Trim(spdxIDUnsafe.ReplaceAllString(s, "-"), "-")
}

func purlRef(p string) []spdxRef {
	return []spdxRef{{Category: "PACKAGE-MANAGER", Type: "purl", Locator: p}}
}

func noAssert(p spdxPackage) spdxPackage {
	p.DownloadLocation = "NOASSERTION"
	p.LicenseConcluded = "NOASSERTION"
	p.LicenseDeclared = "NOASSERTION"
	p.CopyrightText = "NOASSERTION"
	return p
}

func sha256File(path string) (string, int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", 0, err
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:]), int64(len(b)), nil
}

// artifactArch maps an artifact file name to its Go arch ("" if unknown).
func artifactArch(name string) string {
	switch {
	case strings.Contains(name, "amd64"), strings.Contains(name, "x86_64"), strings.Contains(name, "-x64"):
		return "amd64"
	case strings.Contains(name, "arm64"), strings.Contains(name, "aarch64"):
		return "arm64"
	}
	return ""
}

// npmRuntime returns the non-dev packages of an npm v2/v3 lockfile: what the
// embedded console bundle ships. Dev tooling (vite, typescript) is excluded.
func npmRuntime(lockPath string) ([]spdxPackage, error) {
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return nil, err
	}
	var lock struct {
		LockfileVersion int `json:"lockfileVersion"`
		Packages        map[string]struct {
			Version   string `json:"version"`
			Resolved  string `json:"resolved"`
			Integrity string `json:"integrity"`
			License   string `json:"license"`
			Dev       bool   `json:"dev"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(b, &lock); err != nil {
		return nil, fmt.Errorf("%s: %w", lockPath, err)
	}
	if lock.LockfileVersion < 2 {
		return nil, fmt.Errorf("%s: lockfileVersion %d unsupported (need 2 or 3)", lockPath, lock.LockfileVersion)
	}
	var out []spdxPackage
	for key, p := range lock.Packages {
		i := strings.LastIndex(key, "node_modules/")
		if i < 0 || p.Dev {
			continue
		}
		name := key[i+len("node_modules/"):]
		pkg := noAssert(spdxPackage{
			Name:         name,
			SPDXID:       spdxID("npm", name+"-"+p.Version),
			VersionInfo:  p.Version,
			ExternalRefs: purlRef("pkg:npm/" + strings.Replace(name, "@", "%40", 1) + "@" + p.Version),
			Purpose:      "LIBRARY",
		})
		if p.Resolved != "" {
			pkg.DownloadLocation = p.Resolved
		}
		if p.License != "" {
			pkg.LicenseDeclared = p.License
		}
		if alg, sum, ok := strings.Cut(p.Integrity, "-"); ok && alg == "sha512" {
			if raw, err := base64.StdEncoding.DecodeString(sum); err == nil {
				pkg.Checksums = []spdxChecksum{{Algorithm: "SHA512", Value: hex.EncodeToString(raw)}}
			}
		}
		out = append(out, pkg)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SPDXID < out[j].SPDXID })
	return out, nil
}

// buildSBOM describes the release artifacts: each Go binary with the modules
// and toolchain linked into it (read from the binary's embedded build info)
// plus the console's npm runtime packages, and each OS package with the
// binary it carries. Output is deterministic for identical inputs.
func buildSBOM(version, lockPath string, epoch int64, artifacts []string) (*spdxDoc, error) {
	doc := &spdxDoc{
		SPDXVersion: "SPDX-2.3",
		DataLicense: "CC0-1.0",
		SPDXID:      "SPDXRef-DOCUMENT",
		Name:        "meridian-" + version,
		CreationInfo: spdxCreation{
			Created:  time.Unix(epoch, 0).UTC().Format(time.RFC3339),
			Creators: []string{"Tool: meridian-tools-release", "Organization: Meridian maintainers"},
		},
	}
	var npm []spdxPackage
	if lockPath != "" {
		var err error
		if npm, err = npmRuntime(lockPath); err != nil {
			return nil, err
		}
	}
	deps := map[string]spdxPackage{} // SPDXID -> package
	var rels []spdxRel
	binByPlatform := map[string]string{} // "os/arch" -> binary SPDXID
	type osPkg struct{ id, platform string }
	var osPkgs []osPkg
	digest := sha256.New()
	sorted := append([]string(nil), artifacts...)
	sort.Slice(sorted, func(i, j int) bool { return filepath.Base(sorted[i]) < filepath.Base(sorted[j]) })
	for _, path := range sorted {
		name := filepath.Base(path)
		sum, _, err := sha256File(path)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(digest, "%s %s\n", sum, name)
		pkg := noAssert(spdxPackage{
			Name:            name,
			SPDXID:          spdxID("Artifact", name),
			VersionInfo:     version,
			PackageFileName: name,
			Checksums:       []spdxChecksum{{Algorithm: "SHA256", Value: sum}},
		})
		bi, binErr := buildinfo.ReadFile(path)
		switch {
		case binErr == nil:
			pkg.Purpose = "APPLICATION"
			pkg.Comment = "Go " + bi.GoVersion + " executable, module " + bi.Main.Path
			for _, goos := range []string{"linux", "windows"} {
				if strings.Contains(name, "-"+goos+"-") {
					binByPlatform[goos+"/"+artifactArch(name)] = pkg.SPDXID
				}
			}
			std := noAssert(spdxPackage{
				Name: "stdlib", SPDXID: spdxID("go", "stdlib-"+bi.GoVersion), VersionInfo: bi.GoVersion,
				ExternalRefs: purlRef("pkg:golang/stdlib@" + bi.GoVersion), Purpose: "LIBRARY",
				Comment: "Go toolchain standard library and runtime",
			})
			deps[std.SPDXID] = std
			rels = append(rels, spdxRel{pkg.SPDXID, "CONTAINS", std.SPDXID})
			for _, m := range bi.Deps {
				if m.Replace != nil {
					m = m.Replace
				}
				d := noAssert(spdxPackage{
					Name: m.Path, SPDXID: spdxID("go", m.Path+"-"+m.Version), VersionInfo: m.Version,
					ExternalRefs: purlRef("pkg:golang/" + m.Path + "@" + m.Version), Purpose: "LIBRARY",
				})
				d.DownloadLocation = "https://proxy.golang.org/" + strings.ToLower(m.Path) + "/@v/" + m.Version + ".zip"
				if m.Sum != "" {
					d.Comment = "go.sum " + m.Sum
				}
				deps[d.SPDXID] = d
				rels = append(rels, spdxRel{pkg.SPDXID, "CONTAINS", d.SPDXID})
			}
			for _, n := range npm {
				rels = append(rels, spdxRel{pkg.SPDXID, "CONTAINS", n.SPDXID})
			}
		case strings.HasSuffix(name, ".deb"), strings.HasSuffix(name, ".rpm"):
			pkg.Purpose = "INSTALL"
			osPkgs = append(osPkgs, osPkg{pkg.SPDXID, "linux/" + artifactArch(name)})
		case strings.HasSuffix(name, ".msi"):
			pkg.Purpose = "INSTALL"
			osPkgs = append(osPkgs, osPkg{pkg.SPDXID, "windows/" + artifactArch(name)})
		default:
			pkg.Purpose = "FILE"
		}
		doc.Packages = append(doc.Packages, pkg)
		rels = append(rels, spdxRel{"SPDXRef-DOCUMENT", "DESCRIBES", pkg.SPDXID})
	}
	for _, p := range osPkgs {
		if b, ok := binByPlatform[p.platform]; ok {
			rels = append(rels, spdxRel{p.id, "CONTAINS", b})
		}
	}
	ids := make([]string, 0, len(deps))
	for id := range deps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		doc.Packages = append(doc.Packages, deps[id])
	}
	doc.Packages = append(doc.Packages, npm...)
	sort.SliceStable(rels, func(i, j int) bool {
		a, b := rels[i], rels[j]
		if a.Element != b.Element {
			return a.Element < b.Element
		}
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		return a.Related < b.Related
	})
	doc.Relationships = rels
	doc.DocumentNamespace = "https://meridian.invalid/spdx/meridian-" + version + "-" + hex.EncodeToString(digest.Sum(nil))[:16]
	return doc, nil
}

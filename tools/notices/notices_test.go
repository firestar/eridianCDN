package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"eridian/internal/licenses"
)

const repo = "../.."

const howTo = "run: go run ./tools/notices (web/node_modules must be installed)"

// part cuts one PART of the notices out of the file.
func part(t *testing.T, title string) string {
	t.Helper()
	i := strings.Index(licenses.Notices, "\n"+rule+title+"\n"+rule)
	if i < 0 {
		t.Fatalf("%s has no %q; %s", licenses.FileName, title, howTo)
	}
	p := licenses.Notices[i:]
	if j := strings.Index(p, "\n"+rule+npmTitle+"\n"+rule); j > 0 {
		p = p[:j]
	}
	return p
}

var listRe = regexp.MustCompile(`(?m)^(\S.*) (\S+)\n    Licence: `)

// listed returns "name version" of every component in a part.
func listed(p string) []string {
	var out []string
	for _, m := range listRe.FindAllStringSubmatch(p, -1) {
		out = append(out, m[1]+" "+m[2])
	}
	return out
}

// TestUpToDate needs no network and no npm packages: without web/node_modules
// it compares names and versions with package-lock.json instead of the texts.
func TestUpToDate(t *testing.T) {
	if !strings.HasPrefix(licenses.Notices, header()) {
		t.Errorf("header is out of date; %s", howTo)
	}
	goPart := part(t, goTitle)
	comps, err := collectGo(repo, releaseTargets)
	switch {
	case errors.Is(err, errUnavailable):
		t.Logf("comparing versions with go.mod only: %v", err)
		mod, err := os.ReadFile(filepath.Join(repo, "go.mod"))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range listed(goPart) {
			if !strings.HasPrefix(c, goComponent) && !strings.Contains(string(mod), "\t"+c) {
				t.Errorf("%s is not in go.mod; %s", c, howTo)
			}
		}
	case err != nil:
		t.Fatal(err)
	case goPart != renderPart(goTitle, "G", comps):
		t.Errorf("Go part of %s is out of date; %s", licenses.FileName, howTo)
	}

	npmPart := part(t, npmTitle)
	web := filepath.Join(repo, "web")
	shipped, err := npmShipped(web)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, c := range shipped {
		want = append(want, c.name+" "+c.version)
	}
	if got := listed(npmPart); len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("npm part lists %v, package-lock.json has %v; %s", got, want, howTo)
	}
	full, err := collectNPM(web, filepath.Join(web, "node_modules"))
	if errors.Is(err, errUnavailable) {
		t.Logf("npm texts not compared: %v", err)
	} else if err != nil {
		t.Fatal(err)
	} else if npmPart != renderPart(npmTitle, "N", full) {
		t.Errorf("npm part of %s is out of date; %s", licenses.FileName, howTo)
	}
}

func TestClassifyAndCheck(t *testing.T) {
	mit := "Permission is hereby granted, free of charge, to any person obtaining a copy"
	for in, want := range map[string]string{
		mit: "MIT",
		"Apache License\n   Version 2.0, January 2004":                                                "Apache-2.0",
		"Redistribution and use in source and binary forms":                                           "BSD-2-Clause",
		"Redistribution and use in source and\n// binary forms ... to endorse or promote products of": "BSD-3-Clause",
		"GNU GENERAL PUBLIC LICENSE Version 3":                                                        "GPL",
		"the GNU Lesser General Public\n * License":                                                   "LGPL",
		"Mozilla Public License, version 2.0":                                                         "MPL-2.0",
		"All rights reserved.":                                                                        "",
	} {
		if got := strings.Join(classify(in), ","); got != want {
			t.Errorf("classify(%q) = %q, want %q", in, got, want)
		}
	}

	none := func(string) bool { return false }
	check := func(comp, from string, code bool, body string, linked func(string) bool) error {
		return checkText(comp, text{from: from, ids: classify(body), body: body, code: code}, linked)
	}
	if err := check("example.com/x", "LICENSE", false, mit, none); err != nil {
		t.Error(err)
	}
	if err := check("example.com/x", "LICENSE", false, "All rights reserved.", none); err == nil || !strings.Contains(err.Error(), "unknown licence") {
		t.Errorf("unknown licence: %v", err)
	}
	if err := check("example.com/x", "LICENSE", false, "GNU General Public License", none); err == nil || !strings.Contains(err.Error(), "copyleft") {
		t.Errorf("copyleft: %v", err)
	}
	// Reviews hold only under their conditions.
	if err := check("modernc.org/sqlite", "LICENSE-3RD-PARTY.md", false, "Mozilla Public License", none); err != nil {
		t.Error(err)
	}
	if err := check("modernc.org/sqlite", "LICENSE-3RD-PARTY.md", false, "Mozilla Public License", func(string) bool { return true }); err == nil {
		t.Error("golang-lru linked, review still accepted")
	}
	if err := check("modernc.org/libc", "source files", true, "GNU General Public License", none); err == nil {
		t.Error("file with functions, review still accepted")
	}
	c := component{name: "example.com/x"}
	if err := c.finish(none); err == nil || !strings.Contains(err.Error(), "no licence file") {
		t.Errorf("missing licence: %v", err)
	}
}

func TestSourceNotices(t *testing.T) {
	src := "// Copyright 2009 The Go Authors.\n// license that can be found in the LICENSE file.\n\npackage x\n\n" +
		"/*\n * Copyright (c) 1990 Someone\n *\n * Redistribution and use in source and binary forms\n */\nvar a int\n" +
		"// Copyright (C) 1993 Sun\n// Permission to use, copy, modify is freely granted\nfunc f() {}\n"
	got := sourceNotices(src)
	want := []string{"Copyright (c) 1990 Someone\n\nRedistribution and use in source and binary forms",
		"Copyright (C) 1993 Sun\nPermission to use, copy, modify is freely granted"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestNPMFailures(t *testing.T) {
	web := t.TempDir()
	write := func(p, s string) {
		t.Helper()
		p = filepath.Join(web, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	nm := filepath.Join(web, "node_modules")
	write("package-lock.json", `{"lockfileVersion":3,"packages":{"":{},"node_modules/a":{"version":"1.0.0"},"node_modules/tool":{"version":"2.0.0","dev":true}}}`)
	write("src/main.ts", `import x from "a/sub";`)
	if _, err := collectNPM(web, nm); !errors.Is(err, errUnavailable) {
		t.Errorf("not installed: %v", err)
	}
	write("node_modules/a/package.json", `{"version":"1.0.0","license":"MIT"}`)
	if _, err := collectNPM(web, nm); err == nil || !strings.Contains(err.Error(), "no licence file") {
		t.Errorf("no licence file: %v", err)
	}
	write("node_modules/a/LICENSE", "Permission is hereby granted, free of charge, to any person obtaining a copy")
	if c, err := collectNPM(web, nm); err != nil || len(c) != 1 || c[0].license != "MIT" {
		t.Errorf("%+v %v", c, err)
	}
	write("node_modules/a/package.json", `{"version":"1.0.0","license":"ISC"}`)
	if _, err := collectNPM(web, nm); err == nil {
		t.Error("package.json and licence file disagree, accepted")
	}
	write("src/main.ts", `import x from "tool";`)
	if _, err := npmShipped(web); err == nil || !strings.Contains(err.Error(), "tool") {
		t.Errorf("console imports a build tool: %v", err)
	}
}

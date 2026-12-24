package main

import (
	"regexp"
	"slices"
	"strings"
)

// licencePhrases identify a licence by wording that its text always has
// (compared in lower case, comment markers and white space collapsed).
var licencePhrases = []struct{ id, phrase string }{
	{"Apache-2.0", "apache license version 2.0"},
	{"MIT", "permission is hereby granted, free of charge, to any person obtaining"},
	{"ISC", "permission to use, copy, modify, and/or distribute this software for any purpose"},
	{"ISC", "permission to use, copy, modify, and distribute this software for any purpose with or without fee is hereby granted"},
	{"Unlicense", "this is free and unencumbered software released into the public domain"},
	{"CC0-1.0", "cc0 1.0 universal"},
	{"CC-BY-4.0", "creative commons attribution 4.0 international"},
	{"Zlib", "this software is provided 'as-is', without any express or implied warranty"},
	{"LicenseRef-Public-Domain", "dedicated to the public domain"},
	// A copyright notice pointing at a BSD licence file next to it
	// (github.com/miekg/dns COPYRIGHT; the Go authors' file header).
	{"BSD-3-Clause", "governed by a bsd-style license that can be found in the license file"},
	{"LicenseRef-Go-Patent-Grant", "additional ip rights grant (patents)"},
	// Copyleft.
	{"AGPL", "gnu affero general public license"},
	{"LGPL", "gnu lesser general public license"},
	{"LGPL", "gnu library general public license"},
	{"GPL", "gnu general public license"},
	{"MPL-2.0", "mozilla public license"},
	{"EPL", "eclipse public license"},
	{"CDDL", "common development and distribution license"},
	{"EUPL", "european union public licence"},
	{"OSL", "open software license"},
	{"SSPL", "server side public license"},
	{"BUSL", "business source license"},
	{"CC-BY-SA", "attribution-sharealike"},
}

// copyleft lists the ids that need a review before they may ship.
var copyleft = []string{"AGPL", "LGPL", "GPL", "MPL-2.0", "EPL", "CDDL", "EUPL", "OSL", "SSPL", "BUSL", "CC-BY-SA"}

var spaces = regexp.MustCompile(`[\s/*#]+`)

func normalise(text string) string {
	return strings.TrimSpace(spaces.ReplaceAllString(strings.ToLower(text), " "))
}

// classify returns the sorted ids of the licences found in text; none means
// the licence is unknown.
func classify(text string) []string {
	n := normalise(text)
	var ids []string
	add := func(id string) {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, p := range licencePhrases {
		if strings.Contains(n, p.phrase) {
			add(p.id)
		}
	}
	if strings.Contains(n, "redistribution and use in source and binary forms") {
		if strings.Contains(n, "endorse or promote products") {
			add("BSD-3-Clause")
		} else {
			add("BSD-2-Clause")
		}
	}
	slices.Sort(ids)
	return ids
}

func copyleftIn(ids []string) []string {
	var out []string
	for _, id := range ids {
		if slices.Contains(copyleft, id) {
			out = append(out, id)
		}
	}
	return out
}

// grantRe finds a licence grant written in a source file instead of a licence file.
var grantRe = regexp.MustCompile(`permission is hereby granted|permission to use, copy|redistribution and use in source|is free software; you can redistribute|is free software: you can redistribute|may be used freely|mozilla public license|gnu (lesser |library |affero )?general public license`)

// sourceNotices returns the comments of a Go or assembly file that grant a
// licence of their own (code copied from elsewhere, with its notice).
func sourceNotices(src string) []string {
	if !grantRe.MatchString(normaliseQuick(src)) {
		return nil
	}
	var out, group []string
	inBlock := false
	flush := func() {
		if len(group) > 0 {
			text := strings.TrimRight(strings.TrimLeft(strings.Join(group, "\n"), "\n"), " \t\n")
			if grantRe.MatchString(normalise(text)) {
				text = dropAfterNotice(text)
				out = append(out, text)
			}
		}
		group = nil
	}
	for line := range strings.Lines(src) {
		line = strings.TrimRight(line, " \t\r\n")
		t := strings.TrimSpace(line)
		switch {
		case inBlock:
			body, _, end := strings.Cut(line, "*/")
			group = append(group, stripStar(body))
			if end {
				inBlock = false
				flush()
			}
		case strings.HasPrefix(t, "/*"):
			flush()
			body, _, end := strings.Cut(t[2:], "*/")
			group = append(group, stripStar(body))
			if end {
				flush()
			} else {
				inBlock = true
			}
		case strings.HasPrefix(t, "//"):
			group = append(group, strings.TrimRight(strings.TrimPrefix(t[2:], " "), " \t"))
		default:
			flush()
		}
	}
	flush()
	return out
}

var ruleLineRe = regexp.MustCompile(`(?m)^[ \t]*={10,}[ \t]*\n?`)

// dropAfterNotice cuts what follows a notice set between two ==== lines (the
// FreeBSD maths sources go on with a description of the method).
func dropAfterNotice(text string) string {
	m := ruleLineRe.FindAllStringIndex(text, 2)
	if len(m) == 2 && grantRe.MatchString(normalise(text[m[0][1]:m[1][0]])) && !grantRe.MatchString(normalise(text[m[1][1]:])) {
		return strings.TrimRight(text[:m[1][1]], "\n")
	}
	return text
}

// normaliseQuick skips the costly normalisation for files without any of the
// words a grant has (the generated SQLite sources are very large).
func normaliseQuick(src string) string {
	for _, w := range []string{"ermission", "edistribut", "used freely", "Public License", "PUBLIC LICENSE"} {
		if strings.Contains(src, w) {
			return normalise(src)
		}
	}
	return ""
}

func stripStar(line string) string {
	t := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(t, "*") {
		return strings.TrimPrefix(strings.TrimLeft(t, "*"), " ")
	}
	return line
}

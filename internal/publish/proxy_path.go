package publish

import (
	"net/url"
	"slices"
	"strings"

	apiv1 "eridian/api/v1"
)

// Request paths are handled decoded, so every encoding of an ordinary
// character is the same path (and cache entry). Only an encoded slash means
// something else than the character it encodes: "a%2Fb" is one name, "a/b"
// a file in a directory. It is kept in decoded paths as slashMark, a control
// character no accepted request path contains (apiv1.ValidateProxyPath runs
// on the fully decoded path, where an encoded slash still separates
// segments: "a%2F..%2Fb" is refused like "a/../b"). Paths without an encoded
// slash are unchanged, so entries from before the mark existed keep their
// keys; they hold what the plain slash fetched.
const slashMark = "\x01"

// objectPath returns rel, the end of u's decoded path, with its encoded
// slashes marked.
func objectPath(u *url.URL, rel string) string {
	esc := u.EscapedPath()
	if !strings.Contains(esc, "%2F") && !strings.Contains(esc, "%2f") {
		return rel
	}
	segs := strings.Split(esc, "/")
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil {
			return rel
		}
		segs[i] = strings.ReplaceAll(d, "/", slashMark)
	}
	// Same length as the decoded path: the mark is one byte, like "/".
	full := strings.Join(segs, "/")
	return full[len(full)-len(rel):]
}

// unmarked is the plain decoded path.
func unmarked(p string) string { return strings.ReplaceAll(p, slashMark, "/") }

// encodePath percent-encodes p for the wire, encoded slashes included.
func encodePath(p string) string {
	return strings.ReplaceAll(uriEncode(p, true), uriEncode(slashMark, true), "%2F")
}

// purgeForms lists the decoded request paths that share the entry filled by
// reqPath: a directory and its index document are one entry.
func purgeForms(svc *apiv1.NodeService, reqPath string) []string {
	reqPath = unmarked(reqPath)
	forms := []string{reqPath}
	if svc.IndexDocument == "" {
		return forms
	}
	if strings.HasSuffix(reqPath, "/") {
		return append(forms, reqPath+svc.IndexDocument)
	}
	if dir, ok := strings.CutSuffix(reqPath, svc.IndexDocument); ok && strings.HasSuffix(dir, "/") {
		forms = append(forms, dir)
	}
	return forms
}

// purgeMatches reports whether pu purges one of the decoded paths forms.
// Purge paths may be given decoded or percent-encoded as in a URL; for
// purges an encoded slash equals a plain one, so both entries go.
func purgeMatches(pu *apiv1.NodePurge, forms []string) bool {
	if slices.ContainsFunc(forms, pu.Matches) {
		return true
	}
	match := func(purges []string, f func(path, purge string) bool) bool {
		return slices.ContainsFunc(purges, func(x string) bool {
			if !strings.Contains(x, "%") {
				return false
			}
			dec, err := url.PathUnescape(x)
			return err == nil && slices.ContainsFunc(forms, func(p string) bool { return f(p, dec) })
		})
	}
	return match(pu.Paths, func(p, x string) bool { return p == x }) || match(pu.Prefixes, strings.HasPrefix)
}

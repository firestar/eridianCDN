package inventory

import (
	"path"
	"path/filepath"
	"strings"
	"unicode"

	apiv1 "meridian/api/v1"
)

// Issue reasons recorded for paths that exist on disk but are not part of
// the inventory. They are reported, never silently dropped.
const (
	IssueUnportableName = "unportable_name" // fails apiv1.ValidatePath (e.g. "a:b", "con.txt", trailing dot)
	IssueCaseCollision  = "case_collision"  // differs only by case from a sibling that won
	IssueSymlinkEscapes = "symlink_escapes" // symlink target leaves the share or is absolute elsewhere
	IssueUnsupported    = "unsupported_type"
	IssueUnreadable     = "unreadable"
)

// joinRel joins a canonical parent path and a child name. parent "" is the
// share root.
func joinRel(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

// parentOf returns the canonical parent of p ("" for top-level entries).
func parentOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// osPath converts a canonical share path into an OS path under root.
func osPath(root, rel string) string {
	if rel == "" {
		return root
	}
	return filepath.Join(root, filepath.FromSlash(rel))
}

// foldKey maps s to a key equal for every string that strings.EqualFold
// treats as equal: each rune becomes the smallest member of its Unicode
// simple-folding orbit. Siblings with equal keys collide on case-insensitive
// filesystems (Windows NTFS defaults), so only one may be inventoried.
func foldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		min := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < min {
				min = f
			}
		}
		b.WriteRune(min)
	}
	return b.String()
}

// symlinkTarget converts a raw link target into a canonical share-relative
// path. link is the canonical path of the symlink itself; root is the
// share's absolute OS root. ok is false when the target escapes the share or
// is not a portable path.
func symlinkTarget(root, link, raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	var rel string
	if filepath.IsAbs(raw) || filepath.VolumeName(raw) != "" {
		r, err := filepath.Rel(root, filepath.Clean(raw))
		if err != nil {
			return "", false
		}
		rel = filepath.ToSlash(r)
	} else {
		// Windows targets use '\'; Linux targets may legitimately contain
		// a backslash in a name, which ValidatePath rejects below anyway.
		rel = path.Join(parentOf(link), filepath.ToSlash(raw))
	}
	rel = path.Clean(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", false
	}
	if apiv1.ValidatePath(rel) != nil {
		return "", false
	}
	return rel, true
}

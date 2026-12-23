package publish

import (
	"os"
	"strings"
)

// Names of directory entries. On Windows a file opens by other names than
// the one it has: in any letter case, and by its short (8.3) name, so
// "PRIVAT~1/x" is "private folder/x". Guarded prefixes, the prefixes of
// services and share exclusions know only the real name.

// entryName gives the real name of the last element of rel, which exists
// inside root. nil: a file opens only by its own name. realname_windows.go
// sets it.
var entryName func(root *os.Root, rel string) (string, error)

// realNames is plainPath that also refuses a component whose entry has
// another name than the one asked for, letter case aside. It returns rel in
// the entries' own spelling, which is what exclusions must be checked with.
func realNames(root *os.Root, rel string) (string, bool) {
	if !plainPath(root, rel) {
		return "", false
	}
	if entryName == nil {
		return rel, true
	}
	segs := strings.Split(rel, "/")
	names := make([]string, len(segs))
	for i, s := range segs {
		name, err := entryName(root, strings.Join(segs[:i+1], "/"))
		if err != nil || foldPath(name) != foldPath(s) {
			return "", false
		}
		names[i] = name
	}
	return strings.Join(names, "/"), true
}

// extendedPath is a cleaned absolute Windows path in the form that has no
// length limit and is taken literally, dots and spaces at the end included.
func extendedPath(p string) string {
	switch {
	case strings.HasPrefix(p, `\\?\`):
		return p
	case strings.HasPrefix(p, `\\`):
		return `\\?\UNC\` + p[2:]
	}
	return `\\?\` + p
}

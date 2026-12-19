package inventory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

// PartialPrefix marks in-progress files written by Eridian itself (the
// transfer package writes "<PartialPrefix><name>" then renames into place).
// Such names are never inventoried and never reported as issues; see
// IsInternalName for the names that are hidden from inventory and from
// published content.
const PartialPrefix = ".eridian-partial-"

// internalPrefix starts every internal entry name, compared
// case-insensitively.
const internalPrefix = ".eridian"

// IsInternalName reports whether a path segment belongs to Eridian's own
// state (partial transfers, staging, retained versions, markers) and must
// never be inventoried, replicated or served.
func IsInternalName(seg string) bool {
	return strings.HasPrefix(strings.ToLower(seg), internalPrefix)
}

// isPartialName reports in-progress transfer names.
func isPartialName(name string) bool {
	return strings.HasPrefix(name, PartialPrefix)
}

// Defaults for Options.
const (
	DefaultSettle    = 2 * time.Second
	DefaultBatchSize = 1000
)

// Options tune a Scanner.
type Options struct {
	// Settle defers new or changed files whose mtime is younger than this,
	// so files still being written are not hashed mid-write.
	Settle time.Duration
	// BatchSize is the number of changes committed per generation. It
	// bounds memory and transaction size on very large trees.
	BatchSize int
	// Now overrides the clock (tests).
	Now func() time.Time
	// OnDir is called with each directory listed (OS path, canonical path),
	// e.g. to register a change watch.
	OnDir func(osDir, rel string)
	// Exclude reports share-relative paths that are never indexed (share
	// exclusions, card 09). Excluded directories are not descended into;
	// already-indexed excluded paths are tombstoned. dir is the entry's own
	// type (a symlink is not a directory).
	Exclude func(rel string, dir bool) bool
}

// Stats summarizes one scan.
type Stats struct {
	Dirs       int
	Files      int
	Hashed     int      // files read and hashed
	Reused     int      // hashes reused from a renamed/moved file
	Changes    int      // puts and tombstone ops committed
	Issues     int      // excluded paths found
	Pending    []string // directories holding unsettled files; rescan after Settle
	Generation uint64   // generation after the scan
}

// Scanner reconciles one share root with the index.
type Scanner struct {
	ix      *Index
	shareID string
	root    string // absolute, symlinks resolved
	opt     Options
}

// NewScanner returns a scanner for root. root must be an absolute path; a
// symlinked root is resolved once here.
func NewScanner(ix *Index, shareID, root string, opt Options) (*Scanner, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("inventory: root %q must be absolute", root)
	}
	if opt.Settle <= 0 {
		opt.Settle = DefaultSettle
	}
	if opt.BatchSize <= 0 {
		opt.BatchSize = DefaultBatchSize
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	s := &Scanner{ix: ix, shareID: shareID, root: filepath.Clean(root), opt: opt}
	if r, err := filepath.EvalSymlinks(s.root); err == nil {
		s.root = r
	}
	return s, nil
}

// Root returns the resolved root directory.
func (s *Scanner) Root() string { return s.root }

func (s *Scanner) checkRoot() error {
	fi, err := os.Stat(s.root)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeUnavailable, err, "share root unavailable")
	}
	if !fi.IsDir() {
		return apiv1.Errorf(apiv1.CodeUnavailable, "share root %s is not a directory", s.root)
	}
	return nil
}

// Scan reconciles the whole tree. An unavailable root fails the scan
// without touching the index, so an unmounted volume never turns into mass
// deletions.
func (s *Scanner) Scan(ctx context.Context) (Stats, error) {
	if err := s.checkRoot(); err != nil {
		return Stats{}, err
	}
	st, err := s.walk(ctx, []string{""}, true)
	if err != nil {
		return st, err
	}
	if err := s.ix.MarkComplete(ctx, s.shareID); err != nil {
		return st, err
	}
	sh, err := s.ix.Share(ctx, s.shareID)
	st.Generation = sh.Generation
	return st, err
}

// ScanDirs rescans the given canonical directories without descending
// into already-indexed subdirectories; new subdirectories are walked in
// full. A hint for a path that is no longer an indexed directory climbs to
// the nearest one.
func (s *Scanner) ScanDirs(ctx context.Context, dirs []string) (Stats, error) {
	if err := s.checkRoot(); err != nil {
		return Stats{}, err
	}
	var starts []string
	for _, d := range dirs {
		r, err := s.resolveHint(ctx, d)
		if err != nil {
			return Stats{}, err
		}
		if !slices.Contains(starts, r) {
			starts = append(starts, r)
		}
	}
	st, err := s.walk(ctx, starts, false)
	if err != nil {
		return st, err
	}
	sh, err := s.ix.Share(ctx, s.shareID)
	st.Generation = sh.Generation
	return st, err
}

func (s *Scanner) resolveHint(ctx context.Context, d string) (string, error) {
	for d != "" {
		if apiv1.ValidatePath(d) == nil {
			r, ok, err := s.ix.Get(ctx, s.shareID, d)
			if err != nil {
				return "", err
			}
			if ok && !r.Deleted && r.Kind == apiv1.KindDir {
				if fi, err := os.Lstat(osPath(s.root, d)); err == nil && fi.IsDir() {
					return d, nil
				}
			}
		}
		d = parentOf(d)
	}
	return "", nil
}

func (s *Scanner) walk(ctx context.Context, starts []string, full bool) (Stats, error) {
	var st Stats
	var b Batch
	pend := map[string]bool{}
	stack := slices.Clone(starts)
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		d := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		sub, err := s.scanDir(ctx, d, full, &b, &st, pend)
		if err != nil {
			return st, err
		}
		stack = append(stack, sub...)
		if b.Len() >= s.opt.BatchSize {
			if _, err := s.ix.Commit(ctx, s.shareID, &b); err != nil {
				return st, err
			}
		}
	}
	if _, err := s.ix.Commit(ctx, s.shareID, &b); err != nil {
		return st, err
	}
	for d := range pend {
		st.Pending = append(st.Pending, d)
	}
	slices.Sort(st.Pending)
	return st, nil
}

// scanDir reconciles one directory's direct children and returns the
// subdirectories to walk next.
func (s *Scanner) scanDir(ctx context.Context, d string, full bool, b *Batch, st *Stats, pend map[string]bool) ([]string, error) {
	dirOS := osPath(s.root, d)
	// Watch before listing so entries created in between still raise events.
	if s.opt.OnDir != nil {
		s.opt.OnDir(dirOS, d)
	}
	ents, err := os.ReadDir(dirOS)
	if err != nil {
		switch {
		case d == "":
			return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "share root unreadable")
		case errors.Is(err, fs.ErrNotExist):
			b.tomb(d) // vanished after its parent was listed
			st.Changes++
		default:
			// Unreadable: keep what is indexed below it, report it.
			b.addIssue(parentOf(d), Issue{Path: d, Reason: IssueUnreadable, Detail: errText(err)})
			st.Issues++
		}
		return nil, nil
	}
	st.Dirs++
	existing, err := s.ix.Children(ctx, s.shareID, d)
	if err != nil {
		return nil, err
	}

	var issues []Issue
	valid := ents[:0]
	groups := map[string][]string{}
	for _, de := range ents {
		name := de.Name()
		if isPartialName(name) {
			continue
		}
		rel := joinRel(d, name)
		if err := apiv1.ValidatePath(rel); err != nil {
			issues = append(issues, Issue{Path: rel, Reason: IssueUnportableName, Detail: errText(err)})
			continue
		}
		if s.opt.Exclude != nil && s.opt.Exclude(rel, de.IsDir()) {
			continue
		}
		valid = append(valid, de)
		k := foldKey(name)
		groups[k] = append(groups[k], name)
	}
	losers := map[string]string{} // loser name -> winner name
	for _, names := range groups {
		if len(names) < 2 {
			continue
		}
		winner := names[0] // ReadDir sorts by name: smallest wins...
		for _, n := range names {
			if _, ok := existing[n]; ok { // ...unless one is already indexed (no flapping)
				winner = n
				break
			}
		}
		for _, n := range names {
			if n != winner {
				losers[n] = winner
			}
		}
	}

	seen := make(map[string]bool, len(valid))
	var subdirs []string
	for _, de := range valid {
		if b.Len() >= s.opt.BatchSize { // huge directories commit in slices too
			if _, err := s.ix.Commit(ctx, s.shareID, b); err != nil {
				return nil, err
			}
		}
		name := de.Name()
		rel := joinRel(d, name)
		if w, lost := losers[name]; lost {
			issues = append(issues, Issue{Path: rel, Reason: IssueCaseCollision, Detail: "differs only by case from " + joinRel(d, w)})
			continue
		}
		fi, err := de.Info()
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				issues = append(issues, Issue{Path: rel, Reason: IssueUnreadable, Detail: errText(err)})
				seen[name] = true
			}
			continue
		}
		old, had := existing[name]
		mode, mt := uint32(fi.Mode().Perm()), fi.ModTime().UnixNano()
		if had && old.Kind == apiv1.KindDir && !fi.IsDir() {
			b.tombKids(rel)
		}
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			p := osPath(s.root, rel)
			raw, err := os.Readlink(p)
			if err != nil {
				issues = append(issues, Issue{Path: rel, Reason: IssueUnreadable, Detail: errText(err)})
				seen[name] = true
				continue
			}
			tgt, ok := symlinkTarget(s.root, rel, raw)
			if !ok {
				issues = append(issues, Issue{Path: rel, Reason: IssueSymlinkEscapes, Detail: raw})
				continue
			}
			seen[name] = true
			if !had || old.Kind != apiv1.KindSymlink || old.Target != tgt || old.Mode != mode || old.MtimeNs != mt {
				b.put(Row{Path: rel, Kind: apiv1.KindSymlink, Mode: mode, MtimeNs: mt, Target: tgt})
				st.Changes++
			}
		case fi.IsDir():
			seen[name] = true
			// A different directory swapped in under the same name (rename
			// over a removed one) raises an event only in this parent, so
			// its identity decides whether a hinted rescan must descend.
			dev, ino, _ := statExtra(fi)
			swapped := had && old.Kind == apiv1.KindDir && ino != 0 && (old.Ino != ino || old.Dev != dev)
			row := Row{Path: rel, Kind: apiv1.KindDir, Mode: mode, MtimeNs: mt, Dev: dev, Ino: ino}
			if !had || old.Kind != apiv1.KindDir || old.Mode != mode || old.MtimeNs != mt {
				b.put(row)
				st.Changes++
			} else if swapped {
				b.refresh(row)
			}
			if full || !had || old.Kind != apiv1.KindDir || swapped {
				subdirs = append(subdirs, rel)
			}
		case fi.Mode().IsRegular():
			st.Files++
			keep, is, err := s.file(ctx, d, rel, fi, old, had, b, st, pend)
			if err != nil {
				return nil, err
			}
			if is != nil {
				issues = append(issues, *is)
			}
			seen[name] = keep
		default:
			issues = append(issues, Issue{Path: rel, Reason: IssueUnsupported, Detail: fi.Mode().Type().String()})
		}
	}
	for name, old := range existing {
		if !seen[name] {
			b.tomb(old.Path)
			st.Changes++
		}
	}
	st.Issues += len(issues)
	if len(issues) > 0 {
		b.setIssues(d, issues)
	} else if has, err := s.ix.hasIssues(ctx, s.shareID, d); err != nil {
		return nil, err
	} else if has {
		b.setIssues(d, nil)
	}
	return subdirs, nil
}

// file reconciles one regular file. keep reports whether the path stays in
// the index (false: treat as gone).
func (s *Scanner) file(ctx context.Context, dir, rel string, fi fs.FileInfo, old Row, had bool, b *Batch, st *Stats, pend map[string]bool) (keep bool, is *Issue, err error) {
	mode, mt, size := uint32(fi.Mode().Perm()), fi.ModTime().UnixNano(), fi.Size()
	dev, ino, ct := statExtra(fi)
	if had && old.Kind == apiv1.KindFile && old.Size == size && old.MtimeNs == mt &&
		(ct == 0 || old.CtimeNs == ct) && (ino == 0 || old.Ino == ino) {
		if old.Mode != mode {
			old.Mode = mode
			b.put(old)
			st.Changes++
		}
		return true, nil, nil
	}
	if age := s.opt.Now().Sub(fi.ModTime()); age >= 0 && age < s.opt.Settle {
		pend[dir] = true // still being written; keep the previous version meanwhile
		return had, nil, nil
	}
	p := osPath(s.root, rel)
	if ino == 0 {
		dev, ino = identify(p, fi)
	}
	hash, ok := s.ix.hashByIdentity(ctx, s.shareID, rel, dev, ino, size, mt)
	if ok {
		st.Reused++
	} else {
		hash, err = hashFile(ctx, p, fi)
		switch {
		case err == nil:
			st.Hashed++
		case errors.Is(err, errUnstable):
			pend[dir] = true
			return had, nil, nil
		case errors.Is(err, fs.ErrNotExist):
			return false, nil, nil
		case errors.Is(err, fs.ErrPermission):
			return had, &Issue{Path: rel, Reason: IssueUnreadable, Detail: errText(err)}, nil
		default:
			return had, nil, err
		}
	}
	row := Row{Path: rel, Kind: apiv1.KindFile, Size: size, Mode: mode, MtimeNs: mt, CtimeNs: ct, Dev: dev, Ino: ino, Hash: hash}
	if had && old.Kind == apiv1.KindFile && old.Hash == hash && old.Size == size && old.MtimeNs == mt && old.Mode == mode {
		b.refresh(row) // only node-local identity/ctime moved
	} else {
		b.put(row)
		st.Changes++
	}
	return true, nil, nil
}

// errText strips the OS path prefix from err so issue details stay
// share-relative and do not leak the node's directory layout.
func errText(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Op + ": " + pe.Err.Error()
	}
	return err.Error()
}

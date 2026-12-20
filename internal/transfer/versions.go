package transfer

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	apiv1 "eridian/api/v1"
	"eridian/internal/inventory"
)

// Version choice (card 24). Every member keeps a version vector per path
// (inventory.Row.Version); peers' vectors arrive with their inventories.
// Order is decided by the vectors alone, so clock skew and members that
// rejoin after being offline cannot replace content they have not seen:
//
//   - a peer version whose vector descends from the local one replaces
//     it (the replaced file is retained per the share's retention policy);
//     a peer deletion that descends from the local version deletes it;
//   - a local version that descends from (or equals) every peer version
//     stays;
//   - concurrent versions with the same content merge their vectors;
//   - concurrent versions with different content are a conflict. Every
//     member picks the same winner (content beats a deletion, then the
//     later mtime, then the larger hash); a member holding a losing
//     version keeps it as a conflict copy next to the path before taking
//     the winner, so no edit is lost. Copies have deterministic names, so
//     members holding the same loser create the same copy.
//
// Receive-only members mirror: they take the winner of the peer versions
// not already included in the local one, whatever the local content.

// decision kinds.
type actKind int

const (
	actNone   actKind = iota
	actMerge          // same content: record the merged vector only
	actFetch          // download want (file) and adopt its vector
	actMkdir          // create the folder and adopt its vector
	actDelete         // apply a peer deletion (retaining the file)
)

type decision struct {
	act  actKind
	want version // the version to take (fetch, mkdir, delete); for a merge the first same-content peer version
	// vec is the vector to adopt (local key form, see inventory.SelfKey).
	vec apiv1.VersionVector
	// conflict: the live local version loses to want; keep it as a copy
	// first.
	conflict bool
	// rule and winnerBy explain the decision (PG3).
	rule     apiv1.VersionRule
	winnerBy apiv1.WinnerBy
}

// localVersion is what the index holds at the path.
type localVersion struct {
	has     bool
	deleted bool
	kind    apiv1.EntryKind
	hash    string
	mtimeNs int64
	vec     apiv1.VersionVector
}

func localOf(row inventory.Row, has bool) localVersion {
	if !has {
		return localVersion{vec: apiv1.VersionVector{}}
	}
	return localVersion{has: true, deleted: row.Deleted, kind: row.Kind, hash: row.Hash, mtimeNs: row.MtimeNs, vec: row.Version}
}

// sameContent reports whether two versions hold the same thing (both
// deleted, the same folder, or files with the same hash).
func sameContent(aDel bool, aKind apiv1.EntryKind, aHash string, bDel bool, bKind apiv1.EntryKind, bHash string) bool {
	if aDel || bDel {
		return aDel == bDel
	}
	return aKind == bKind && (aKind != apiv1.KindFile || aHash == bHash)
}

func (v version) same(l localVersion) bool {
	return l.has && sameContent(v.deleted, v.kind, v.hash, l.deleted, l.kind, l.hash)
}

// beats orders conflicting versions identically on every member: content
// beats a deletion, then the later mtime, then the larger kind+hash.
func beats(aDel bool, aMtime int64, aKey string, bDel bool, bMtime int64, bKey string) bool {
	if aDel != bDel {
		return !aDel
	}
	if aMtime != bMtime {
		return aMtime > bMtime
	}
	return aKey > bKey
}

// tieBreak names the step of beats that orders two concurrent versions.
func tieBreak(aDel bool, aMtime int64, bDel bool, bMtime int64) apiv1.WinnerBy {
	switch {
	case aDel != bDel:
		return apiv1.WinnerContent
	case aMtime != bMtime:
		return apiv1.WinnerMtime
	}
	return apiv1.WinnerHash
}

func (v version) beats(o version) bool {
	return beats(v.deleted, v.mtimeNs, string(v.kind)+v.hash, o.deleted, o.mtimeNs, string(o.kind)+o.hash)
}

func (l localVersion) beats(o version) bool {
	return beats(l.deleted, l.mtimeNs, string(l.kind)+l.hash, o.deleted, o.mtimeNs, string(o.kind)+o.hash)
}

// frontier drops peer versions another peer version descends from, and
// duplicates (equal vector and content), keeping the first of each.
func frontier(vs []version) []version {
	var out []version
	for i, v := range vs {
		dominated := false
		for j, o := range vs {
			if i == j {
				continue
			}
			switch v.vec.Compare(o.vec) {
			case apiv1.VersionBefore:
				dominated = true
			case apiv1.VersionEqual:
				if j < i && sameContent(v.deleted, v.kind, v.hash, o.deleted, o.kind, o.hash) {
					dominated = true
				}
			}
			if dominated {
				break
			}
		}
		if !dominated {
			out = append(out, v)
		}
	}
	return out
}

// decide chooses what to do at one path given the local version and the
// peers' versions (vectors in local key form).
func decide(l localVersion, peers []version, receiveOnly bool) decision {
	ownEdit := l.vec[inventory.SelfKey] > 0
	if receiveOnly {
		// Local edits of a receive-only member are never sent, so they do
		// not count: only what it took from peers does.
		l.vec = l.vec.Merge(nil)
		delete(l.vec, inventory.SelfKey)
	}
	var merged apiv1.VersionVector // same-content concurrent histories
	var mergedFrom version
	var newer, concurrent []version
	for _, v := range frontier(peers) {
		ord := l.vec.Compare(v.vec)
		same := v.same(l)
		if ord == apiv1.VersionEqual && v.deleted && l.has && !l.deleted && (!receiveOnly || !ownEdit) {
			// A tombstone with the very history of the content held here
			// is a surplus copy placement evicted on that peer (card 12),
			// not a deletion; receive-only members must not mirror it
			// (unless the local content is their own edit to revert).
			continue
		}
		switch {
		case ord == apiv1.VersionAfter, ord == apiv1.VersionEqual && same:
			continue // the local version includes it
		case same:
			// Same content, other history (two members made the same
			// change, or a copy arrived out of band): merge.
			if merged == nil {
				mergedFrom = v
			}
			merged = merged.Merge(v.vec)
		case ord == apiv1.VersionBefore:
			newer = append(newer, v)
		default: // concurrent, or equal vectors with different content
			concurrent = append(concurrent, v)
		}
	}
	if receiveOnly {
		newer, concurrent = append(newer, concurrent...), nil
	}
	cands := append(newer, concurrent...)
	mergeOnly := func() decision {
		return decision{act: actMerge, want: mergedFrom, vec: l.vec.Merge(merged), rule: apiv1.RuleMerged}
	}
	if len(cands) == 0 {
		if merged != nil && l.has {
			return mergeOnly()
		}
		return decision{}
	}
	best := cands[0]
	for _, v := range cands[1:] {
		if v.beats(best) {
			best = v
		}
	}
	d := decision{want: best, vec: best.vec, rule: apiv1.RuleFollows}
	for _, v := range cands {
		// Other candidates with best's content (two members made the same
		// change, then merged without a new generation): taking the
		// content takes their histories too, so a member that was behind
		// both (a receive-only replica) ends on the merged vector the
		// others hold, not on best's alone (PG3 follow-up).
		if sameContent(v.deleted, v.kind, v.hash, best.deleted, best.kind, best.hash) {
			d.vec = d.vec.Merge(v.vec)
		}
	}
	if len(concurrent) > 0 {
		// The local version conflicts with at least one peer version.
		liveLocal := l.has && !l.deleted
		if liveLocal && l.beats(best) {
			// The local version wins: keep it (and its history) here;
			// the members holding the losers keep them as copies.
			if merged != nil {
				return mergeOnly()
			}
			return decision{}
		}
		d.conflict = liveLocal && l.kind == apiv1.KindFile && best.kind == apiv1.KindFile && !best.deleted
	}
	if l.has && l.vec.Compare(best.vec) != apiv1.VersionBefore {
		// best does not descend from the local version.
		switch {
		case receiveOnly:
			d.rule = apiv1.RuleMirror // taken whatever the tie-break
		case l.deleted && !best.deleted:
			d.rule = apiv1.RuleEditBeatsDelete
		default:
			d.rule = apiv1.RuleConflict
		}
		if !receiveOnly {
			d.winnerBy = tieBreak(best.deleted, best.mtimeNs, l.deleted, l.mtimeNs)
		}
	}
	switch {
	case best.deleted:
		if !l.has || l.deleted {
			if l.has {
				return decision{act: actMerge, want: best, vec: l.vec.Merge(d.vec), rule: apiv1.RuleMerged}
			}
			return decision{}
		}
		d.act = actDelete
	case best.kind == apiv1.KindDir:
		d.act = actMkdir
	default:
		d.act = actFetch
	}
	return d
}

// record turns d, taken against local version l, into the decision
// members report (wire vectors).
func (d decision) record(l localVersion, self string, at time.Time) *apiv1.VersionDecision {
	out := &apiv1.VersionDecision{Rule: d.rule, WinnerBy: d.winnerBy, Peer: inventory.ToWire(d.want.vec, self), PeerNodeID: d.want.node,
		PeerDeleted: d.want.deleted, Result: inventory.ToWire(d.vec, self), At: at.UTC()}
	if l.has {
		out.Local, out.LocalDeleted = inventory.ToWire(l.vec, self), l.deleted
		if !l.deleted && l.mtimeNs != 0 {
			t := time.Unix(0, l.mtimeNs).UTC()
			out.LocalModTime = &t
		}
	}
	if !d.want.deleted && d.want.mtimeNs != 0 {
		t := time.Unix(0, d.want.mtimeNs).UTC()
		out.PeerModTime = &t
	}
	return out
}

// restoredDecision is the decision behind retaining row because an
// operator restore or resolution replaces it (a new local edit).
func restoredDecision(row inventory.Row, self string, at time.Time) *apiv1.VersionDecision {
	d := &apiv1.VersionDecision{Rule: apiv1.RuleRestored, Local: inventory.ToWire(row.Version, self), At: at.UTC()}
	if row.MtimeNs != 0 {
		t := time.Unix(0, row.MtimeNs).UTC()
		d.LocalModTime = &t
	}
	return d
}

// selfID is this node's ID ("" before it has credentials).
func (r *Replicator) selfID() string {
	if r.Creds == nil {
		return ""
	}
	_, _, id, _ := r.Creds.PeerCredentials()
	return id
}

// conflictName is the deterministic name of the conflict copy of a file
// version: "<stem>.conflict-<UTC mtime>-<hash prefix><ext>" next to it.
func conflictName(p string, mtimeNs int64, hash string) string {
	dir, base := path.Split(p)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" { // ".bashrc"
		stem, ext = base, ""
	}
	hx := strings.TrimPrefix(hash, "sha256:")
	if len(hx) > 8 {
		hx = hx[:8]
	}
	tag := ".conflict-" + time.Unix(0, mtimeNs).UTC().Format("20060102-150405") + "-" + hx
	// Keep the segment within 255 bytes (and valid UTF-8).
	for len(stem)+len(tag)+len(ext) > 255 && len(stem) > 1 {
		_, n := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-n]
	}
	if len(stem)+len(tag)+len(ext) > 255 {
		ext = ""
	}
	return dir + stem + tag + ext
}

// isConflictCopy reports whether p is named like a conflict copy.
func isConflictCopy(p string) bool {
	return strings.Contains(path.Base(p), ".conflict-")
}

// conflictID is the node-local ID of a conflict (stable per path and
// losing version, so re-detecting it is idempotent).
func conflictID(p, hash string) string {
	sum := sha256.Sum256([]byte(p + "\x00" + hash))
	return hex.EncodeToString(sum[:8])
}

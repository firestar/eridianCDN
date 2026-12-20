package v1

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// EntryKind is the filesystem object type of an inventory entry.
type EntryKind string

const (
	KindFile    EntryKind = "file"
	KindDir     EntryKind = "dir"
	KindSymlink EntryKind = "symlink"
)

// Inventory is a node's view of one share root. A full inventory lists every
// live entry; a delta lists only entries changed since BaseGeneration,
// including tombstones for deletions.
//
// Generations are per (node, share) and strictly increase. A receiver applies
// a delta only if BaseGeneration equals the generation it already holds;
// otherwise it requests a full inventory.
type Inventory struct {
	Schema         string    `json:"schema"`
	NodeID         string    `json:"node_id"`
	ShareID        string    `json:"share_id"`
	Generation     uint64    `json:"generation"`
	Full           bool      `json:"full"`
	BaseGeneration uint64    `json:"base_generation,omitempty"` // deltas only
	ScannedAt      time.Time `json:"scanned_at"`
	// Tombstones: this full inventory also lists deleted paths (requested
	// with ?tombstones=1, card 24), so a receiver resyncing in full still
	// learns of deletions.
	Tombstones bool `json:"tombstones,omitempty"`
	// Seq is the sender's index change sequence when the document was
	// generated (PG7 catch-up; absent from older nodes). Entries must stay
	// the last field (streamed).
	Seq     uint64           `json:"seq,omitempty"`
	Entries []InventoryEntry `json:"entries"`
}

// InventoryEntry describes one path in a share.
type InventoryEntry struct {
	Path    string    `json:"path"` // canonical share-relative path, see ValidatePath
	Kind    EntryKind `json:"kind"`
	Size    int64     `json:"size"`              // bytes; 0 for dir and symlink
	Mode    uint32    `json:"mode"`              // permission bits (0o777 mask); advisory on Windows
	ModTime time.Time `json:"mtime,omitzero"`    // UTC; omitted on tombstones
	Hash    string    `json:"hash,omitempty"`    // files only: "sha256:<hex>" of content
	Target  string    `json:"target,omitempty"`  // symlinks only, share-relative
	Deleted bool      `json:"deleted,omitempty"` // tombstone
	Seq     uint64    `json:"seq"`               // node-local change sequence at last modification
	// Version is the entry's version vector (card 24), tombstones included.
	// Absent from nodes that predate it.
	Version VersionVector `json:"version,omitempty"`
}

var hashRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// windowsReserved are base names Windows refuses regardless of extension.
var windowsReserved = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// ValidatePath checks that p is a canonical share-relative path that every
// supported platform can store: valid UTF-8, '/' separators, no leading or
// trailing slash, no empty, "." or ".." segments, no backslash, colon, NUL or
// control characters, no Windows reserved device names, and no segment ending
// in a dot or space. Case collisions are a per-share concern handled by the
// inventory package, not here.
func ValidatePath(p string) error {
	if p == "" {
		return NewError(CodeInvalidArgument, "empty path")
	}
	if len(p) > 4096 || !utf8.ValidString(p) {
		return Errorf(CodeInvalidArgument, "path %q too long or not UTF-8", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return Errorf(CodeInvalidArgument, "path %q is not clean and relative", p)
		}
		if len(seg) > 255 {
			return Errorf(CodeInvalidArgument, "path %q has a segment over 255 bytes", p)
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f || strings.ContainsRune(`\:*?"<>|`, r) {
				return Errorf(CodeInvalidArgument, "path %q contains forbidden character %q", p, r)
			}
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return Errorf(CodeInvalidArgument, "path %q has a segment ending in dot or space", p)
		}
		base, _, _ := strings.Cut(strings.ToLower(seg), ".")
		if windowsReserved[base] {
			return Errorf(CodeInvalidArgument, "path %q uses reserved name %q", p, seg)
		}
	}
	return nil
}

// Validate checks Inventory invariants.
func (inv *Inventory) Validate() error {
	if err := CheckSchema(inv.Schema, SchemaInventory); err != nil {
		return err
	}
	if err := ValidateID(inv.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if err := ValidateID(inv.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if inv.Generation == 0 {
		return NewError(CodeInvalidArgument, "generation must be >= 1").WithField("generation")
	}
	if inv.Full && inv.BaseGeneration != 0 {
		return NewError(CodeInvalidArgument, "full inventory must not set base_generation").WithField("base_generation")
	}
	if !inv.Full && inv.BaseGeneration >= inv.Generation {
		return NewError(CodeInvalidArgument, "base_generation must be below generation").WithField("base_generation")
	}
	if inv.ScannedAt.IsZero() {
		return NewError(CodeInvalidArgument, "scanned_at required").WithField("scanned_at")
	}
	seen := make(map[string]bool, len(inv.Entries))
	for i := range inv.Entries {
		e := &inv.Entries[i]
		field := fmt.Sprintf("entries[%d]", i)
		if err := e.Validate(); err != nil {
			ae := err.(*Error)
			if ae.Field != "" {
				return ae.WithField(field + "." + ae.Field)
			}
			return ae.WithField(field)
		}
		if seen[e.Path] {
			return Errorf(CodeInvalidArgument, "duplicate path %q", e.Path).WithField(field + ".path")
		}
		seen[e.Path] = true
		if inv.Full && e.Deleted && !inv.Tombstones {
			return NewError(CodeInvalidArgument, "full inventory must not contain tombstones").WithField(field + ".deleted")
		}
	}
	return nil
}

// Validate checks a single entry. Errors are always *Error.
func (e *InventoryEntry) Validate() error {
	if err := ValidatePath(e.Path); err != nil {
		return err.(*Error).WithField("path")
	}
	if e.Seq == 0 {
		return NewError(CodeInvalidArgument, "seq must be >= 1").WithField("seq")
	}
	if e.Mode&^0o777 != 0 {
		return NewError(CodeInvalidArgument, "mode may only carry permission bits").WithField("mode")
	}
	if err := e.Version.Validate(); err != nil {
		return err
	}
	if e.Deleted {
		return nil // tombstones carry path, kind and seq only
	}
	if e.ModTime.IsZero() {
		return NewError(CodeInvalidArgument, "mtime required").WithField("mtime")
	}
	switch e.Kind {
	case KindFile:
		if e.Size < 0 {
			return NewError(CodeInvalidArgument, "size must be >= 0").WithField("size")
		}
		if !hashRe.MatchString(e.Hash) {
			return NewError(CodeInvalidArgument, "file hash must be sha256:<64 lowercase hex>").WithField("hash")
		}
		if e.Target != "" {
			return NewError(CodeInvalidArgument, "target only allowed on symlinks").WithField("target")
		}
	case KindDir:
		if e.Size != 0 || e.Hash != "" || e.Target != "" {
			return NewError(CodeInvalidArgument, "dir must not carry size, hash or target").WithField("kind")
		}
	case KindSymlink:
		if e.Size != 0 || e.Hash != "" {
			return NewError(CodeInvalidArgument, "symlink must not carry size or hash").WithField("kind")
		}
		if err := ValidatePath(e.Target); err != nil {
			return NewError(CodeInvalidArgument, "symlink target must stay inside the share").WithField("target")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown kind %q", e.Kind).WithField("kind")
	}
	return nil
}

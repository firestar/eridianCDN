package v1

import (
	"fmt"
	"path"
	"strings"
	"time"
)

// Backup, restore and upgrade-check documents (internal/backup).
const (
	SchemaBackupManifest = "eridian.backup_manifest/v1"
	SchemaRestoreRecord  = "eridian.restore_record/v1"
	SchemaUpgradeCheck   = "eridian.upgrade_check/v1"
)

// BackupKind says why a backup archive was made.
type BackupKind string

const (
	// BackupFull is an operator backup (`eridian backup create`).
	BackupFull BackupKind = "full"
	// BackupPreUpgrade is taken automatically before schema migrations run.
	// It never carries the CA key: restoring it reuses the CA in place.
	BackupPreUpgrade BackupKind = "pre_upgrade"
)

// Key protection parameters for the cluster CA key inside a backup.
const (
	KeyKDFPBKDF2SHA256 = "pbkdf2-sha256"
	KeyCipherAES256GCM = "aes-256-gcm"
	// MinKeyIterations bounds how weak an archive's KDF may be.
	MinKeyIterations = 100_000
	// MinBackupPassphraseLen is the shortest accepted backup passphrase.
	MinBackupPassphraseLen = 12
)

// SchemaMigration is one controller-store migration: applied in a database,
// recorded in a backup, or pending for an upgrade.
type SchemaMigration struct {
	Version  int    `json:"version"`
	Name     string `json:"name"`
	Checksum string `json:"checksum"`
}

// BackupFile is one archive member with its size and "sha256:<hex>" digest.
type BackupFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// KeyProtection describes how the cluster CA private key is encrypted in
// the archive: a key derived from the operator's passphrase seals the PEM
// with AES-256-GCM (nonce prefixed to the ciphertext).
type KeyProtection struct {
	KDF        string `json:"kdf"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt"` // base64 (standard, padded)
	Cipher     string `json:"cipher"`
}

// BackupManifest is the first member (manifest.json) of a backup archive.
// It identifies the cluster, the schema the database is at and every other
// member with its digest, so a restore can be validated before anything is
// written.
type BackupManifest struct {
	Schema         string            `json:"schema"`
	Kind           BackupKind        `json:"kind"`
	CreatedAt      time.Time         `json:"created_at"`
	EridianVersion string            `json:"eridian_version"`
	SchemaVersion  int               `json:"schema_version"`
	Migrations     []SchemaMigration `json:"migrations"`
	// ClusterCA is the CA public-key pin ("sha256:<hex>", as in invitation
	// tokens); empty when the controller had no CA yet.
	ClusterCA string `json:"cluster_ca,omitempty"`
	// Keys is set when the archive carries the encrypted CA private key.
	Keys  *KeyProtection `json:"keys,omitempty"`
	Files []BackupFile   `json:"files"`
}

// Validate checks the manifest's internal consistency.
func (m *BackupManifest) Validate() error {
	if err := CheckSchema(m.Schema, SchemaBackupManifest); err != nil {
		return err
	}
	switch m.Kind {
	case BackupFull, BackupPreUpgrade:
	default:
		return Errorf(CodeInvalidArgument, "unknown backup kind %q", m.Kind).WithField("kind")
	}
	if m.CreatedAt.IsZero() {
		return NewError(CodeInvalidArgument, "created_at is required").WithField("created_at")
	}
	if m.SchemaVersion < 1 || len(m.Migrations) != m.SchemaVersion {
		return Errorf(CodeInvalidArgument, "schema_version %d does not match %d migrations", m.SchemaVersion, len(m.Migrations)).WithField("schema_version")
	}
	for i, mg := range m.Migrations {
		if mg.Version != i+1 || mg.Name == "" || mg.Checksum == "" {
			return Errorf(CodeInvalidArgument, "migration %d is malformed", i+1).WithField("migrations")
		}
	}
	if m.ClusterCA != "" && !validDigest(m.ClusterCA) {
		return NewError(CodeInvalidArgument, "cluster_ca must be sha256:<64 hex>").WithField("cluster_ca")
	}
	if k := m.Keys; k != nil {
		if m.ClusterCA == "" {
			return NewError(CodeInvalidArgument, "keys require cluster_ca").WithField("keys")
		}
		if k.KDF != KeyKDFPBKDF2SHA256 || k.Cipher != KeyCipherAES256GCM {
			return Errorf(CodeInvalidArgument, "unsupported key protection %s/%s", k.KDF, k.Cipher).WithField("keys")
		}
		if k.Iterations < MinKeyIterations || k.Salt == "" {
			return NewError(CodeInvalidArgument, "key protection is too weak or incomplete").WithField("keys")
		}
	}
	if m.Kind == BackupPreUpgrade && m.Keys != nil {
		return NewError(CodeInvalidArgument, "pre-upgrade backups never carry keys").WithField("keys")
	}
	seen := map[string]bool{}
	for _, f := range m.Files {
		if f.Path == "" || path.Clean(f.Path) != f.Path || path.IsAbs(f.Path) || strings.HasPrefix(f.Path, "../") || strings.Contains(f.Path, "\\") {
			return Errorf(CodeInvalidArgument, "file path %q is not a clean relative path", f.Path).WithField("files")
		}
		if seen[f.Path] {
			return Errorf(CodeInvalidArgument, "file %q listed twice", f.Path).WithField("files")
		}
		seen[f.Path] = true
		if f.Size < 0 || !validDigest(f.SHA256) {
			return Errorf(CodeInvalidArgument, "file %q has an invalid size or digest", f.Path).WithField("files")
		}
	}
	return nil
}

func validDigest(s string) bool {
	h, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(h) != 64 {
		return false
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// RestoreRecord is written to <data_dir>/controller/restore.json by a
// restore. The controller uses it to let nodes whose newer certificates the
// restored database does not know rejoin (see enroll.Options.RejoinAfter).
type RestoreRecord struct {
	Schema          string     `json:"schema"`
	RestoredAt      time.Time  `json:"restored_at"`
	BackupCreatedAt time.Time  `json:"backup_created_at"`
	BackupKind      BackupKind `json:"backup_kind"`
	BackupVersion   string     `json:"backup_eridian_version"`
	SchemaVersion   int        `json:"schema_version"`
	ClusterCA       string     `json:"cluster_ca,omitempty"`
	// ReplacedDir is where the previous controller directory was moved
	// (never deleted); empty when there was none.
	ReplacedDir string `json:"replaced_dir,omitempty"`
}

// Validate checks required fields.
func (r *RestoreRecord) Validate() error {
	if err := CheckSchema(r.Schema, SchemaRestoreRecord); err != nil {
		return err
	}
	if r.RestoredAt.IsZero() || r.BackupCreatedAt.IsZero() {
		return NewError(CodeInvalidArgument, "restored_at and backup_created_at are required")
	}
	if r.BackupCreatedAt.After(r.RestoredAt) {
		return NewError(CodeInvalidArgument, "backup_created_at is after restored_at")
	}
	return nil
}

// UpgradeCheck is the result of `eridian upgrade check`: whether this build
// can run on the existing data directory, and what starting it would do.
type UpgradeCheck struct {
	Schema     string             `json:"schema"`
	Version    string             `json:"version"`
	APIVersion string             `json:"api_version"`
	DataDir    string             `json:"data_dir"`
	Compatible bool               `json:"compatible"`
	Controller *ControllerUpgrade `json:"controller,omitempty"`
	Node       *NodeUpgrade       `json:"node,omitempty"`
	Problems   []string           `json:"problems,omitempty"`
	Notes      []string           `json:"notes,omitempty"`
}

// ControllerUpgrade describes the controller database against this build.
type ControllerUpgrade struct {
	Database         string            `json:"database"`
	Present          bool              `json:"present"`
	InUse            bool              `json:"in_use"`
	SchemaVersion    int               `json:"schema_version"`
	SupportedVersion int               `json:"supported_version"`
	Pending          []SchemaMigration `json:"pending,omitempty"`
	Integrity        string            `json:"integrity,omitempty"`
	ClusterCA        string            `json:"cluster_ca,omitempty"`
	Restore          *RestoreRecord    `json:"restore,omitempty"`
}

// NodeUpgrade describes node-local state against this build.
type NodeUpgrade struct {
	Enrolled              bool            `json:"enrolled"`
	NodeID                string          `json:"node_id,omitempty"`
	Membership            MembershipState `json:"membership,omitempty"`
	IndexPresent          bool            `json:"index_present"`
	IndexVersion          int             `json:"index_version,omitempty"`
	SupportedIndexVersion int             `json:"supported_index_version"`
	// Replication state (<data_dir>/node/transfer.db, agent role) and the
	// pre-upgrade copies (transfer.db.pre-upgrade-v<N>) an older release
	// can be rolled back onto.
	TransferStatePresent          bool     `json:"transfer_state_present,omitempty"`
	TransferStateVersion          int      `json:"transfer_state_version,omitempty"`
	SupportedTransferStateVersion int      `json:"supported_transfer_state_version,omitempty"`
	TransferStateCopies           []string `json:"transfer_state_copies,omitempty"`
}

// String summarises a migration for CLI output.
func (m SchemaMigration) String() string { return fmt.Sprintf("%d (%s)", m.Version, m.Name) }

package v1

import (
	"strings"
	"testing"
	"time"
)

func sampleManifest() *BackupManifest {
	h := "sha256:" + strings.Repeat("ab", 32)
	return &BackupManifest{
		Schema: SchemaBackupManifest, Kind: BackupFull, CreatedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		MeridianVersion: "1.0.0", SchemaVersion: 2,
		Migrations: []SchemaMigration{{1, "initial", "c1"}, {2, "auth", "c2"}},
		ClusterCA:  h,
		Keys:       &KeyProtection{KDF: KeyKDFPBKDF2SHA256, Iterations: 600000, Salt: "c2FsdHNhbHRzYWx0c2FsdA==", Cipher: KeyCipherAES256GCM},
		Files: []BackupFile{
			{Path: "controller/meridian.db", Size: 4096, SHA256: h},
			{Path: "controller/ca/ca.crt", Size: 600, SHA256: h},
			{Path: "controller/ca/ca.key.enc", Size: 300, SHA256: h},
		},
	}
}

func TestBackupContracts(t *testing.T) {
	checkGolden(t, "backup_manifest.json", SchemaBackupManifest, sampleManifest(), func() any { return &BackupManifest{} })
	rec := &RestoreRecord{Schema: SchemaRestoreRecord, RestoredAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		BackupCreatedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), BackupKind: BackupFull, BackupVersion: "1.0.0",
		SchemaVersion: 2, ClusterCA: sampleManifest().ClusterCA, ReplacedDir: "/var/lib/meridian/controller.replaced-20261202T000000Z"}
	checkGolden(t, "restore_record.json", SchemaRestoreRecord, rec, func() any { return &RestoreRecord{} })

	for name, mut := range map[string]func(m *BackupManifest){
		"kind":          func(m *BackupManifest) { m.Kind = "weekly" },
		"no time":       func(m *BackupManifest) { m.CreatedAt = time.Time{} },
		"version":       func(m *BackupManifest) { m.SchemaVersion = 3 },
		"gap":           func(m *BackupManifest) { m.Migrations[1].Version = 3 },
		"pin":           func(m *BackupManifest) { m.ClusterCA = "sha256:xyz" },
		"keys no pin":   func(m *BackupManifest) { m.ClusterCA = "" },
		"weak kdf":      func(m *BackupManifest) { m.Keys.Iterations = 1000 },
		"cipher":        func(m *BackupManifest) { m.Keys.Cipher = "rot13" },
		"pre-upgrade":   func(m *BackupManifest) { m.Kind = BackupPreUpgrade },
		"traversal":     func(m *BackupManifest) { m.Files[0].Path = "../etc/passwd" },
		"absolute":      func(m *BackupManifest) { m.Files[0].Path = "/etc/passwd" },
		"duplicate":     func(m *BackupManifest) { m.Files[1].Path = m.Files[0].Path },
		"bad digest":    func(m *BackupManifest) { m.Files[0].SHA256 = "md5:00" },
		"negative size": func(m *BackupManifest) { m.Files[0].Size = -1 },
	} {
		m := sampleManifest()
		mut(m)
		if err := m.Validate(); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := *rec
	bad.BackupCreatedAt = rec.RestoredAt.Add(time.Hour)
	if err := bad.Validate(); CodeOf(err) != CodeInvalidArgument {
		t.Fatalf("backup after restore accepted: %v", err)
	}
	if err := Decode([]byte(`{"schema":"meridian.backup_manifest/v2"}`), SchemaBackupManifest, &BackupManifest{}); CodeOf(err) != CodeUnsupportedSchema {
		t.Fatalf("future manifest: %v", err)
	}
}

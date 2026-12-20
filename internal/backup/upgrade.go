package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
	"eridian/internal/enroll"
	"eridian/internal/inventory"
	"eridian/internal/store"
	"eridian/internal/transfer"
)

// KeepPreUpgrade is how many automatic pre-upgrade archives are kept.
const KeepPreUpgrade = 3

const preUpgradePrefix = "pre-upgrade-"

// PreUpgradeHook returns a store.Options.BeforeMigrate hook that writes a
// keyless pre_upgrade archive to <data_dir>/controller/backups before any
// migration runs, keeping the newest KeepPreUpgrade. If the archive cannot
// be written the upgrade does not start.
func PreUpgradeHook(dataDir string, log *slog.Logger) func(ctx context.Context, path string, from, to int) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return func(ctx context.Context, path string, from, to int) error {
		if path != store.Path(dataDir) {
			return fmt.Errorf("pre-upgrade backup: unexpected database %s", path)
		}
		dir := filepath.Join(ControllerDir(dataDir), BackupsDir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		name := fmt.Sprintf("%sv%d-to-v%d-%s%s", preUpgradePrefix, from, to, time.Now().UTC().Format("20060102T150405.000Z"), Extension)
		p := filepath.Join(dir, name)
		m, err := CreateFile(ctx, p, CreateOptions{DataDir: dataDir, Kind: apiv1.BackupPreUpgrade})
		if err != nil {
			return err
		}
		log.Warn("controller schema upgrade: wrote pre-upgrade backup", "from", from, "to", to, "archive", p, "created_at", m.CreatedAt)
		prunePreUpgrade(dir, log)
		return nil
	}
}

func prunePreUpgrade(dir string, log *slog.Logger) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type f struct {
		name string
		mod  time.Time
	}
	var fs []f
	for _, e := range ents {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), preUpgradePrefix) || !strings.HasSuffix(e.Name(), Extension) {
			continue
		}
		if info, err := e.Info(); err == nil {
			fs = append(fs, f{e.Name(), info.ModTime()})
		}
	}
	slices.SortFunc(fs, func(a, b f) int { return b.mod.Compare(a.mod) })
	for _, x := range fs[min(len(fs), KeepPreUpgrade):] {
		if err := os.Remove(filepath.Join(dir, x.name)); err == nil {
			log.Info("pruned old pre-upgrade backup", "archive", x.name)
		}
	}
}

// CheckUpgrade reports whether this build can run on dataDir and what its
// first start would change. It only reads; it is safe while services run.
func CheckUpgrade(ctx context.Context, dataDir string, roles []apiv1.Role) apiv1.UpgradeCheck {
	v := buildinfo.Get()
	out := apiv1.UpgradeCheck{Schema: apiv1.SchemaUpgradeCheck, Version: v.Version, APIVersion: v.APIVersion, DataDir: dataDir}
	hasController, hasNode := false, false
	for _, r := range roles {
		if r == apiv1.RoleController {
			hasController = true
		} else {
			hasNode = true
		}
	}
	dbPath := store.Path(dataDir)
	if _, err := os.Stat(dbPath); err == nil {
		hasController = true
	}
	if _, err := os.Stat(filepath.Join(dataDir, "node")); err == nil {
		hasNode = true
	}
	if hasController {
		out.Controller = checkController(ctx, dataDir, &out)
	}
	if hasNode {
		out.Node = checkNode(dataDir, &out)
	}
	out.Compatible = len(out.Problems) == 0
	return out
}

func checkController(ctx context.Context, dataDir string, out *apiv1.UpgradeCheck) *apiv1.ControllerUpgrade {
	ctrl := ControllerDir(dataDir)
	cu := &apiv1.ControllerUpgrade{Database: store.Path(dataDir), SupportedVersion: len(store.Migrations())}
	if _, err := os.Stat(cu.Database); err != nil {
		out.Notes = append(out.Notes, "no controller database yet; this build creates schema "+fmt.Sprint(cu.SupportedVersion)+" on first start")
	} else {
		cu.Present = true
		st, err := store.Inspect(ctx, cu.Database)
		if err != nil {
			out.Problems = append(out.Problems, "controller database: "+err.Error())
		} else {
			cu.SchemaVersion, cu.Integrity, cu.Pending = st.Version, st.Integrity, st.Pending
			for _, p := range st.Problems {
				out.Problems = append(out.Problems, "controller database: "+p)
			}
			if st.Compatible() && len(st.Pending) > 0 && st.Version > 0 {
				out.Notes = append(out.Notes, fmt.Sprintf("first start applies migrations %s after writing a pre-upgrade backup to %s",
					fmtMigrations(st.Pending), filepath.Join(ctrl, BackupsDir)))
			}
		}
		switch rel, err := store.AcquireLock(ctx, cu.Database); {
		case errors.Is(err, store.ErrLocked):
			cu.InUse = true
			out.Notes = append(out.Notes, "the controller is running; it migrates only when restarted with the new build")
		case err == nil:
			rel()
		}
	}
	switch ca, err := enroll.LoadCA(filepath.Join(ctrl, caDir)); {
	case err == nil:
		cu.ClusterCA = ca.Pin()
	case errors.Is(err, os.ErrNotExist):
		if cu.Present {
			out.Notes = append(out.Notes, "no cluster CA yet; one is created on first start")
		}
	default:
		out.Problems = append(out.Problems, "cluster CA: "+err.Error())
	}
	rec, err := ReadRestoreRecord(ctrl)
	if err != nil {
		out.Problems = append(out.Problems, "restore record: "+err.Error())
	}
	cu.Restore = rec
	return cu
}

func checkNode(dataDir string, out *apiv1.UpgradeCheck) *apiv1.NodeUpgrade {
	nu := &apiv1.NodeUpgrade{SupportedIndexVersion: inventory.SchemaVersion}
	c := enroll.NewClient(filepath.Join(dataDir, "node", enroll.IdentityDir), "", nil)
	if err := c.Load(); err != nil {
		out.Problems = append(out.Problems, "node identity: "+err.Error())
	} else if st, ok := c.State(); ok {
		nu.Enrolled, nu.NodeID, nu.Membership = true, st.NodeID, st.Membership
	} else {
		out.Notes = append(out.Notes, "node is not enrolled")
	}
	idx := filepath.Join(dataDir, "node", inventory.IndexFile)
	if _, err := os.Stat(idx); err == nil {
		nu.IndexPresent = true
		db, err := sql.Open("sqlite", idx+"?_pragma=query_only(1)")
		if err == nil {
			err = db.QueryRow("PRAGMA user_version").Scan(&nu.IndexVersion)
			db.Close()
		}
		switch {
		case err != nil:
			out.Problems = append(out.Problems, "node index: "+err.Error())
		case nu.IndexVersion > inventory.SchemaVersion:
			out.Problems = append(out.Problems, fmt.Sprintf("node index schema %d is newer than this build reads (%d); it is a cache: delete %s to rebuild it", nu.IndexVersion, inventory.SchemaVersion, idx))
		}
	}
	checkTransferState(filepath.Join(dataDir, "node", transfer.StateFile), nu, out)
	return nu
}

// checkTransferState reports the agent's replication state schema and its
// pre-upgrade copies (node rollback, docs/backup-upgrade-recovery.md).
func checkTransferState(path string, nu *apiv1.NodeUpgrade, out *apiv1.UpgradeCheck) {
	nu.SupportedTransferStateVersion = transfer.StateVersion
	copies, _ := filepath.Glob(path + ".pre-upgrade-v*")
	for _, c := range copies {
		if !strings.HasSuffix(c, ".tmp") {
			nu.TransferStateCopies = append(nu.TransferStateCopies, c)
		}
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	nu.TransferStatePresent = true
	db, err := sql.Open("sqlite", path+"?_pragma=query_only(1)")
	if err == nil {
		err = db.QueryRow("PRAGMA user_version").Scan(&nu.TransferStateVersion)
		db.Close()
	}
	switch v := nu.TransferStateVersion; {
	case err != nil:
		out.Problems = append(out.Problems, "node replication state: "+err.Error())
	case v > transfer.StateVersion:
		msg := fmt.Sprintf("node replication state schema %d is newer than this build reads (%d)", v, transfer.StateVersion)
		if cp := transfer.PreUpgradeName(path, transfer.StateVersion); slices.Contains(nu.TransferStateCopies, cp) {
			msg += fmt.Sprintf("; with the service stopped, move %s and its -wal/-shm files aside and copy %s to %s", path, cp, path)
		} else {
			msg += fmt.Sprintf("; no pre-upgrade copy at schema %d: move %s and its -wal/-shm files aside (rebuilt from peers; conflict records and decisions are lost)", transfer.StateVersion, path)
		}
		out.Problems = append(out.Problems, msg)
	case v > 0 && v < transfer.StateVersion:
		out.Notes = append(out.Notes, fmt.Sprintf("first agent start migrates the replication state from schema %d to %d after copying it to %s",
			v, transfer.StateVersion, transfer.PreUpgradeName(path, v)))
	}
}

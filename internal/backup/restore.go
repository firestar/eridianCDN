package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// RejoinPeriod is how long after a restore nodes may rejoin with
// certificates the restored database lost: every certificate issued before
// the restore has expired by then (enroll.DefaultCertTTL), plus a day.
const RejoinPeriod = enroll.DefaultCertTTL + 24*time.Hour

// RestoreOptions configure Restore.
type RestoreOptions struct {
	DataDir string
	// Passphrase decrypts the CA key; required when the archive has one.
	Passphrase string
	// Force replaces existing controller state (moved aside, not deleted).
	Force  bool
	Now    func() time.Time
	Logger *slog.Logger
}

// RestoreResult describes a completed restore.
type RestoreResult struct {
	Report        *Report             `json:"report"`
	Record        apiv1.RestoreRecord `json:"record"`
	ControllerDir string              `json:"controller_dir"`
	Notes         []string            `json:"notes,omitempty"`
}

// Restore validates archive completely, then installs it as the controller
// state of opts.DataDir. The controller must be stopped (its database lock
// is taken). Existing state is moved to <data_dir>/controller.replaced-<time>
// and never deleted; automatic pre-upgrade archives are carried over.
// All sign-in sessions in the restored database are revoked.
func Restore(ctx context.Context, archive string, opts RestoreOptions) (*RestoreResult, error) {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if opts.DataDir == "" || !filepath.IsAbs(opts.DataDir) {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "data directory %q must be absolute", opts.DataDir)
	}
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "create data directory")
	}
	ctrl := ControllerDir(opts.DataDir)
	_, statErr := os.Stat(ctrl)
	exists := statErr == nil
	release := func() error { return nil }
	if exists {
		if _, err := os.Stat(store.Path(opts.DataDir)); err == nil && !opts.Force {
			return nil, apiv1.Errorf(apiv1.CodeAlreadyExists, "controller state already exists in %s; pass --force to move it aside and restore", ctrl)
		}
		rel, err := store.AcquireLock(ctx, store.Path(opts.DataDir))
		if errors.Is(err, store.ErrLocked) {
			return nil, apiv1.NewError(apiv1.CodeUnavailable, "the controller is running; stop it (systemctl stop eridian) before restoring")
		}
		if err != nil {
			return nil, err
		}
		release = rel
	}
	locked := true
	defer func() {
		if locked {
			release()
		}
	}()

	stage, err := os.MkdirTemp(opts.DataDir, "controller.restore-")
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "create restore staging directory")
	}
	done := false
	defer func() {
		if !done {
			os.RemoveAll(stage)
		}
	}()
	rep, sec, err := unpack(ctx, archive, stage, opts.Passphrase)
	res := &RestoreResult{Report: rep, ControllerDir: ctrl}
	if err != nil {
		return res, err
	}
	if err := rep.failure(); err != nil {
		return res, err
	}
	m := rep.Manifest
	stageCA := filepath.Join(stage, caDir)
	switch {
	case m.Keys != nil:
		if opts.Passphrase == "" {
			return res, apiv1.NewError(apiv1.CodeInvalidArgument, "this backup carries the encrypted cluster CA key; a passphrase is required to restore it").WithField("passphrase")
		}
		if err := writeFile(filepath.Join(stageCA, enroll.CAKeyFile), sec.keyPEM, 0o600); err != nil {
			return res, err
		}
		os.Remove(filepath.Join(stageCA, enroll.CAKeyFile+".enc"))
		// Stored credentials (v25) come back from the sealed member.
		os.Remove(filepath.Join(stage, filepath.Base(memberSecrets)))
		if sec.secrets != nil {
			if err := installSecrets(stage, sec.secrets); err != nil {
				return res, err
			}
			res.Notes = append(res.Notes, fmt.Sprintf("restored %d stored credentials and their master key", len(sec.secrets.Files)))
		}
		if cur, err := enroll.LoadCA(filepath.Join(ctrl, caDir)); err == nil && cur.Pin() != m.ClusterCA {
			res.Notes = append(res.Notes, "the replaced controller had a different cluster CA ("+cur.Pin()+"); nodes enrolled with it must enroll again")
		}
	default:
		// No key in the archive: reuse the CA in place, which must be the
		// one the backup was taken with.
		cur, err := enroll.LoadCA(filepath.Join(ctrl, caDir))
		switch {
		case err == nil && m.ClusterCA != "" && cur.Pin() != m.ClusterCA:
			return res, apiv1.Errorf(apiv1.CodeFailedPrecondition, "this backup belongs to cluster CA %s but the controller has %s; restore a full backup with keys", m.ClusterCA, cur.Pin())
		case err != nil && m.ClusterCA != "":
			return res, apiv1.Errorf(apiv1.CodeFailedPrecondition, "this backup has no CA key and the controller has no matching CA (%v); restore a full backup with keys", err)
		case err == nil:
			for _, name := range []string{enroll.CACertFile, enroll.CAKeyFile} {
				if err := copyFile(filepath.Join(ctrl, caDir, name), filepath.Join(stageCA, name)); err != nil {
					return res, err
				}
			}
		}
		// Without keys the archive has no stored credentials: keep the
		// ones in place (master key and files), like the CA.
		sb, err := readSecrets(ctrl)
		if err != nil {
			return res, err
		}
		if sb != nil {
			if err := installSecrets(stage, sb); err != nil {
				return res, err
			}
		}
	}
	if _, err := os.Stat(filepath.Join(stageCA, enroll.CACertFile)); err == nil {
		os.Chmod(filepath.Join(stageCA, enroll.CACertFile), 0o644)
	}

	n, err := revokeSessions(ctx, filepath.Join(stage, store.FileName), now().UTC())
	if err != nil {
		return res, err
	}
	if n > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("revoked %d sign-in sessions from the backup; users sign in again", n))
	}

	ts := now().UTC()
	rec := apiv1.RestoreRecord{
		Schema: apiv1.SchemaRestoreRecord, RestoredAt: ts, BackupCreatedAt: m.CreatedAt, BackupKind: m.Kind,
		BackupVersion: m.EridianVersion, SchemaVersion: m.SchemaVersion, ClusterCA: m.ClusterCA,
	}
	replaced := filepath.Join(opts.DataDir, "controller.replaced-"+ts.Format("20060102T150405Z"))
	if exists {
		rec.ReplacedDir = replaced
	}
	if rec.BackupCreatedAt.After(ts) {
		rec.BackupCreatedAt = ts
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	if err := writeFile(filepath.Join(stage, RestoreRecordFile), append(b, '\n'), 0o600); err != nil {
		return res, err
	}
	if err := matchOwner(stage, opts.DataDir); err != nil {
		return res, apiv1.Wrap(apiv1.CodeInternal, err, "set ownership of restored files")
	}

	// Install: release the lock (Windows cannot rename a directory with an
	// open file), move the old state aside, then move the staged state in.
	locked = false
	release()
	if exists {
		if err := os.Rename(ctrl, replaced); err != nil {
			return res, apiv1.Wrap(apiv1.CodeInternal, err, "move existing controller state aside")
		}
		if _, err := os.Stat(filepath.Join(replaced, BackupsDir)); err == nil {
			if err := os.Rename(filepath.Join(replaced, BackupsDir), filepath.Join(stage, BackupsDir)); err != nil {
				res.Notes = append(res.Notes, "earlier pre-upgrade backups stay in "+filepath.Join(replaced, BackupsDir))
			}
		}
	}
	if err := os.Rename(stage, ctrl); err != nil {
		if exists {
			// Put carried-over pre-upgrade archives back before the deferred
			// cleanup removes the staging directory.
			os.Rename(filepath.Join(stage, BackupsDir), filepath.Join(replaced, BackupsDir))
			os.Rename(replaced, ctrl)
		}
		return res, apiv1.Wrap(apiv1.CodeInternal, err, "install restored controller state")
	}
	done = true
	res.Record = rec
	if exists {
		res.Notes = append(res.Notes, "previous controller state kept in "+replaced)
	}
	res.Notes = append(res.Notes,
		fmt.Sprintf("changes after %s (approvals, revocations, configuration) are not in this backup; review nodes after start", m.CreatedAt.Format(time.RFC3339)),
		fmt.Sprintf("nodes that renewed certificates since the backup rejoin automatically until %s; nodes enrolled since then must enroll again", ts.Add(RejoinPeriod).Format(time.RFC3339)))
	log.Info("controller state restored", "archive", archive, "backup_created_at", m.CreatedAt, "schema_version", m.SchemaVersion, "cluster_ca", m.ClusterCA)
	return res, nil
}

// revokeSessions signs everyone out of a restored database: sessions that
// were later revoked (logout, disable) would otherwise come back.
func revokeSessions(ctx context.Context, dbPath string, now time.Time) (int64, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return 0, apiv1.Wrap(apiv1.CodeInternal, err, "open restored database")
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'auth_sessions'").Scan(&n); err != nil || n == 0 {
		return 0, err
	}
	r, err := db.ExecContext(ctx, "UPDATE auth_sessions SET revoked_at = ?, revoke_reason = 'restore' WHERE revoked_at = 0", now.UnixNano())
	if err != nil {
		return 0, apiv1.Wrap(apiv1.CodeInternal, err, "revoke restored sessions")
	}
	return r.RowsAffected()
}

// ReadRestoreRecord returns the restore record in a controller directory,
// or nil when the state was never restored.
func ReadRestoreRecord(controllerDir string) (*apiv1.RestoreRecord, error) {
	b, err := os.ReadFile(filepath.Join(controllerDir, RestoreRecordFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec apiv1.RestoreRecord
	if err := apiv1.Decode(b, apiv1.SchemaRestoreRecord, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// RejoinWindow returns the enroll.Options rejoin window for a restore
// record (zero when rec is nil).
func RejoinWindow(rec *apiv1.RestoreRecord) (after, until time.Time) {
	if rec == nil {
		return time.Time{}, time.Time{}
	}
	return rec.BackupCreatedAt, rec.RestoredAt.Add(RejoinPeriod)
}

func writeFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write "+filepath.Base(path))
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write "+filepath.Base(path))
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write "+filepath.Base(path))
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "copy "+filepath.Base(src))
	}
	defer in.Close()
	b, err := io.ReadAll(in)
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "copy "+filepath.Base(src))
	}
	return writeFile(dst, b, 0o600)
}

package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/buildinfo"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// Archive layout.
const (
	Extension    = ".mbak"
	ManifestName = "manifest.json"
	memberDB     = "controller/eridian.db"
	memberCACert = "controller/ca/ca.crt"
	memberCAKey  = "controller/ca/ca.key.enc"
	maxManifest  = 1 << 20
)

// controller-directory names (mirror roles/controller.CADir and
// store.FileName; importing roles here would be a cycle).
const (
	caDir = "ca"
	// BackupsDir holds automatic pre-upgrade archives inside
	// <data_dir>/controller.
	BackupsDir = "backups"
	// RestoreRecordFile is written by Restore inside <data_dir>/controller.
	RestoreRecordFile = "restore.json"
)

var members = map[string]bool{memberDB: true, memberCACert: true, memberCAKey: true, memberSecrets: true}

// ControllerDir is <data_dir>/controller.
func ControllerDir(dataDir string) string { return filepath.Dir(store.Path(dataDir)) }

// CreateOptions configure Create.
type CreateOptions struct {
	DataDir string
	// Passphrase seals the cluster CA key (at least 12 characters).
	// Required for a full backup of a controller that has a CA, unless
	// NoKeys is set.
	Passphrase string
	// NoKeys leaves the CA private key out. Such an archive can only be
	// restored onto a controller that still has the same CA.
	NoKeys bool
	Kind   apiv1.BackupKind // default full; pre_upgrade implies NoKeys
	Now    func() time.Time
}

type member struct {
	name string
	path string // file to stream, or
	data []byte
}

// Create writes a backup archive of the controller state in opts.DataDir
// to w. It is consistent and safe while the controller runs: the database
// is copied in one read transaction.
func Create(ctx context.Context, w io.Writer, opts CreateOptions) (apiv1.BackupManifest, error) {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	if opts.Kind == "" {
		opts.Kind = apiv1.BackupFull
	}
	if opts.Kind == apiv1.BackupPreUpgrade {
		opts.NoKeys = true
	}
	ctrl := ControllerDir(opts.DataDir)
	if _, err := os.Stat(store.Path(opts.DataDir)); err != nil {
		return apiv1.BackupManifest{}, apiv1.Errorf(apiv1.CodeNotFound, "no controller database at %s", store.Path(opts.DataDir))
	}
	tmp, err := os.MkdirTemp(ctrl, ".backup-")
	if err != nil {
		return apiv1.BackupManifest{}, apiv1.Wrap(apiv1.CodeInternal, err, "create backup work directory")
	}
	defer os.RemoveAll(tmp)
	snap := filepath.Join(tmp, store.FileName)
	if err := store.SnapshotFile(ctx, store.Path(opts.DataDir), snap); err != nil {
		return apiv1.BackupManifest{}, err
	}
	st, err := store.Inspect(ctx, snap)
	if err != nil {
		return apiv1.BackupManifest{}, err
	}
	if !st.Compatible() {
		return apiv1.BackupManifest{}, apiv1.Errorf(apiv1.CodeFailedPrecondition, "refusing to back up: %s", strings.Join(st.Problems, "; "))
	}
	if st.Version == 0 {
		return apiv1.BackupManifest{}, apiv1.NewError(apiv1.CodeFailedPrecondition, "controller database has no schema yet; start the controller once first")
	}
	m := apiv1.BackupManifest{
		Schema: apiv1.SchemaBackupManifest, Kind: opts.Kind, CreatedAt: now().UTC(),
		EridianVersion: buildinfo.Version(), SchemaVersion: st.Version, Migrations: st.Applied,
	}
	ms := []member{{name: memberDB, path: snap}}

	ca, err := enroll.LoadCA(filepath.Join(ctrl, caDir))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return m, apiv1.Wrap(apiv1.CodeFailedPrecondition, err, "cluster CA")
	default:
		m.ClusterCA = ca.Pin()
		ms = append(ms, member{name: memberCACert, data: ca.PEM()})
		if !opts.NoKeys {
			keyPEM, err := os.ReadFile(filepath.Join(ctrl, caDir, enroll.CAKeyFile))
			if err != nil {
				return m, apiv1.Wrap(apiv1.CodeInternal, err, "read cluster CA key")
			}
			if opts.Passphrase == "" {
				return m, apiv1.NewError(apiv1.CodeInvalidArgument,
					"a passphrase is required to protect the cluster CA key (or pass --no-keys)").WithField("passphrase")
			}
			sl, err := newSealer(opts.Passphrase)
			if err != nil {
				return m, err
			}
			m.Keys = sl.kp
			ms = append(ms, member{name: memberCAKey, data: sl.seal(keyPEM, keyAAD(m.ClusterCA))})
			// Stored credentials travel only sealed, with the keys.
			sb, err := readSecrets(ctrl)
			if err != nil {
				return m, err
			}
			if sb != nil {
				pt, _ := json.Marshal(sb)
				ms = append(ms, member{name: memberSecrets, data: sl.seal(pt, secretsAAD(m.ClusterCA))})
			}
		}
	}
	for _, x := range ms {
		f, err := digest(x)
		if err != nil {
			return m, err
		}
		m.Files = append(m.Files, f)
	}
	if err := m.Validate(); err != nil {
		return m, apiv1.Wrap(apiv1.CodeInternal, err, "backup manifest")
	}
	return m, writeArchive(ctx, w, m, ms)
}

// CreateFile writes an archive to path (mode 0600) atomically. It never
// overwrites an existing file.
func CreateFile(ctx context.Context, path string, opts CreateOptions) (apiv1.BackupManifest, error) {
	if _, err := os.Lstat(path); err == nil {
		return apiv1.BackupManifest{}, apiv1.Errorf(apiv1.CodeAlreadyExists, "%s already exists", path)
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return apiv1.BackupManifest{}, apiv1.Wrap(apiv1.CodeInternal, err, "create backup file")
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_ = f.Chmod(0o600)
	m, err := Create(ctx, f, opts)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return m, err
	}
	if _, err := os.Lstat(path); err == nil {
		return m, apiv1.Errorf(apiv1.CodeAlreadyExists, "%s already exists", path)
	}
	if err := os.Rename(tmp, path); err != nil {
		return m, apiv1.Wrap(apiv1.CodeInternal, err, "write backup file")
	}
	return m, nil
}

func digest(x member) (apiv1.BackupFile, error) {
	h := sha256.New()
	var n int64
	if x.path != "" {
		f, err := os.Open(x.path)
		if err != nil {
			return apiv1.BackupFile{}, apiv1.Wrap(apiv1.CodeInternal, err, "read "+x.name)
		}
		defer f.Close()
		if n, err = io.Copy(h, f); err != nil {
			return apiv1.BackupFile{}, apiv1.Wrap(apiv1.CodeInternal, err, "read "+x.name)
		}
	} else {
		h.Write(x.data)
		n = int64(len(x.data))
	}
	return apiv1.BackupFile{Path: x.name, Size: n, SHA256: "sha256:" + hex.EncodeToString(h.Sum(nil))}, nil
}

func writeArchive(ctx context.Context, w io.Writer, m apiv1.BackupManifest, ms []member) error {
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "encode manifest")
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	put := func(name string, size int64, r io.Reader) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: size, ModTime: m.CreatedAt, Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		_, err := io.Copy(tw, r)
		return err
	}
	if err := put(ManifestName, int64(len(mb)), strings.NewReader(string(mb))); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write backup")
	}
	for i, x := range ms {
		var r io.Reader
		if x.path != "" {
			f, err := os.Open(x.path)
			if err != nil {
				return apiv1.Wrap(apiv1.CodeInternal, err, "write backup")
			}
			defer f.Close()
			r = f
		} else {
			r = strings.NewReader(string(x.data))
		}
		if err := put(x.name, m.Files[i].Size, r); err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "write backup")
		}
	}
	if err := tw.Close(); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write backup")
	}
	if err := gz.Close(); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "write backup")
	}
	return nil
}

// extract reads an archive into dir: eridian.db, ca/ca.crt and
// ca/ca.key.enc as present (the "controller/" prefix dropped). Every member
// must be listed in the manifest with a matching size and digest.
func extract(ctx context.Context, archive, dir string) (apiv1.BackupManifest, error) {
	var m apiv1.BackupManifest
	f, err := os.Open(archive)
	if err != nil {
		return m, apiv1.Wrap(apiv1.CodeNotFound, err, "open backup")
	}
	defer f.Close()
	bad := func(format string, args ...any) error {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "%s is not a valid Eridian backup: "+format, append([]any{archive}, args...)...)
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return m, bad("%v", err)
	}
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != ManifestName || hdr.Typeflag != tar.TypeReg || hdr.Size > maxManifest {
		return m, bad("first member must be %s", ManifestName)
	}
	mb, err := io.ReadAll(io.LimitReader(tr, maxManifest))
	if err != nil {
		return m, bad("%v", err)
	}
	if err := apiv1.Decode(mb, apiv1.SchemaBackupManifest, &m); err != nil {
		return m, err
	}
	want := map[string]apiv1.BackupFile{}
	for _, x := range m.Files {
		if !members[x.Path] {
			return m, bad("unexpected member %q in manifest", x.Path)
		}
		want[x.Path] = x
	}
	if _, ok := want[memberDB]; !ok {
		return m, bad("no database member")
	}
	if (m.Keys != nil) != (want[memberCAKey] != apiv1.BackupFile{}) || (m.ClusterCA != "") != (want[memberCACert] != apiv1.BackupFile{}) ||
		(m.Keys == nil && want[memberSecrets] != apiv1.BackupFile{}) {
		return m, bad("manifest keys and members disagree")
	}
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, bad("%v", err)
		}
		x, ok := want[hdr.Name]
		if !ok || seen[hdr.Name] || hdr.Typeflag != tar.TypeReg || hdr.Size != x.Size {
			return m, bad("unexpected member %q", hdr.Name)
		}
		seen[hdr.Name] = true
		dst := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(hdr.Name, "controller/")))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return m, apiv1.Wrap(apiv1.CodeInternal, err, "extract backup")
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return m, apiv1.Wrap(apiv1.CodeInternal, err, "extract backup")
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(tr, x.Size+1))
		if err == nil {
			err = out.Sync()
		}
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return m, bad("member %s: %v", hdr.Name, err)
		}
		if n != x.Size || "sha256:"+hex.EncodeToString(h.Sum(nil)) != x.SHA256 {
			return m, bad("member %s is damaged (digest mismatch)", hdr.Name)
		}
	}
	// Reading to the end checks the gzip CRC too.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return m, bad("%v", err)
	}
	for name := range want {
		if !seen[name] {
			return m, bad("member %s is missing", name)
		}
	}
	return m, nil
}

func fmtMigrations(ms []apiv1.SchemaMigration) string {
	s := make([]string, len(ms))
	for i, m := range ms {
		s[i] = m.String()
	}
	return strings.Join(s, ", ")
}

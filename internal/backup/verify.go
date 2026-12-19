package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	apiv1 "meridian/api/v1"
	"meridian/internal/enroll"
	"meridian/internal/store"
)

// Check is one restore-validation step.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Report is the result of validating an archive.
type Report struct {
	Archive  string               `json:"archive"`
	Manifest apiv1.BackupManifest `json:"manifest"`
	Checks   []Check              `json:"checks"`
	// Pending migrations this build applies when it first opens the
	// restored database.
	Pending      []apiv1.SchemaMigration `json:"pending,omitempty"`
	KeysIncluded bool                    `json:"keys_included"`
	KeysVerified bool                    `json:"keys_verified"`
	OK           bool                    `json:"ok"`
}

func (r *Report) add(name string, ok bool, format string, args ...any) {
	r.Checks = append(r.Checks, Check{Name: name, OK: ok, Detail: fmt.Sprintf(format, args...)})
}

// failure returns the first failed check as an error, or nil.
func (r *Report) failure() error {
	for _, c := range r.Checks {
		if !c.OK {
			return apiv1.Errorf(apiv1.CodeFailedPrecondition, "backup failed validation (%s): %s", c.Name, c.Detail).WithDetail("check", c.Name)
		}
	}
	return nil
}

// VerifyOptions configure Verify.
type VerifyOptions struct {
	// Passphrase, when set, also proves the CA key decrypts and matches
	// the CA certificate.
	Passphrase string
	// TempDir is where the archive is unpacked for checking (default: the
	// system temporary directory). It needs room for the database.
	TempDir string
}

// Verify validates an archive without restoring it: member digests, SQLite
// integrity, schema history against the manifest and this build, the CA
// certificate pin and (with the passphrase) the CA key. It returns the
// report and, when any check failed, a failed_precondition error.
func Verify(ctx context.Context, archive string, opts VerifyOptions) (*Report, error) {
	tmp, err := os.MkdirTemp(opts.TempDir, "meridian-verify-")
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "create verify directory")
	}
	defer os.RemoveAll(tmp)
	r, _, err := unpack(ctx, archive, tmp, opts.Passphrase)
	if err != nil {
		return r, err
	}
	return r, r.failure()
}

// unpack extracts archive into dir and validates it. On success it returns
// the decrypted CA key PEM when the archive carries keys and pass is set.
func unpack(ctx context.Context, archive, dir, pass string) (*Report, []byte, error) {
	r := &Report{Archive: archive}
	m, err := extract(ctx, archive, dir)
	r.Manifest = m
	if err != nil {
		return r, nil, err
	}
	r.add("archive", true, "%d members, digests match", len(m.Files)+1)
	r.KeysIncluded = m.Keys != nil

	st, err := store.Inspect(ctx, filepath.Join(dir, store.FileName))
	if err != nil {
		r.add("database", false, "%v", err)
		return r, nil, nil
	}
	r.add("database", st.Integrity == "ok", "integrity %s, schema version %d", st.Integrity, st.Version)
	sameHistory := st.Version == m.SchemaVersion && slices.Equal(st.Applied, m.Migrations)
	r.add("schema history", sameHistory, "database records %d migrations, manifest %d", len(st.Applied), len(m.Migrations))
	switch {
	case !st.Compatible():
		r.add("compatibility", false, "%s", strings.Join(st.Problems, "; "))
	case len(st.Pending) > 0:
		r.Pending = st.Pending
		r.add("compatibility", true, "this build (schema %d) applies %s on first start", st.Supported, fmtMigrations(st.Pending))
	default:
		r.add("compatibility", true, "schema %d matches this build", st.Version)
	}

	var keyPEM []byte
	if m.ClusterCA != "" {
		certPEM, err := os.ReadFile(filepath.Join(dir, caDir, enroll.CACertFile))
		var pin string
		if err == nil {
			if cert, perr := enroll.ParseCertificatePEM(certPEM); perr == nil && cert.IsCA {
				pin, _ = enroll.Fingerprint(cert.PublicKey)
			}
		}
		r.add("cluster CA", pin == m.ClusterCA, "certificate pin %s", m.ClusterCA)
		if k := m.Keys; k != nil {
			switch blob, err := os.ReadFile(filepath.Join(dir, caDir, enroll.CAKeyFile+".enc")); {
			case err != nil:
				r.add("CA key", false, "%v", err)
			case pass == "":
				r.add("CA key", true, "encrypted (%s, %d iterations); supply the passphrase to verify it", k.KDF, k.Iterations)
			default:
				pt, err := openKey(pass, k, blob, m.ClusterCA)
				if err == nil {
					_, err = enroll.ParseCA(pt, certPEM)
				}
				if err != nil {
					r.add("CA key", false, "%v", err)
				} else {
					keyPEM, r.KeysVerified = pt, true
					r.add("CA key", true, "decrypts and matches the CA certificate")
				}
			}
		} else {
			r.add("CA key", true, "not included; restore needs the same CA already in place")
		}
	} else {
		r.add("cluster CA", true, "none in backup (controller had not created one)")
	}
	r.OK = r.failure() == nil
	return r, keyPEM, nil
}

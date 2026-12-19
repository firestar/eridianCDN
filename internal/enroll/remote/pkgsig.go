package remote

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	apiv1 "meridian/api/v1"
)

// Signed agent packages. Next to every package <name> in package_dir lies
// <name>.sig: the base64 Ed25519 signature over
//
//	meridian.package/v1\n<name>\nsha256:<hex of the package>\n
//
// The name is signed too, so a valid signature cannot be moved to another
// package (an .rpm signature reused for a .msi). The controller checks the
// signature against controller.remote_enroll.trusted_keys before it
// connects to the target, and compares the hash the target computes over
// the uploaded file with the signed one before installing.

// SigSuffix is the detached signature file suffix.
const SigSuffix = ".sig"

// maxPackageSize bounds packages read from package_dir.
const maxPackageSize = 1 << 30

// signedPackage is a package that verified against a trusted key.
type signedPackage struct {
	Path   string
	Name   string
	Size   int64
	SHA256 string // "sha256:<hex>"
	Signer string // "sha256:<hex>" of the signing key
}

func (p *signedPackage) doc() *apiv1.RemotePackage {
	return &apiv1.RemotePackage{Name: p.Name, SHA256: p.SHA256, Signer: p.Signer}
}

func signedMessage(name, sum string) []byte {
	return []byte("meridian.package/v1\n" + name + "\n" + sum + "\n")
}

// KeyFingerprint identifies a signing key: "sha256:<hex>" of the raw key.
func KeyFingerprint(pub ed25519.PublicKey) string {
	s := sha256.Sum256(pub)
	return "sha256:" + hex.EncodeToString(s[:])
}

// HashFile returns "sha256:<hex>" and the size of the file at path.
func HashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxPackageSize+1))
	if err != nil {
		return "", 0, err
	}
	if n > maxPackageSize {
		return "", 0, fmt.Errorf("package %s exceeds %d bytes", filepath.Base(path), int64(maxPackageSize))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), n, nil
}

// SignPackage writes <path>.sig for the package at path. Used by
// tools/signpkg and tests; production keys stay with the release process.
func SignPackage(path string, key ed25519.PrivateKey) error {
	sum, _, err := HashFile(path)
	if err != nil {
		return err
	}
	sig := ed25519.Sign(key, signedMessage(filepath.Base(path), sum))
	return os.WriteFile(path+SigSuffix, []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644)
}

// VerifyPackageFile checks path against its .sig with one trusted key.
func VerifyPackageFile(path string, pub ed25519.PublicKey) error {
	_, err := verifyPackage(filepath.Dir(path), filepath.Base(path), []ed25519.PublicKey{pub})
	return err
}

// verifyPackage loads dir/name and checks its signature against trusted.
// Failures are permanent (failed_precondition): retrying cannot fix them.
func verifyPackage(dir, name string, trusted []ed25519.PublicKey) (*signedPackage, error) {
	if name == "" || filepath.Base(name) != name || strings.HasPrefix(name, ".") {
		return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "invalid package name %q", name))
	}
	path := filepath.Join(dir, name)
	raw, err := os.ReadFile(path + SigSuffix)
	if err != nil {
		return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "package %s has no readable signature %s%s", name, name, SigSuffix))
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "package signature %s%s is malformed", name, SigSuffix))
	}
	sum, size, err := HashFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "package %s not found in package_dir", name))
		}
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "read package")
	}
	msg := signedMessage(name, sum)
	for _, k := range trusted {
		if ed25519.Verify(k, msg, sig) {
			return &signedPackage{Path: path, Name: name, Size: size, SHA256: sum, Signer: KeyFingerprint(k)}, nil
		}
	}
	return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "package %s is not signed by a trusted key", name))
}

package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"os"
	"strings"
	"unicode/utf8"

	apiv1 "meridian/api/v1"
)

// EnvPassphrase supplies the backup passphrase without a command-line flag.
const EnvPassphrase = "MERIDIAN_BACKUP_PASSPHRASE"

// keyIterations is the PBKDF2 work factor for new archives (tests lower it).
var keyIterations = 600_000

// maxKeyIterations caps the PBKDF2 work factor accepted from an archive.
const maxKeyIterations = 10_000_000

// ErrWrongPassphrase is returned when the CA key does not decrypt.
var ErrWrongPassphrase = apiv1.NewError(apiv1.CodePermissionDenied, "cannot decrypt the cluster CA key: wrong passphrase or damaged archive")

// CheckPassphrase enforces the minimum passphrase length.
func CheckPassphrase(p string) error {
	if utf8.RuneCountInString(p) < apiv1.MinBackupPassphraseLen {
		return apiv1.Errorf(apiv1.CodeInvalidArgument, "backup passphrase must be at least %d characters", apiv1.MinBackupPassphraseLen).WithField("passphrase")
	}
	return nil
}

// ReadPassphrase returns the passphrase from file (when set) or
// $MERIDIAN_BACKUP_PASSPHRASE; trailing line endings are dropped. Empty
// means none was given.
func ReadPassphrase(file string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", apiv1.Wrap(apiv1.CodeInvalidArgument, err, "read passphrase file")
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	return os.Getenv(EnvPassphrase), nil
}

// keyAAD binds the sealed key to the cluster it belongs to.
func keyAAD(clusterCA string) []byte { return []byte("meridian.backup_key/v1\x00" + clusterCA) }

func deriveGCM(pass string, salt []byte, iter int) (cipher.AEAD, error) {
	k, err := pbkdf2.Key(sha256.New, pass, salt, iter, 32)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "derive backup key")
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "backup cipher")
	}
	return cipher.NewGCM(block)
}

// sealKey encrypts the CA key PEM; the result is nonce || ciphertext.
func sealKey(pass string, keyPEM []byte, clusterCA string) (*apiv1.KeyProtection, []byte, error) {
	if err := CheckPassphrase(pass); err != nil {
		return nil, nil, err
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	gcm, err := deriveGCM(pass, salt, keyIterations)
	if err != nil {
		return nil, nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	out := gcm.Seal(nonce, nonce, keyPEM, keyAAD(clusterCA))
	return &apiv1.KeyProtection{
		KDF: apiv1.KeyKDFPBKDF2SHA256, Iterations: keyIterations,
		Salt: base64.StdEncoding.EncodeToString(salt), Cipher: apiv1.KeyCipherAES256GCM,
	}, out, nil
}

// openKey decrypts a sealed CA key.
func openKey(pass string, kp *apiv1.KeyProtection, blob []byte, clusterCA string) ([]byte, error) {
	// The work factor comes from an unauthenticated manifest: bound it so a
	// crafted archive cannot stall verify/restore indefinitely.
	if kp.Iterations > maxKeyIterations {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "backup key work factor %d exceeds %d", kp.Iterations, maxKeyIterations).WithField("keys")
	}
	salt, err := base64.StdEncoding.DecodeString(kp.Salt)
	if err != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "backup key salt is malformed")
	}
	gcm, err := deriveGCM(pass, salt, kp.Iterations)
	if err != nil {
		return nil, err
	}
	if len(blob) < gcm.NonceSize()+gcm.Overhead() {
		return nil, ErrWrongPassphrase
	}
	n := gcm.NonceSize()
	pt, err := gcm.Open(nil, blob[:n], blob[n:], keyAAD(clusterCA))
	if err != nil {
		return nil, ErrWrongPassphrase
	}
	return pt, nil
}

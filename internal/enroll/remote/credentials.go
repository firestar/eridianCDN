package remote

import (
	"bytes"
	"os"
	"runtime"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// maxSecretFile bounds credential files.
const maxSecretFile = 64 << 10

// readSecret reads a credential file. On Unix the file must not be
// readable or writable by group or others: a world-readable key would let
// any local user impersonate Eridian on the targets.
func readSecret(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file %s is not readable", path))
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxSecretFile {
		return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file %s must be a regular file under 64 KiB", path))
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file %s must be accessible only by its owner (chmod 600)", path))
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file %s is not readable", path))
	}
	return b, nil
}

// readPassword reads a password file, dropping one trailing newline.
func readPassword(path string) (string, error) {
	b, err := readSecret(path)
	if err != nil {
		return "", err
	}
	b = bytes.TrimSuffix(b, []byte("\n"))
	b = bytes.TrimSuffix(b, []byte("\r"))
	return string(b), nil
}

// secretOr returns mem (stored credential material, card ST2) or reads
// file.
func secretOr(mem []byte, file string) ([]byte, error) {
	if len(mem) > 0 {
		return mem, nil
	}
	return readSecret(file)
}

// passwordOr returns mem or reads the password file.
func passwordOr(mem, file string) (string, error) {
	if mem != "" {
		return mem, nil
	}
	return readPassword(file)
}

// checkCredentialFiles validates the referenced files before connecting.
func checkCredentialFiles(c *config.RemoteCredential) error {
	for _, p := range []string{c.KeyFile, c.PassphraseFile, c.PasswordFile} {
		if p == "" {
			continue
		}
		if _, err := readSecret(p); err != nil {
			return err
		}
	}
	return nil
}

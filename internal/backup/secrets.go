package backup

import (
	"encoding/json"
	"path/filepath"

	apiv1 "eridian/api/v1"
	"eridian/internal/secrets"
)

// Stored credentials (internal/secrets, v25) live in
// <data_dir>/controller/secrets: the master key and per-entry files sealed
// with it. Full archives carry both as one member sealed with the backup
// passphrase (next to the sealed CA key); archives without keys leave them
// out, and restoring such an archive keeps what is already in place.
const memberSecrets = "controller/secrets.enc"

// secretsBundle is the plaintext of the sealed member.
type secretsBundle struct {
	Key   []byte            `json:"key"`
	Files map[string][]byte `json:"files"` // "<id>.sec" -> sealed file
}

func secretsAAD(clusterCA string) []byte {
	return []byte("eridian.backup_secrets/v1\x00" + clusterCA)
}

// readSecrets returns the bundle of a controller directory (nil when
// nothing is stored).
func readSecrets(ctrl string) (*secretsBundle, error) {
	key, files, err := secrets.Bundle(filepath.Join(ctrl, secrets.DirName))
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeInternal, err, "read stored credentials")
	}
	if key == nil {
		return nil, nil
	}
	return &secretsBundle{Key: key, Files: files}, nil
}

func decodeSecrets(pt []byte) (*secretsBundle, error) {
	var b secretsBundle
	if err := json.Unmarshal(pt, &b); err != nil || len(b.Key) != 32 {
		return nil, apiv1.NewError(apiv1.CodeFailedPrecondition, "sealed stored credentials are malformed")
	}
	return &b, nil
}

func installSecrets(ctrl string, b *secretsBundle) error {
	if err := secrets.Install(filepath.Join(ctrl, secrets.DirName), b.Key, b.Files); err != nil {
		return apiv1.Wrap(apiv1.CodeInternal, err, "restore stored credentials")
	}
	return nil
}

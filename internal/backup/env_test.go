package backup

import "testing"

// The passphrase comes from ERIDIAN_BACKUP_PASSPHRASE only.
func TestReadPassphraseEnvironment(t *testing.T) {
	if EnvPassphrase != "ERIDIAN_BACKUP_PASSPHRASE" {
		t.Fatalf("EnvPassphrase = %q", EnvPassphrase)
	}
	t.Setenv("ERIDIAN_BACKUP_PASSPHRASE", "canonical passphrase")
	if p, err := ReadPassphrase(""); err != nil || p != "canonical passphrase" {
		t.Fatalf("canonical variable: %q, %v", p, err)
	}
}

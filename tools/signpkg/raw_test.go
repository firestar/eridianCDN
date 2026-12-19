package main

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"testing"
)

func TestSignRaw(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "signing.key")
	f := filepath.Join(dir, "SHA256SUMS")
	if err := os.WriteFile(f, []byte("abc  x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	defer func() { os.Stdout = stdout }()
	_, w, _ := os.Pipe()
	os.Stdout = w
	if err := run([]string{"genkey", "-out", key}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"sign-raw", "-key", key, f}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	priv, err := loadKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := os.ReadFile(f + RawSigSuffix)
	if err != nil {
		t.Fatal(err)
	}
	pub := priv.Public().(ed25519.PublicKey)
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, []byte("abc  x\n"), sig) {
		t.Fatal("raw signature does not verify over the file bytes")
	}
	if ed25519.Verify(pub, []byte("tampered"), sig) {
		t.Fatal("raw signature verified other bytes")
	}
}

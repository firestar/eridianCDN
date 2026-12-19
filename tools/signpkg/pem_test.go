package main

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestPubPEM(t *testing.T) {
	key := filepath.Join(t.TempDir(), "signing.key")
	stdout := os.Stdout
	defer func() { os.Stdout = stdout }()
	_, w, _ := os.Pipe()
	os.Stdout = w
	if err := run([]string{"genkey", "-out", key}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := run([]string{"pub", "-key", key, "-pem"})
	w.Close()
	os.Stdout = stdout
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(r)
	blk, _ := pem.Decode(out)
	if blk == nil || blk.Type != "PUBLIC KEY" {
		t.Fatalf("not a PUBLIC KEY PEM: %q", out)
	}
	pub, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := loadKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if !pub.(ed25519.PublicKey).Equal(priv.Public()) {
		t.Fatal("PEM public key does not match the private key")
	}
}

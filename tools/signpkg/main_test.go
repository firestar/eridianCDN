package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGenkeySignVerify(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "signing.key")
	pkg := filepath.Join(dir, "meridian_1.0.0_amd64.deb")
	if err := os.WriteFile(pkg, []byte("package"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Capture the printed public key.
	r, w, _ := os.Pipe()
	stdout := os.Stdout
	os.Stdout = w
	err := run([]string{"genkey", "-out", key})
	w.Close()
	os.Stdout = stdout
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 256)
	n, _ := r.Read(buf)
	pub := string(buf[:n-1])
	if fi, err := os.Stat(key); err != nil || fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("key file: %v %v", fi, err)
	}
	// pub re-derives the same trusted_keys entry from the key file.
	r2, w2, _ := os.Pipe()
	os.Stdout = w2
	err = run([]string{"pub", "-key", key})
	w2.Close()
	os.Stdout = stdout
	if err != nil {
		t.Fatal(err)
	}
	n2, _ := r2.Read(buf)
	if got := string(buf[:n2-1]); got != pub {
		t.Fatalf("pub = %q, want %q", got, pub)
	}
	if err := run([]string{"sign", "-key", key, pkg}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify", "-pub", pub, pkg}); err != nil {
		t.Fatalf("verify %s: %v", pub, err)
	}
	if err := os.WriteFile(pkg, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify", "-pub", pub, pkg}); err == nil {
		t.Fatal("tampered package verified")
	}
	if err := run([]string{"genkey", "-out", key}); err == nil {
		t.Fatal("overwrote an existing key")
	}
}

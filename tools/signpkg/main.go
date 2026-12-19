// Command signpkg creates Ed25519 package-signing keys and detached
// signatures (<package>.sig) for Meridian-initiated enrollment
// (controller.remote_enroll.package_dir / trusted_keys).
//
//	go run ./tools/signpkg genkey -out signing.key      # prints the trusted_keys entry
//	go run ./tools/signpkg pub -key signing.key         # prints it again
//	go run ./tools/signpkg sign -key signing.key PKG... # writes PKG.sig
//	go run ./tools/signpkg verify -pub ed25519:... PKG
//
// Use throwaway keys for tests; release keys belong to the release
// signing process (docs/release.md).
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"meridian/internal/config"
	"meridian/internal/enroll/remote"
)

const pemType = "MERIDIAN PACKAGE SIGNING KEY"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "signpkg:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: signpkg genkey|pub|sign|verify ...")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "genkey":
		out := fs.String("out", "", "private key file to create (0600)")
		if err := fs.Parse(args[1:]); err != nil || *out == "" {
			return errors.New("genkey -out FILE")
		}
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := pem.Encode(f, &pem.Block{Type: pemType, Bytes: priv.Seed()}); err != nil {
			return err
		}
		fmt.Println("ed25519:" + base64.StdEncoding.EncodeToString(pub))
		return nil
	case "pub":
		keyFile := fs.String("key", "", "private key file")
		if err := fs.Parse(args[1:]); err != nil || *keyFile == "" || fs.NArg() != 0 {
			return errors.New("pub -key FILE")
		}
		key, err := loadKey(*keyFile)
		if err != nil {
			return err
		}
		fmt.Println("ed25519:" + base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		return nil
	case "sign":
		keyFile := fs.String("key", "", "private key file")
		if err := fs.Parse(args[1:]); err != nil || *keyFile == "" || fs.NArg() == 0 {
			return errors.New("sign -key FILE PACKAGE...")
		}
		key, err := loadKey(*keyFile)
		if err != nil {
			return err
		}
		for _, p := range fs.Args() {
			if err := remote.SignPackage(p, key); err != nil {
				return err
			}
			fmt.Println("signed", filepath.Base(p))
		}
		return nil
	case "verify":
		pubArg := fs.String("pub", "", "trusted key ed25519:<base64>")
		if err := fs.Parse(args[1:]); err != nil || *pubArg == "" || fs.NArg() != 1 {
			return errors.New("verify -pub ed25519:... PACKAGE")
		}
		pub, err := config.ParseTrustedKey(*pubArg)
		if err != nil {
			return err
		}
		return remote.VerifyPackageFile(fs.Arg(0), pub)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func loadKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != pemType || len(blk.Bytes) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s is not a package signing key", path)
	}
	return ed25519.NewKeyFromSeed(blk.Bytes), nil
}

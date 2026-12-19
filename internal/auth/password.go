package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	apiv1 "meridian/api/v1"
)

// Password hashes are PBKDF2-HMAC-SHA256 (standard library, FIPS 140
// approved; keeps the build free of extra dependencies) encoded as
//
//	pbkdf2-sha256$<iterations>$<salt b64>$<key b64>
//
// with a random 16-byte salt and 32-byte key. The parameters travel with the
// hash, so raising DefaultIterations later rehashes on next sign-in.
const (
	hashScheme        = "pbkdf2-sha256"
	DefaultIterations = 600_000 // OWASP 2023 guidance for PBKDF2-HMAC-SHA256
	minIterations     = 1_000   // test hashers only; production never goes below the default
	maxIterations     = 10_000_000
	saltLen           = 16
	keyLen            = 32
)

var b64 = base64.RawStdEncoding

// Hasher hashes and verifies passwords. The zero value uses
// DefaultIterations.
type Hasher struct {
	Iterations int
}

func (h Hasher) iterations() int {
	if h.Iterations <= 0 {
		return DefaultIterations
	}
	return h.Iterations
}

// Hash returns the encoded hash of password with a fresh random salt.
func (h Hasher) Hash(password string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "generate password salt")
	}
	iter := h.iterations()
	key, err := pbkdf2.Key(sha256.New, password, salt, iter, keyLen)
	if err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "hash password")
	}
	return hashScheme + "$" + strconv.Itoa(iter) + "$" + b64.EncodeToString(salt) + "$" + b64.EncodeToString(key), nil
}

// Verify reports whether password matches encoded, and whether encoded uses
// weaker parameters than h and should be replaced. A malformed hash is an
// error, never a match.
func (h Hasher) Verify(encoded, password string) (ok, rehash bool, err error) {
	iter, salt, want, err := parseHash(encoded)
	if err != nil {
		return false, false, err
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	if err != nil {
		return false, false, apiv1.Wrap(apiv1.CodeInternal, err, "hash password")
	}
	ok = subtle.ConstantTimeCompare(got, want) == 1
	return ok, ok && iter < h.iterations(), nil
}

func parseHash(encoded string) (iter int, salt, key []byte, err error) {
	bad := apiv1.NewError(apiv1.CodeInternal, "stored password hash is malformed")
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != hashScheme {
		return 0, nil, nil, bad
	}
	iter, err = strconv.Atoi(parts[1])
	if err != nil || iter < minIterations || iter > maxIterations {
		return 0, nil, nil, bad
	}
	salt, err = b64.DecodeString(parts[2])
	if err != nil || len(salt) < saltLen {
		return 0, nil, nil, bad
	}
	key, err = b64.DecodeString(parts[3])
	if err != nil || len(key) != keyLen {
		return 0, nil, nil, bad
	}
	return iter, salt, key, nil
}

// String hides the parameters from accidental logging.
func (h Hasher) String() string { return fmt.Sprintf("%s(%d)", hashScheme, h.iterations()) }

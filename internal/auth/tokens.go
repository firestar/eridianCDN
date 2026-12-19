package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"

	apiv1 "meridian/api/v1"
)

// newToken returns 256 random bits, base64url without padding. Used for
// session cookies and bootstrap tokens; only their SHA-256 is stored.
func newToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "generate token")
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// tokenHash is the stored form of a token. The token has full entropy, so a
// plain SHA-256 is enough to make a leaked database useless for sign-in.
func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// sameHash compares two stored hashes in constant time.
func sameHash(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// csrfToken derives a session's CSRF token from its secret cookie value. It
// needs no storage, changes with every session and cannot be computed by
// anyone who cannot read the HttpOnly cookie.
func csrfToken(sessionToken string) string {
	m := hmac.New(sha256.New, []byte(sessionToken))
	m.Write([]byte("meridian.csrf.v1"))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func validCSRF(sessionToken, presented string) bool {
	want := csrfToken(sessionToken)
	return len(presented) == len(want) && subtle.ConstantTimeCompare([]byte(presented), []byte(want)) == 1
}

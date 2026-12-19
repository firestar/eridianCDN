package mcpremote_test

import (
	"crypto/sha256"
	"encoding/base64"
)

func b64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func sha256Sum(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

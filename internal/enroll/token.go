package enroll

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"

	apiv1 "meridian/api/v1"
)

// Invitation tokens look like
//
//	mrdn1.<43 base64url chars: 256-bit secret>.<64 hex: CA key SHA-256>
//
// The secret authorizes one enrollment; only its SHA-256 is stored. The CA
// pin lets the agent authenticate the controller before it has the CA
// certificate (trust on first use is never needed).
const tokenPrefix = "mrdn1"

// Token is a parsed invitation token.
type Token struct {
	Secret string
	CAPin  string // "sha256:<hex>"
}

// String renders the token for the operator.
func (t Token) String() string {
	return tokenPrefix + "." + t.Secret + "." + strings.TrimPrefix(t.CAPin, "sha256:")
}

// ParseToken parses an invitation token. Errors never echo the token.
func ParseToken(s string) (Token, error) {
	parts := strings.Split(strings.TrimSpace(s), ".")
	bad := apiv1.NewError(apiv1.CodeInvalidArgument, "malformed invitation token (want mrdn1.<secret>.<ca fingerprint>)").WithField("token")
	if len(parts) != 3 || parts[0] != tokenPrefix || len(parts[1]) != 43 {
		return Token{}, bad
	}
	if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err != nil || len(b) != 32 {
		return Token{}, bad
	}
	pin := apiv1.NormalizeFingerprint(parts[2])
	if pin == "" || pin != "sha256:"+parts[2] {
		return Token{}, bad
	}
	return Token{Secret: parts[1], CAPin: pin}, nil
}

func newSecret() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "generate token")
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// secretHash is the stored form of an invitation secret. The secret has
// full entropy, so a plain SHA-256 makes a leaked database useless.
func secretHash(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

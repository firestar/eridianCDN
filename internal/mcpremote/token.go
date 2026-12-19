package mcpremote

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Access tokens are JWTs (RFC 9068 profile, "typ": "at+jwt") signed with
// ES256 by a key kept in the controller database. They are bound to the
// MCP resource (aud) and to a grant (jti): a token is only accepted while
// its signature, issuer, audience and expiry check out AND the grant is
// unrevoked, unexpired and its user active. Refresh tokens and
// authorization codes are opaque random strings; only their SHA-256 is
// kept.

// Token prefixes make leaked secrets recognisable.
const (
	refreshPrefix = "erdr1_"
	codePrefix    = "erdc1_"
)

// accessClaims are the JWT claims of an access token.
type accessClaims struct {
	Issuer   string   `json:"iss"`
	Audience audience `json:"aud"`
	Subject  string   `json:"sub"` // user ID
	ClientID string   `json:"client_id"`
	Scope    string   `json:"scope"`
	ID       string   `json:"jti"` // grant ID
	IssuedAt int64    `json:"iat"`
	Expires  int64    `json:"exp"`
}

// audience decodes "aud" as a string or a list.
type audience []string

func (a audience) MarshalJSON() ([]byte, error) {
	if len(a) == 1 {
		return json.Marshal(a[0])
	}
	return json.Marshal([]string(a))
}

func (a *audience) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*a = audience{s}
		return nil
	}
	var l []string
	if err := json.Unmarshal(b, &l); err != nil {
		return err
	}
	*a = l
	return nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

var b64 = base64.RawURLEncoding

// errToken is every access token rejection: the reason is logged at
// debug level, never sent (it would help forging).
var errToken = errors.New("invalid access token")

// keyring holds the signing key and the keys tokens are verified with.
type keyring struct {
	mu     sync.Mutex
	kid    string
	signer *ecdsa.PrivateKey
	public map[string]*ecdsa.PublicKey
}

// load reads the keys, creating the first one when none exists.
func (k *keyring) load(ctx context.Context, st *store.Store, now time.Time) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.signer != nil {
		return nil
	}
	pub := map[string]*ecdsa.PublicKey{}
	var (
		newest    string
		newestKey *ecdsa.PrivateKey
	)
	read := func(r *store.ReadTx) error {
		rows, err := r.Query(`SELECT kid, private_key FROM mcp_oauth_keys ORDER BY created_at`)
		if err != nil {
			return store.DBError(ctx, err, "read MCP signing keys")
		}
		defer rows.Close()
		for rows.Next() {
			var kid, enc string
			if err := rows.Scan(&kid, &enc); err != nil {
				return store.DBError(ctx, err, "read MCP signing keys")
			}
			der, err := base64.StdEncoding.DecodeString(enc)
			if err != nil {
				return apiv1.Wrap(apiv1.CodeInternal, err, "decode MCP signing key")
			}
			key, err := x509.ParsePKCS8PrivateKey(der)
			ec, ok := key.(*ecdsa.PrivateKey)
			if err != nil || !ok || ec.Curve != elliptic.P256() {
				return apiv1.NewError(apiv1.CodeInternal, "MCP signing key "+kid+" is not a P-256 key")
			}
			pub[kid] = &ec.PublicKey
			newest, newestKey = kid, ec
		}
		return rows.Err()
	}
	if err := st.View(ctx, read); err != nil {
		return err
	}
	if newestKey == nil {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "generate MCP signing key")
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return apiv1.Wrap(apiv1.CodeInternal, err, "encode MCP signing key")
		}
		kid := keyID(&key.PublicKey)
		err = st.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.Exec(`INSERT OR IGNORE INTO mcp_oauth_keys (kid, private_key, created_at) VALUES (?, ?, ?)`,
				kid, base64.StdEncoding.EncodeToString(der), store.Nanos(now))
			return err
		})
		if err != nil {
			return store.DBError(ctx, err, "store MCP signing key")
		}
		pub[kid] = &key.PublicKey
		newest, newestKey = kid, key
	}
	k.kid, k.signer, k.public = newest, newestKey, pub
	return nil
}

func keyID(pub *ecdsa.PublicKey) string {
	der, _ := x509.MarshalPKIXPublicKey(pub)
	h := sha256.Sum256(der)
	return b64.EncodeToString(h[:12])
}

// sign returns a signed access token for c.
func (k *keyring) sign(c accessClaims) (string, error) {
	k.mu.Lock()
	kid, key := k.kid, k.signer
	k.mu.Unlock()
	if key == nil {
		return "", apiv1.NewError(apiv1.CodeUnavailable, "MCP signing key not loaded")
	}
	h, _ := json.Marshal(jwtHeader{Alg: "ES256", Typ: "at+jwt", Kid: kid})
	p, err := json.Marshal(c)
	if err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "encode token")
	}
	input := b64.EncodeToString(h) + "." + b64.EncodeToString(p)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "sign token")
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + b64.EncodeToString(sig), nil
}

// verify checks the signature, header, issuer, audience and expiry of an
// access token and returns its claims. Grant checks are the caller's.
func (k *keyring) verify(tok, issuer, resource string, now time.Time) (accessClaims, error) {
	var c accessClaims
	if len(tok) > 4096 || strings.Count(tok, ".") != 2 {
		return c, errToken
	}
	parts := strings.Split(tok, ".")
	hb, err1 := b64.DecodeString(parts[0])
	pb, err2 := b64.DecodeString(parts[1])
	sig, err3 := b64.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || len(sig) != 64 {
		return c, errToken
	}
	var h jwtHeader
	if json.Unmarshal(hb, &h) != nil || h.Alg != "ES256" || h.Typ != "at+jwt" {
		return c, errToken
	}
	k.mu.Lock()
	pub := k.public[h.Kid]
	k.mu.Unlock()
	if pub == nil {
		return c, errToken
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return c, errToken
	}
	if json.Unmarshal(pb, &c) != nil {
		return c, errToken
	}
	switch {
	case c.Issuer != issuer:
	case !slices.Contains(c.Audience, resource):
	case c.Expires == 0 || !now.Before(time.Unix(c.Expires, 0)):
	case c.IssuedAt > now.Add(time.Minute).Unix():
	case apiv1.ValidateID(c.ID, apiv1.PrefixMCPGrant) != nil, apiv1.ValidateID(c.Subject, apiv1.PrefixUser) != nil, c.ClientID == "":
	default:
		return c, nil
	}
	return c, errToken
}

// jwks returns the public keys as a JSON Web Key Set.
func (k *keyring) jwks() map[string]any {
	k.mu.Lock()
	defer k.mu.Unlock()
	keys := []map[string]string{}
	for kid, pub := range k.public {
		x := make([]byte, 32)
		y := make([]byte, 32)
		pub.X.FillBytes(x)
		pub.Y.FillBytes(y)
		keys = append(keys, map[string]string{"kty": "EC", "crv": "P-256", "use": "sig", "alg": "ES256", "kid": kid,
			"x": b64.EncodeToString(x), "y": b64.EncodeToString(y)})
	}
	return map[string]any{"keys": keys}
}

// newSecret returns prefix + 256 random bits (base64url).
func newSecret(prefix string) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "generate token")
	}
	return prefix + b64.EncodeToString(b[:]), nil
}

// hashSecret is the stored form of a refresh token or code.
func hashSecret(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// pkceS256 is the S256 code challenge of verifier.
func pkceS256(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return b64.EncodeToString(h[:])
}

// validVerifier checks an RFC 7636 code verifier or challenge: 43-128 of
// A-Z a-z 0-9 - . _ ~.
func validVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, c := range v {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~') {
			return false
		}
	}
	return true
}

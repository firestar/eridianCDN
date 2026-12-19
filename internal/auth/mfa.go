package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/store"
)

// TOTP (RFC 6238): HMAC-SHA1, 6 digits, 30 s steps, ±1 step of clock skew.
// SHA1 and these parameters are what every authenticator app supports.
const (
	totpDigits   = 6
	totpPeriod   = 30
	totpSkew     = 1
	secretLen    = 20 // 160-bit seed, RFC 4226 recommendation
	recoveryN    = 10
	recoveryLen  = 10 // base32 characters (50 bits), shown as xxxxx-xxxxx
	mfaIssuer    = "Meridian"
	totpAlgoName = "SHA1"
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// hotp computes RFC 4226 HOTP for counter.
func hotp(key []byte, counter uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, v%1_000_000)
}

func totpStep(t time.Time) int64 { return t.Unix() / totpPeriod }

// verifyTOTP checks code against secret (base32) around now and returns the
// matched step. Steps at or below lastStep are refused (replay).
func verifyTOTP(secret, code string, now time.Time, lastStep int64) (int64, bool) {
	key, err := totpEncoding.DecodeString(secret)
	if err != nil || len(code) != totpDigits {
		return 0, false
	}
	cur := totpStep(now)
	for d := int64(-totpSkew); d <= totpSkew; d++ {
		step := cur + d
		if step <= lastStep || step < 0 {
			continue
		}
		if hmac.Equal([]byte(hotp(key, uint64(step))), []byte(code)) {
			return step, true
		}
	}
	return 0, false
}

func newTOTPSecret() (string, error) {
	var b [secretLen]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", apiv1.Wrap(apiv1.CodeInternal, err, "generate MFA secret")
	}
	return totpEncoding.EncodeToString(b[:]), nil
}

func otpauthURI(secret, email string) string {
	label := url.PathEscape(mfaIssuer + ":" + email)
	q := url.Values{"secret": {secret}, "issuer": {mfaIssuer}, "algorithm": {totpAlgoName},
		"digits": {fmt.Sprint(totpDigits)}, "period": {fmt.Sprint(totpPeriod)}}
	return "otpauth://totp/" + label + "?" + q.Encode()
}

const recoveryAlphabet = "abcdefghjkmnpqrstuvwxyz23456789" // no 0/o, 1/l/i

// newRecoveryCodes returns n display codes.
func newRecoveryCodes() ([]string, error) {
	out := make([]string, recoveryN)
	buf := make([]byte, recoveryLen)
	for i := range out {
		if _, err := rand.Read(buf); err != nil {
			return nil, apiv1.Wrap(apiv1.CodeInternal, err, "generate recovery codes")
		}
		var sb strings.Builder
		for j, b := range buf {
			if j == recoveryLen/2 {
				sb.WriteByte('-')
			}
			// 256 % 31 bias is ~1.6%: negligible for 50-bit single-use codes.
			sb.WriteByte(recoveryAlphabet[int(b)%len(recoveryAlphabet)])
		}
		out[i] = sb.String()
	}
	return out, nil
}

// normalizeRecovery drops separators and case so "ABCDE-FGHJK", "abcde fghjk"
// and "abcdefghjk" match.
func normalizeRecovery(code string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(code) {
		if r == '-' || r == ' ' {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func recoveryHash(code string) string {
	h := sha256.Sum256([]byte("meridian.recovery.v1\x00" + normalizeRecovery(code)))
	return hex.EncodeToString(h[:])
}

func isTOTPShaped(code string) bool {
	if len(code) != totpDigits {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

// mfaRow is a user's TOTP state.
type mfaRow struct {
	secret    string
	enabledAt time.Time
	lastStep  int64
}

func readMFA(r *store.ReadTx, userID string) (mfaRow, bool, error) {
	var (
		m       mfaRow
		enabled int64
	)
	err := r.QueryRow(`SELECT secret, enabled_at, last_step FROM auth_mfa WHERE user_id = ?`, userID).Scan(&m.secret, &enabled, &m.lastStep)
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	if err != nil {
		return m, false, store.DBError(r.Context(), err, "read MFA state")
	}
	m.enabledAt = store.FromNanos(enabled)
	return m, true, nil
}

// mfaEnabled reports whether userID must present a second factor.
func mfaEnabled(r *store.ReadTx, userID string) (bool, error) {
	m, ok, err := readMFA(r, userID)
	return ok && !m.enabledAt.IsZero(), err
}

var errBadMFACode = apiv1.NewError(apiv1.CodeUnauthenticated, "authentication code is incorrect or already used").WithField("code")

// useSecondFactor consumes a TOTP code (advancing last_step) or an unused
// recovery code for userID inside tx. It returns "totp" or "recovery".
func useSecondFactor(tx *store.Tx, userID, code string) (string, error) {
	code = strings.TrimSpace(code)
	m, ok, err := readMFA(&tx.ReadTx, userID)
	if err != nil {
		return "", err
	}
	if !ok || m.enabledAt.IsZero() {
		return "", apiv1.NewError(apiv1.CodeFailedPrecondition, "multi-factor authentication is not enabled")
	}
	if c := strings.ReplaceAll(code, " ", ""); isTOTPShaped(c) {
		step, ok := verifyTOTP(m.secret, c, tx.Now(), m.lastStep)
		if !ok {
			return "", errBadMFACode
		}
		if _, err := tx.Exec(`UPDATE auth_mfa SET last_step = ?, updated_at = ? WHERE user_id = ?`, step, store.Nanos(tx.Now()), userID); err != nil {
			return "", err
		}
		return "totp", nil
	}
	if code == "" || len(normalizeRecovery(code)) != recoveryLen {
		return "", errBadMFACode
	}
	n, err := tx.Exec(`UPDATE auth_recovery_codes SET used_at = ? WHERE user_id = ? AND code_hash = ? AND used_at = 0`,
		store.Nanos(tx.Now()), userID, recoveryHash(code))
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", errBadMFACode
	}
	return "recovery", nil
}

// replaceRecoveryCodes stores a fresh set for userID and returns it.
func replaceRecoveryCodes(tx *store.Tx, userID string) ([]string, error) {
	codes, err := newRecoveryCodes()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM auth_recovery_codes WHERE user_id = ?`, userID); err != nil {
		return nil, err
	}
	for _, c := range codes {
		if _, err := tx.Exec(`INSERT INTO auth_recovery_codes (user_id, code_hash, created_at) VALUES (?, ?, ?)`,
			userID, recoveryHash(c), store.Nanos(tx.Now())); err != nil {
			return nil, err
		}
	}
	return codes, nil
}

func clearMFA(tx *store.Tx, userID string) error {
	if _, err := tx.Exec(`DELETE FROM auth_mfa WHERE user_id = ?`, userID); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM auth_recovery_codes WHERE user_id = ?`, userID)
	return err
}

func recoveryRemaining(r *store.ReadTx, userID string) (int, error) {
	var n int
	if err := r.QueryRow(`SELECT count(*) FROM auth_recovery_codes WHERE user_id = ? AND used_at = 0`, userID).Scan(&n); err != nil {
		return 0, store.DBError(r.Context(), err, "count recovery codes")
	}
	return n, nil
}

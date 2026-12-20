package auth

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// Self-service account management (card 20): profile, password, MFA.

var errBadPassword = apiv1.NewError(apiv1.CodePermissionDenied, "current password is incorrect").WithField("current_password")

// checkPassword verifies p's current password under the sign-in throttle.
func (s *Service) checkPassword(ctx context.Context, p *Principal, password string, c ClientInfo) error {
	key := "acct:" + c.IP + "|" + p.User.Email
	if err := s.throttle(c.IP, p.User.Email); err != nil {
		return err
	}
	st, err := s.Store()
	if err != nil {
		return err
	}
	var stored string
	err = st.View(ctx, func(r *store.ReadTx) error {
		err := r.QueryRow(`SELECT password_hash FROM auth_credentials WHERE user_id = ?`, p.User.ID).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			stored = s.dummy
			return nil
		}
		return store.DBError(ctx, err, "read credentials")
	})
	if err != nil {
		return err
	}
	if err := s.acquire(ctx); err != nil {
		return err
	}
	ok, _, verr := s.opts.Hasher.Verify(stored, password)
	s.release()
	if !ok || verr != nil {
		s.ipLim.fail("ip:" + c.IP)
		s.acctLim.fail(key)
		s.audit(ctx, event("user.reauth_failed", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceUser, ID: p.User.ID},
			c.data(map[string]any{"factor": "password"})))
		return errBadPassword
	}
	return nil
}

// FactorSecretWriteGrant is the re-authentication factor reported when an
// API credential (or remote MCP grant) holding credentials.secret_write
// writes secret material: the owner confirmed with password (+MFA) when
// issuing it with that grant.
const FactorSecretWriteGrant = "grant:" + string(PermCredentialSecretWrite)

// Reauthenticate confirms the signed-in browser user before a sensitive
// write (stored credentials, v25): the current password under the sign-in
// throttle and, when MFA is on, a fresh TOTP or recovery code (consumed).
// API-credential (bearer) callers cannot type a password: they pass when
// the credential holds credentials.secret_write (and the owner may hold
// it now), with no password or code in the request; otherwise they are
// refused. It returns the factor used.
func (s *Service) Reauthenticate(ctx context.Context, p *Principal, password, code string, c ClientInfo) (string, error) {
	if p == nil {
		return "", apiv1.NewError(apiv1.CodeUnauthenticated, "sign in first")
	}
	if p.Bearer() {
		return reauthBearer(p, password, code)
	}
	if password == "" {
		return "", apiv1.NewError(apiv1.CodeInvalidArgument, "enter your current password to confirm").WithField("password")
	}
	if err := s.checkPassword(ctx, p, password, c); err != nil {
		if errors.Is(err, errBadPassword) {
			return "", apiv1.NewError(apiv1.CodePermissionDenied, "current password is incorrect").WithField("password")
		}
		return "", err
	}
	st, err := s.Store()
	if err != nil {
		return "", err
	}
	var factor string
	err = st.Update(ctx, func(tx *store.Tx) error {
		var err error
		factor, err = s.reauth(tx, p, code, c)
		return err
	})
	return factor, err
}

// errSecretWriteGrant refuses a bearer caller without the grant.
var errSecretWriteGrant = apiv1.NewError(apiv1.CodePermissionDenied,
	"writing secret material needs a fresh password in the console, or an API credential granted "+
		string(PermCredentialSecretWrite)).WithDetail("permission", string(PermCredentialSecretWrite)).
	WithDetail("reason", "reauth_required")

// reauthBearer is Reauthenticate for API credentials and MCP grants.
func reauthBearer(p *Principal, password, code string) (string, error) {
	if password != "" || code != "" {
		return "", apiv1.NewError(apiv1.CodeInvalidArgument,
			"API credentials never send a password or MFA code; grant the credential "+string(PermCredentialSecretWrite)+" instead").
			WithField("password")
	}
	if !p.Can(PermCredentialSecretWrite) {
		return "", errSecretWriteGrant
	}
	return FactorSecretWriteGrant, nil
}

// secondFactor consumes code for p inside tx, throttling failures.
func (s *Service) secondFactor(tx *store.Tx, p *Principal, code string, c ClientInfo) (string, error) {
	method, err := useSecondFactor(tx, p.User.ID, code)
	if apiv1.CodeOf(err) == apiv1.CodeUnauthenticated {
		s.ipLim.fail("ip:" + c.IP)
		s.acctLim.fail("acct:" + c.IP + "|" + p.User.Email)
		// The caller is signed in: a wrong code is a refused action, not a
		// lost session.
		return "", apiv1.NewError(apiv1.CodePermissionDenied, errBadMFACode.Message).WithField("code")
	}
	return method, err
}

// Me returns the caller's account and revision.
func (s *Service) Me(ctx context.Context, p *Principal) (apiv1.User, uint64, error) {
	return s.GetUser(ctx, p.User.ID)
}

// UpdateProfile changes the caller's display name and email. A new email
// (also the sign-in name) needs the current password.
func (s *Service) UpdateProfile(ctx context.Context, p *Principal, rev uint64, req apiv1.ProfileUpdate, c ClientInfo) (apiv1.User, uint64, error) {
	if err := req.Validate(); err != nil {
		return apiv1.User{}, 0, err
	}
	email, _ := apiv1.NormalizeEmail(req.Email)
	if email != p.User.Email {
		if req.CurrentPassword == "" {
			return apiv1.User{}, 0, apiv1.NewError(apiv1.CodeInvalidArgument, "changing your email needs your current password").WithField("current_password")
		}
		if err := s.checkPassword(ctx, p, req.CurrentPassword, c); err != nil {
			return apiv1.User{}, 0, err
		}
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.User{}, 0, err
	}
	var (
		out    apiv1.User
		newRev uint64
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		u, _, err := loadUser(&tx.ReadTx, p.User.ID)
		if err != nil {
			return err
		}
		data := map[string]any{}
		if u.Email != email {
			if err := emailTaken(&tx.ReadTx, email, "", tx.Now()); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE auth_credentials SET login = ?, updated_at = ? WHERE user_id = ?`, email, store.Nanos(tx.Now()), u.ID); err != nil {
				return err
			}
			data["email"] = map[string]any{"from": u.Email, "to": email}
		}
		if name := strings.TrimSpace(req.DisplayName); name != u.DisplayName {
			data["display_name_changed"] = true
			u.DisplayName = name
		}
		u.Email = email
		if newRev, err = putUser(tx, u, rev, store.Change{Actor: p.Actor(), Summary: "profile updated", EventData: mustJSON(data)}); err != nil {
			return err
		}
		out = u
		return nil
	})
	return out, newRev, err
}

// ChangePassword sets a new password after checking the current one and
// revokes the caller's other sessions.
func (s *Service) ChangePassword(ctx context.Context, p *Principal, req apiv1.PasswordChange, c ClientInfo) (int, error) {
	if err := req.Validate(); err != nil {
		return 0, err
	}
	if err := s.checkPassword(ctx, p, req.CurrentPassword, c); err != nil {
		return 0, err
	}
	hash, err := s.hash(ctx, req.NewPassword)
	if err != nil {
		return 0, err
	}
	st, err := s.Store()
	if err != nil {
		return 0, err
	}
	var n int
	err = st.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.Exec(`UPDATE auth_credentials SET password_hash = ?, updated_at = ? WHERE user_id = ?`,
			hash, store.Nanos(tx.Now()), p.User.ID); err != nil {
			return err
		}
		if _, err := tx.Append(event("user.password_changed", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceUser, ID: p.User.ID}, c.data(nil))); err != nil {
			return err
		}
		n, err = revokeUserSessions(tx, p.User.ID, p.Session.ID, "password_changed", p.Actor(), c)
		return err
	})
	return n, err
}

// MFAStatus reports the caller's MFA state.
func (s *Service) MFAStatus(ctx context.Context, userID string) (apiv1.MFAStatus, error) {
	out := apiv1.MFAStatus{Schema: apiv1.SchemaMFAStatus}
	st, err := s.Store()
	if err != nil {
		return out, err
	}
	err = st.View(ctx, func(r *store.ReadTx) error {
		m, ok, err := readMFA(r, userID)
		if err != nil || !ok {
			return err
		}
		if m.enabledAt.IsZero() {
			out.Pending = true
			return nil
		}
		t := m.enabledAt
		out.Enabled, out.EnabledAt = true, &t
		out.RecoveryRemaining, err = recoveryRemaining(r, userID)
		return err
	})
	return out, err
}

// BeginMFA starts TOTP enrollment after a password check and returns the
// new secret. MFA stays off until EnableMFA confirms a code.
func (s *Service) BeginMFA(ctx context.Context, p *Principal, req apiv1.MFAChallenge, c ClientInfo) (apiv1.MFASetup, error) {
	if err := req.Validate(); err != nil {
		return apiv1.MFASetup{}, err
	}
	if err := s.checkPassword(ctx, p, req.Password, c); err != nil {
		return apiv1.MFASetup{}, err
	}
	secret, err := newTOTPSecret()
	if err != nil {
		return apiv1.MFASetup{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.MFASetup{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		on, err := mfaEnabled(&tx.ReadTx, p.User.ID)
		if err != nil {
			return err
		}
		if on {
			return apiv1.NewError(apiv1.CodeConflict, "multi-factor authentication is already on; disable it first to enroll a new authenticator")
		}
		if _, err := tx.Exec(`INSERT INTO auth_mfa (user_id, secret, updated_at) VALUES (?, ?, ?)
			ON CONFLICT (user_id) DO UPDATE SET secret = excluded.secret, enabled_at = 0, last_step = 0, updated_at = excluded.updated_at`,
			p.User.ID, secret, store.Nanos(tx.Now())); err != nil {
			return err
		}
		_, err = tx.Append(event("user.mfa_setup_started", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceUser, ID: p.User.ID}, c.data(nil)))
		return err
	})
	if err != nil {
		return apiv1.MFASetup{}, err
	}
	return apiv1.MFASetup{Schema: apiv1.SchemaMFASetup, Secret: secret, OTPAuthURI: otpauthURI(secret, p.User.Email),
		Algorithm: totpAlgoName, Digits: totpDigits, Period: totpPeriod}, nil
}

// EnableMFA confirms the pending secret with a current code, turns MFA on,
// revokes the caller's other sessions and returns fresh recovery codes.
func (s *Service) EnableMFA(ctx context.Context, p *Principal, req apiv1.MFACode, c ClientInfo) (apiv1.RecoveryCodes, error) {
	if err := req.Validate(); err != nil {
		return apiv1.RecoveryCodes{}, err
	}
	if err := s.throttle(c.IP, p.User.Email); err != nil {
		return apiv1.RecoveryCodes{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.RecoveryCodes{}, err
	}
	var (
		out apiv1.RecoveryCodes
		bad bool
	)
	err = st.Update(ctx, func(tx *store.Tx) error {
		m, ok, err := readMFA(&tx.ReadTx, p.User.ID)
		if err != nil {
			return err
		}
		if !ok || !m.enabledAt.IsZero() {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "start MFA setup first")
		}
		step, ok := verifyTOTP(m.secret, strings.ReplaceAll(strings.TrimSpace(req.Code), " ", ""), tx.Now(), m.lastStep)
		if !ok {
			bad = true
			return apiv1.NewError(apiv1.CodePermissionDenied, "authentication code is incorrect; check the authenticator's clock").WithField("code")
		}
		if _, err := tx.Exec(`UPDATE auth_mfa SET enabled_at = ?, last_step = ?, updated_at = ? WHERE user_id = ?`,
			store.Nanos(tx.Now()), step, store.Nanos(tx.Now()), p.User.ID); err != nil {
			return err
		}
		codes, err := replaceRecoveryCodes(tx, p.User.ID)
		if err != nil {
			return err
		}
		u, rev, err := loadUser(&tx.ReadTx, p.User.ID)
		if err != nil {
			return err
		}
		u.MFAEnabled = true
		if _, err := putUser(tx, u, rev, store.Change{Actor: p.Actor(), Summary: "MFA enabled",
			EventData: mustJSON(c.data(map[string]any{"mfa": "enabled"}))}); err != nil {
			return err
		}
		if _, err := revokeUserSessions(tx, p.User.ID, p.Session.ID, "mfa_enabled", p.Actor(), c); err != nil {
			return err
		}
		out = apiv1.RecoveryCodes{Schema: apiv1.SchemaRecoveryCodes, Codes: codes, GeneratedAt: tx.Now()}
		return nil
	})
	if bad {
		s.ipLim.fail("ip:" + c.IP)
		s.acctLim.fail("acct:" + c.IP + "|" + p.User.Email)
	}
	return out, err
}

// DisableMFA turns MFA off after the password and a TOTP or recovery code.
func (s *Service) DisableMFA(ctx context.Context, p *Principal, req apiv1.MFAChallenge, c ClientInfo) (apiv1.MFAStatus, error) {
	if err := req.Validate(); err != nil {
		return apiv1.MFAStatus{}, err
	}
	if err := s.checkPassword(ctx, p, req.Password, c); err != nil {
		return apiv1.MFAStatus{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.MFAStatus{}, err
	}
	err = st.Update(ctx, func(tx *store.Tx) error {
		on, err := mfaEnabled(&tx.ReadTx, p.User.ID)
		if err != nil {
			return err
		}
		if !on {
			// Abandon a pending setup, if any.
			return clearMFA(tx, p.User.ID)
		}
		method, err := s.secondFactor(tx, p, req.Code, c)
		if err != nil {
			return err
		}
		if err := clearMFA(tx, p.User.ID); err != nil {
			return err
		}
		u, rev, err := loadUser(&tx.ReadTx, p.User.ID)
		if err != nil {
			return err
		}
		u.MFAEnabled = false
		_, err = putUser(tx, u, rev, store.Change{Actor: p.Actor(), Summary: "MFA disabled",
			EventData: mustJSON(c.data(map[string]any{"mfa": "disabled", "factor": method}))})
		return err
	})
	if err != nil {
		return apiv1.MFAStatus{}, err
	}
	return apiv1.MFAStatus{Schema: apiv1.SchemaMFAStatus}, nil
}

// RegenerateRecoveryCodes replaces the caller's recovery codes after the
// password and a TOTP or recovery code.
func (s *Service) RegenerateRecoveryCodes(ctx context.Context, p *Principal, req apiv1.MFAChallenge, c ClientInfo) (apiv1.RecoveryCodes, error) {
	if err := req.Validate(); err != nil {
		return apiv1.RecoveryCodes{}, err
	}
	if err := s.checkPassword(ctx, p, req.Password, c); err != nil {
		return apiv1.RecoveryCodes{}, err
	}
	st, err := s.Store()
	if err != nil {
		return apiv1.RecoveryCodes{}, err
	}
	var out apiv1.RecoveryCodes
	err = st.Update(ctx, func(tx *store.Tx) error {
		method, err := s.secondFactor(tx, p, req.Code, c)
		if err != nil {
			return err
		}
		codes, err := replaceRecoveryCodes(tx, p.User.ID)
		if err != nil {
			return err
		}
		if _, err := tx.Append(event("user.recovery_codes_regenerated", p.Actor(), apiv1.Subject{Kind: apiv1.ResourceUser, ID: p.User.ID},
			c.data(map[string]any{"factor": method}))); err != nil {
			return err
		}
		out = apiv1.RecoveryCodes{Schema: apiv1.SchemaRecoveryCodes, Codes: codes, GeneratedAt: tx.Now()}
		return nil
	})
	return out, err
}

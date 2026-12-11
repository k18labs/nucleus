package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

type stubOperatorMFA struct {
	active bool
	valid  bool
}

func (s *stubOperatorMFA) HasActiveFactorTx(context.Context, *dbx.Tx, string) (bool, error) {
	return s.active, nil
}
func (s *stubOperatorMFA) VerifyProofTx(context.Context, *dbx.Tx, string, string, time.Time) (bool, error) {
	return s.valid, nil
}
func (s *stubOperatorMFA) BeginEnrollmentTx(context.Context, *dbx.Tx, string, time.Time) (string, error) {
	return "otpauth://test", nil
}
func (s *stubOperatorMFA) ConfirmEnrollmentTx(context.Context, *dbx.Tx, string, string, time.Time) (bool, error) {
	return s.valid, nil
}
func (s *stubOperatorMFA) GenerateRecoveryCodesTx(context.Context, *dbx.Tx, string, time.Time) ([]string, error) {
	return []string{"test-recovery"}, nil
}

// authenticateOperatorForTest keeps legacy service fixtures on the real
// password-challenge and MFA-proven session path without a live OTP factor.
func authenticateOperatorForTest(t testing.TB, ctx context.Context, service *Service, email, password string) (Credentials, error) {
	t.Helper()
	verifier := &stubOperatorMFA{valid: true}
	login, err := service.AuthenticateOperatorWithMFA(ctx, email, password, verifier)
	if err != nil {
		t.Fatalf("begin operator login: %v", err)
	}
	if login.Challenge == nil {
		t.Fatal("operator login did not return an MFA challenge")
	}
	if login.Challenge.Enrollment {
		if _, err := service.BeginOperatorEnrollment(ctx, verifier, login.Challenge.Token); err != nil {
			t.Fatalf("begin operator enrollment: %v", err)
		}
		result, err := service.CompleteOperatorEnrollment(ctx, verifier, login.Challenge.Token, "test-code")
		if err != nil || result.Credentials == nil {
			t.Fatalf("complete operator enrollment: result=%#v err=%v", result, err)
		}
		return *result.Credentials, nil
	}
	credentials, err := service.CompleteOperatorLogin(ctx, verifier, login.Challenge.Token, "test-code")
	if err != nil {
		t.Fatalf("complete operator login: %v", err)
	}
	return credentials, nil
}

func TestLegacyOperatorLoginFailsClosedWithoutMFAService(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	if _, err := service.AuthenticateOperator(t.Context(), "admin@example.test", "a long passphrase for tests"); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("legacy password-only login error = %v, want MFA required", err)
	}
	var sessions int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("password-only login created %d operator sessions", sessions)
	}
}

func TestOperatorPasswordLoginReturnsRestrictedChallengeWithoutSession(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	principal := enrollTestOperator(t, service, db)
	mfa := &stubOperatorMFA{}
	result, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", mfa)
	if err != nil {
		t.Fatal(err)
	}
	if result.Credentials != nil || result.Challenge == nil || len(result.Challenge.Token) != 43 || !result.Challenge.Enrollment {
		t.Fatalf("login result = %#v", result)
	}
	_ = principal
	var sessions int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatalf("password challenge created %d ordinary sessions", sessions)
	}
}

func TestCleanupOperatorChallengesIsBoundedAndPreservesLiveChallenges(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	operator := enrollTestOperator(t, service, db)
	now := time.Now().UTC().Truncate(time.Second)
	tx, err := dbx.New(db, dbx.SQLite).BeginWriteTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < operatorChallengeCleanupBatch+7; i++ {
		hash := make([]byte, 32)
		hash[0], hash[1] = byte(i>>8), byte(i)
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at,consumed_at,credential_fingerprint) VALUES(?,?,'verify',?,0,?,?,?)`, hash, operator.ID(), now.Add(-time.Second).Format(time.RFC3339Nano), now.Add(-time.Minute).Format(time.RFC3339Nano), now.Add(-time.Second).Format(time.RFC3339Nano), make([]byte, 32)); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	liveHash := make([]byte, 32)
	liveHash[0] = 0xff
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at,credential_fingerprint) VALUES(?,?,'verify',?,0,?,?)`, liveHash, operator.ID(), now.Add(time.Minute).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), make([]byte, 32)); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := cleanupOperatorChallengesTx(t.Context(), tx, now); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var remaining, live int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM operator_login_challenges`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM operator_login_challenges WHERE challenge_hash=?`, liveHash).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if remaining != 8 || live != 1 {
		t.Fatalf("remaining challenges=%d live=%d, want 8 and 1", remaining, live)
	}
	login, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", &stubOperatorMFA{active: true})
	if err != nil || login.Challenge == nil {
		t.Fatalf("password challenge after cleanup = %#v, %v", login.Challenge, err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM operator_login_challenges WHERE challenge_hash=?`, liveHash).Scan(&live); err != nil || live != 1 {
		t.Fatalf("active challenge after login cleanup = %d, %v", live, err)
	}
}

func TestDisabledOperatorCannotBeginMFALogin(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	if _, err := db.ExecContext(t.Context(), `UPDATE operators SET status='disabled' WHERE normalized_email='admin@example.test'`); err != nil {
		t.Fatal(err)
	}
	result, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", &stubOperatorMFA{})
	if !errors.Is(err, ErrInvalidCredentials) || result.Challenge != nil || result.Credentials != nil {
		t.Fatalf("disabled operator login = %#v, %v", result, err)
	}
	var challenges, sessions int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM operator_login_challenges`).Scan(&challenges); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if challenges != 0 || sessions != 0 {
		t.Fatalf("disabled operator created %d challenges and %d sessions", challenges, sessions)
	}
}

func TestOperatorLoginConsumesChallengeAndCreatesMFAProvenSessionAtomically(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	operator := enrollTestOperator(t, service, db)
	mfa := &stubOperatorMFA{active: true, valid: true}
	login, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", mfa)
	if err != nil {
		t.Fatal(err)
	}
	if login.Challenge == nil || login.Credentials != nil {
		t.Fatalf("password result = %#v", login)
	}
	if _, err := service.BeginOperatorEnrollment(t.Context(), mfa, login.Challenge.Token); !errors.Is(err, ErrInvalidOperatorChallenge) {
		t.Fatalf("verification challenge used for enrollment: %v", err)
	}
	var wrongPurposeAudit int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_enrollment_begin' AND outcome='denied' AND target_id=?`, operator.ID()).Scan(&wrongPurposeAudit); err != nil || wrongPurposeAudit != 1 {
		t.Fatalf("wrong-purpose challenge audit = %d, %v", wrongPurposeAudit, err)
	}
	credentials, err := service.CompleteOperatorLogin(t.Context(), mfa, login.Challenge.Token, "123456")
	if err != nil {
		t.Fatal(err)
	}
	if credentials.AccessToken == "" {
		t.Fatal("completion returned no access credential")
	}
	var consumed, hasMFA int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM operator_login_challenges WHERE consumed_at IS NOT NULL`).Scan(&consumed); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE id=? AND mfa_verified_at IS NOT NULL`, credentials.SessionID).Scan(&hasMFA); err != nil {
		t.Fatal(err)
	}
	if consumed != 1 || hasMFA != 1 {
		t.Fatalf("consumed challenges/MFA-proven sessions = %d/%d", consumed, hasMFA)
	}
	refreshed, err := service.Refresh(t.Context(), credentials.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	var proofs int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE id=? AND password_verified_at IS NULL AND mfa_verified_at IS NULL`, refreshed.SessionID).Scan(&proofs); err != nil {
		t.Fatal(err)
	}
	if proofs != 1 {
		t.Fatal("refresh retained an authentication proof timestamp")
	}
	if _, err := service.CompleteOperatorLogin(t.Context(), mfa, login.Challenge.Token, "123456"); !errors.Is(err, ErrInvalidOperatorChallenge) {
		t.Fatalf("replay completion error = %v", err)
	}
	var replayAudit int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_proof' AND outcome='denied' AND target_id=?`, operator.ID()).Scan(&replayAudit); err != nil || replayAudit != 1 {
		t.Fatalf("replayed challenge audit = %d, %v", replayAudit, err)
	}
}

func TestOperatorLoginFailedProofCommitsAttemptAndNoSession(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	mfa := &stubOperatorMFA{active: true, valid: false}
	login, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", mfa)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := service.CompleteOperatorLogin(t.Context(), mfa, login.Challenge.Token, "000000"); !errors.Is(err, ErrInvalidOperatorChallenge) {
			t.Fatalf("bad proof %d error = %v", i+1, err)
		}
	}
	var attempts, sessions int
	if err := db.QueryRowContext(t.Context(), `SELECT attempts FROM operator_login_challenges`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if attempts != 5 || sessions != 0 {
		t.Fatalf("attempts/sessions = %d/%d", attempts, sessions)
	}
	var deniedAudits int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_proof' AND outcome='denied' AND target_type='operator'`).Scan(&deniedAudits); err != nil {
		t.Fatal(err)
	}
	if deniedAudits != 5 {
		t.Fatalf("denied MFA proof audit rows = %d, want 5", deniedAudits)
	}
	if _, err := service.CompleteOperatorLogin(t.Context(), &stubOperatorMFA{active: true, valid: true}, login.Challenge.Token, "123456"); !errors.Is(err, ErrInvalidOperatorChallenge) {
		t.Fatalf("attempt-exhausted challenge completion = %v", err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_proof' AND outcome='denied'`).Scan(&deniedAudits); err != nil || deniedAudits != 6 {
		t.Fatalf("attempt-exhausted denial audit count = %d, %v", deniedAudits, err)
	}
}

func TestOperatorMFAAuditNeverPersistsCredentialOrFactorValues(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	operator := enrollTestOperator(t, service, db)
	password := "a long passphrase for tests"
	proof := "sentinel-totp-or-recovery-code-never-audit"

	challenge, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", password, &stubOperatorMFA{active: true})
	if err != nil || challenge.Challenge == nil {
		t.Fatalf("operator MFA challenge = %#v, %v", challenge, err)
	}
	deniedChallengeToken := challenge.Challenge.Token
	if _, err := service.CompleteOperatorLogin(t.Context(), &stubOperatorMFA{active: true, valid: false}, challenge.Challenge.Token, proof); !errors.Is(err, ErrInvalidOperatorChallenge) {
		t.Fatalf("denied factor completion error = %v", err)
	}

	challenge, err = service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", password, &stubOperatorMFA{active: true})
	if err != nil || challenge.Challenge == nil {
		t.Fatalf("second operator MFA challenge = %#v, %v", challenge, err)
	}
	successChallengeToken := challenge.Challenge.Token
	if _, err := service.CompleteOperatorLogin(t.Context(), &stubOperatorMFA{active: true, valid: true}, challenge.Challenge.Token, proof); err != nil {
		t.Fatalf("accepted factor completion: %v", err)
	}

	rows, err := db.QueryContext(t.Context(), `SELECT coalesce(actor_id,''),action,target_type,target_id,outcome,request_id FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var events int
	for rows.Next() {
		var fields [6]string
		if err := rows.Scan(&fields[0], &fields[1], &fields[2], &fields[3], &fields[4], &fields[5]); err != nil {
			t.Fatal(err)
		}
		events++
		for _, field := range fields {
			if strings.Contains(field, password) || strings.Contains(field, proof) || strings.Contains(field, deniedChallengeToken) || strings.Contains(field, successChallengeToken) {
				t.Fatalf("audit event contains credential or factor material: %#v", fields)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if events == 0 {
		t.Fatal("expected MFA audit events")
	}
	var denied, success int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_proof' AND target_id=? AND outcome='denied'`, operator.ID()).Scan(&denied); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_proof' AND target_id=? AND outcome='success'`, operator.ID()).Scan(&success); err != nil {
		t.Fatal(err)
	}
	if denied != 1 || success != 1 {
		t.Fatalf("denied/success MFA audit events = %d/%d, want 1/1", denied, success)
	}
}

func TestMandatoryEnrollmentChallengeCreatesSessionOnlyAfterConfirmation(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	mfa := &stubOperatorMFA{valid: true}
	login, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", mfa)
	if err != nil {
		t.Fatal(err)
	}
	if login.Challenge == nil || !login.Challenge.Enrollment {
		t.Fatalf("enrollment challenge = %#v", login)
	}
	if _, err := service.CompleteOperatorLogin(t.Context(), mfa, login.Challenge.Token, "123456"); !errors.Is(err, ErrInvalidOperatorChallenge) {
		t.Fatalf("enrollment challenge used for login completion: %v", err)
	}
	var wrongPurposeAudit int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_proof' AND outcome='denied'`).Scan(&wrongPurposeAudit); err != nil || wrongPurposeAudit != 1 {
		t.Fatalf("enrollment challenge denial audit = %d, %v", wrongPurposeAudit, err)
	}
	var sessions int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Fatal("enrollment challenge created an ordinary session")
	}
	if _, err := service.BeginOperatorEnrollment(t.Context(), mfa, login.Challenge.Token); err != nil {
		t.Fatal(err)
	}
	completed, err := service.CompleteOperatorEnrollment(t.Context(), mfa, login.Challenge.Token, "123456")
	if err != nil {
		t.Fatal(err)
	}
	credentials := *completed.Credentials
	if len(completed.RecoveryCodes) != 1 || completed.RecoveryCodes[0] != "test-recovery" {
		t.Fatalf("recovery codes = %#v", completed.RecoveryCodes)
	}
	if credentials.AccessToken == "" {
		t.Fatal("enrollment completion returned no session")
	}
	var active, proof int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM operator_mfa_factors WHERE state='active'`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE id=? AND mfa_verified_at IS NOT NULL`, credentials.SessionID).Scan(&proof); err != nil {
		t.Fatal(err)
	}
	if active != 0 || proof != 1 {
		t.Fatalf("stub factor rows/session proof = %d/%d", active, proof)
	}
}

func TestFailedEnrollmentProofIsAuditedWithoutCreatingSession(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	operator := enrollTestOperator(t, service, db)
	verifier := &stubOperatorMFA{valid: false}
	login, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", verifier)
	if err != nil || login.Challenge == nil {
		t.Fatalf("begin enrollment challenge = %#v, %v", login, err)
	}
	if _, err := service.BeginOperatorEnrollment(t.Context(), verifier, login.Challenge.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CompleteOperatorEnrollment(t.Context(), verifier, login.Challenge.Token, "secret-factor-code"); !errors.Is(err, ErrInvalidOperatorChallenge) {
		t.Fatalf("invalid enrollment proof error = %v", err)
	}
	var attempts, sessions, deniedAudits int
	if err := db.QueryRowContext(t.Context(), `SELECT attempts FROM operator_login_challenges`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_enrollment_complete' AND outcome='denied' AND target_type='operator' AND target_id=?`, operator.ID()).Scan(&deniedAudits); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || sessions != 0 || deniedAudits != 1 {
		t.Fatalf("attempts/sessions/denied audits = %d/%d/%d", attempts, sessions, deniedAudits)
	}
	var leaked int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE target_id='secret-factor-code' OR action='secret-factor-code'`).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatal("audit row contains raw factor proof")
	}
}

func TestRecoveryCodeRegenerationRejectsRevokedSession(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	credentials, err := authenticateOperatorForTest(t, t.Context(), service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := service.ValidateAccess(t.Context(), credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE sessions SET revoked_at='2026-12-10T00:00:00Z' WHERE id=?`, credentials.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RegenerateOperatorRecoveryCodes(t.Context(), principal, "a long passphrase for tests", "factor-proof", &stubOperatorMFA{valid: true}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("regeneration with revoked session = %v", err)
	}
}

func TestExpiredOperatorLoginChallengeIsAudited(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	verifier := &stubOperatorMFA{active: true, valid: true}
	login, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", verifier)
	if err != nil || login.Challenge == nil {
		t.Fatalf("begin login = %#v, %v", login, err)
	}
	now = login.Challenge.ExpiresAt.Add(time.Second)
	if _, err := service.CompleteOperatorLogin(t.Context(), verifier, login.Challenge.Token, "123456"); !errors.Is(err, ErrInvalidOperatorChallenge) {
		t.Fatalf("expired login challenge error = %v", err)
	}
	var denied int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_proof' AND outcome='denied'`).Scan(&denied); err != nil {
		t.Fatal(err)
	}
	if denied != 1 {
		t.Fatalf("expired challenge denial audit count = %d, want 1", denied)
	}
}

func TestFailedProofAttemptAndDenialAuditRollBackTogether(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	verifier := &stubOperatorMFA{active: true, valid: false}
	login, err := service.AuthenticateOperatorWithMFA(t.Context(), "admin@example.test", "a long passphrase for tests", verifier)
	if err != nil || login.Challenge == nil {
		t.Fatalf("begin login = %#v, %v", login, err)
	}
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER reject_mfa_denial BEFORE INSERT ON audit_events WHEN NEW.action='operator.mfa_proof' AND NEW.outcome='denied' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CompleteOperatorLogin(t.Context(), verifier, login.Challenge.Token, "000000"); err == nil {
		t.Fatal("invalid proof succeeded when its denial audit failed")
	}
	var attempts, denials int
	if err := db.QueryRowContext(t.Context(), `SELECT attempts FROM operator_login_challenges`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_events WHERE action='operator.mfa_proof' AND outcome='denied'`).Scan(&denials); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || denials != 0 {
		t.Fatalf("attempt/audit state after failed audit write = %d/%d", attempts, denials)
	}
}

func TestRecoveryRegenerationRechecksSessionAfterPasswordVerification(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	credentials, err := authenticateOperatorForTest(t, t.Context(), service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := service.ValidateAccess(t.Context(), credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.regenerateOperatorRecoveryCodes(t.Context(), principal, "a long passphrase for tests", "factor-proof", &stubOperatorMFA{valid: true}, func() {
		if _, revokeErr := db.ExecContext(t.Context(), `UPDATE sessions SET revoked_at='2026-12-10T00:00:00Z' WHERE id=?`, credentials.SessionID); revokeErr != nil {
			t.Fatal(revokeErr)
		}
	}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("regeneration after concurrent session revocation = %v", err)
	}
}

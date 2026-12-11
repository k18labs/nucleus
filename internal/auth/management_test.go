package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

func TestOperatorManagementRequiresCurrentPasswordProof(t *testing.T) {
	for _, state := range []string{"old password proof", "missing password proof", "future password proof", "revoked session", "rotated session", "expired session"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			db := openAuthDB(t)
			service := newTestService(t, db)
			now := time.Now().UTC()
			service.now = func() time.Time { return now }
			enrollTestOperator(t, service, db)
			credentials, session := authenticateTestPlatformAccount(t, service, "admin@example.test")
			target, err := service.AddOperator(ctx, session, identity.PlatformRoleOperator, "target@example.test", "a long passphrase for tests")
			if err != nil {
				t.Fatal(err)
			}
			want := ErrInvalidCredentials
			switch state {
			case "old password proof":
				now = now.Add(5 * time.Minute)
				if _, err := service.AddOperator(ctx, session, identity.PlatformRoleAuditor, "boundary@example.test", "a long passphrase for tests"); err != nil {
					t.Fatalf("password proof exactly five minutes old: %v", err)
				}
				now = now.Add(time.Nanosecond)
				want = ErrRecentPasswordRequired
			case "missing password proof":
				if _, err := db.ExecContext(ctx, "UPDATE sessions SET password_verified_at = NULL WHERE id = ?", session.SessionID()); err != nil {
					t.Fatal(err)
				}
				want = ErrRecentPasswordRequired
			case "future password proof":
				if _, err := db.ExecContext(ctx, "UPDATE sessions SET password_verified_at = ? WHERE id = ?", formatAuthTime(now.Add(time.Nanosecond)), session.SessionID()); err != nil {
					t.Fatal(err)
				}
				want = ErrRecentPasswordRequired
			case "revoked session":
				if err := service.LogoutAccess(ctx, "", credentials.AccessToken); err != nil {
					t.Fatal(err)
				}
			case "rotated session":
				rotated, err := service.RefreshOperator(ctx, credentials.RefreshToken)
				if err != nil {
					t.Fatal(err)
				}
				freshSession, err := service.ValidateAccess(ctx, rotated.AccessToken)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := service.AddOperator(ctx, freshSession, identity.PlatformRoleAuditor, "rotated@example.test", "a long passphrase for tests"); !errors.Is(err, ErrRecentPasswordRequired) {
					t.Fatalf("rotated credential inherited the previous password proof: %v", err)
				}
				if _, err := service.AddOperator(ctx, session, identity.PlatformRoleAuditor, "rejected@example.test", "a long passphrase for tests"); !errors.Is(err, ErrInvalidCredentials) {
					t.Fatalf("old access credential after rotation with fresh proof: %v", err)
				}
				if err := service.DisableOperator(ctx, session, target.ID()); !errors.Is(err, ErrInvalidCredentials) {
					t.Fatalf("disable with old access credential and fresh proof: %v", err)
				}
				// Rotation does not renew the original password proof.
				now = now.Add(5*time.Minute + time.Nanosecond)
				if _, err := service.AddOperator(ctx, freshSession, identity.PlatformRoleAuditor, "expired@example.test", "a long passphrase for tests"); !errors.Is(err, ErrRecentPasswordRequired) {
					t.Fatalf("expired password proof after rotation: %v", err)
				}
				if err := service.DisableOperator(ctx, freshSession, target.ID()); !errors.Is(err, ErrRecentPasswordRequired) {
					t.Fatalf("disable with expired password proof after rotation: %v", err)
				}
				return
			case "expired session":
				now = now.Add(accessLifetime + time.Second)
			}
			if _, err := service.AddOperator(ctx, session, identity.PlatformRoleOperator, "denied@example.test", "a long passphrase for tests"); !errors.Is(err, want) {
				t.Errorf("account add: %v, want %v", err, want)
			}
			if err := service.DisableOperator(ctx, session, target.ID()); !errors.Is(err, want) {
				t.Errorf("account disable: %v, want %v", err, want)
			}
		})
	}
}

func TestConcurrentOperatorDisablesLeaveOneActiveManager(t *testing.T) {
	ctx := t.Context()
	db := openAuthDB(t)
	service := newTestService(t, db)
	first := enrollTestOperator(t, service, db)
	_, firstSession := authenticateTestPlatformAccount(t, service, "admin@example.test")
	second, err := service.AddOperator(ctx, firstSession, identity.PlatformRoleOperator, "second@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.AddOperator(ctx, firstSession, identity.PlatformRoleAuditor, "audit@example.test", "a long passphrase for tests"); err != nil {
		t.Fatal(err)
	}
	_, secondSession := authenticateTestPlatformAccount(t, service, "second@example.test")
	start := make(chan struct{})
	outcomes := make(chan error, 2)
	go func() {
		<-start
		outcomes <- service.DisableOperator(ctx, firstSession, first.ID())
	}()
	go func() {
		<-start
		outcomes <- service.DisableOperator(ctx, secondSession, second.ID())
	}()
	close(start)
	var success, refused int
	for range 2 {
		err := <-outcomes
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrLastActiveOperator):
			refused++
		default:
			t.Errorf("unexpected disable result: %v", err)
		}
	}
	var managers int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM operators WHERE platform_role='operator' AND status='active'").Scan(&managers); err != nil || managers != 1 || success != 1 || refused != 1 {
		t.Fatalf("active managers=%d successful disables=%d refused=%d, error=%v", managers, success, refused, err)
	}
}

func authenticateTestPlatformAccount(t *testing.T, service *Service, email string) (Credentials, AuthenticatedPrincipal) {
	t.Helper()
	credentials, err := authenticateOperatorForTest(t, t.Context(), service, email, "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := service.ValidateAccess(t.Context(), credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return credentials, authenticated
}

func TestOperatorPasswordProofUsesTimeOfVerification(t *testing.T) {
	ctx := t.Context()
	db := openAuthDB(t)
	initialService := newTestService(t, db)
	enrollTestOperator(t, initialService, db)

	// Change Argon2 parameters to exercise a login that rehashes the password.
	passwords, err := NewPasswordManager(PasswordParams{MemoryKiB: 8192, Iterations: 2, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	verifiedAt := time.Now().UTC()
	createdAt := verifiedAt.Add(6 * time.Minute)
	service.now = func() time.Time { return verifiedAt }
	credentials, session := authenticateTestPlatformAccount(t, service, "admin@example.test")
	if err := service.StepUpOperator(ctx, session, "a long passphrase for tests", "test-proof", &stubOperatorMFA{active: true, valid: true}); err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return createdAt }
	if _, err := service.AddOperator(ctx, session, identity.PlatformRoleAuditor, "too-late@example.test", "a long passphrase for tests"); !errors.Is(err, ErrRecentPasswordRequired) {
		t.Errorf("step-up proof older than five minutes was accepted: got %v", err)
	}
	var storedProof, storedCreation string
	if err := db.QueryRowContext(ctx, "SELECT password_verified_at, created_at FROM sessions WHERE id = ?", credentials.SessionID).Scan(&storedProof, &storedCreation); err != nil {
		t.Fatal(err)
	}
	if storedProof != formatAuthTime(verifiedAt) || storedCreation != formatAuthTime(verifiedAt) {
		t.Fatalf("password proof %q and session creation %q did not preserve step-up verification time", storedProof, storedCreation)
	}
}

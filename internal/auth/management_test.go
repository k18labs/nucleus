package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
)

func TestOperatorManagementRequiresCurrentPasswordProof(t *testing.T) {
	for _, state := range []string{"old password proof", "revoked session", "rotated session", "expired session"} {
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
			switch state {
			case "old password proof":
				now = now.Add(5*time.Minute + time.Nanosecond)
			case "revoked session":
				if err := service.Revoke(ctx, credentials.AccessToken); err != nil {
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
				// Refreshed credentials remain live, but do not reset password proof age.
				now = now.Add(5*time.Minute + time.Nanosecond)
				if _, err := service.AddOperator(ctx, freshSession, identity.PlatformRoleAuditor, "rotated@example.test", "a long passphrase for tests"); err == nil {
					t.Error("rotation extended password proof")
				}
			case "expired session":
				now = now.Add(accessLifetime + time.Second)
			}
			if _, err := service.AddOperator(ctx, session, identity.PlatformRoleOperator, "denied@example.test", "a long passphrase for tests"); err == nil {
				t.Error("account add accepted stale authority")
			}
			if err := service.DisableOperator(ctx, session, target.ID()); err == nil {
				t.Error("account disable accepted stale authority")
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
	credentials, err := service.AuthenticateOperator(t.Context(), email, "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := service.ValidateAccess(t.Context(), credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return credentials, authenticated
}

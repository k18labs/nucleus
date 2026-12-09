package auth

import (
	"errors"
	"testing"
	"time"
)

func TestBrowserProbeRequiresCurrentMatchedRenewablePair(t *testing.T) {
	db := openAuthDB(t)
	service := newTestService(t, db)
	now := time.Now().UTC()
	service.now = func() time.Time { return now }
	enrollTestOperator(t, service, db)
	first, _ := authenticateTestPlatformAccount(t, service, "admin@example.test")
	second, _ := authenticateTestPlatformAccount(t, service, "admin@example.test")
	probe := func(access, refresh, id string, current bool) {
		t.Helper()
		actual, valid, err := service.ProbeBrowserSession(t.Context(), access, refresh)
		if actual != id || current != valid || (id != "" && err != nil) || (id == "" && !errors.Is(err, ErrInvalidCredentials)) {
			t.Fatalf("session match=%t access current=%t err=%v", id == actual, valid, err)
		}
	}
	probe(first.AccessToken, first.RefreshToken, first.SessionID, true)
	probe(first.AccessToken, second.RefreshToken, "", false)
	now = first.AccessExpiresAt.Add(time.Second)
	probe(first.AccessToken, first.RefreshToken, first.SessionID, false)
	rotated, err := service.RefreshOperator(t.Context(), first.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	probe(first.AccessToken, first.RefreshToken, "", false)
	probe(rotated.AccessToken, rotated.RefreshToken, first.SessionID, true)
	now = rotated.AccessExpiresAt.Add(time.Second)
	probe(rotated.AccessToken, rotated.RefreshToken, first.SessionID, false)
	if _, err = db.Exec("UPDATE operators SET status='disabled' WHERE id=?", rotated.Principal.ID()); err != nil {
		t.Fatal(err)
	}
	probe(rotated.AccessToken, rotated.RefreshToken, "", false)
	if _, err = db.Exec("UPDATE operators SET status='active' WHERE id=?", rotated.Principal.ID()); err != nil {
		t.Fatal(err)
	}
	now = rotated.ExpiresAt
	probe(rotated.AccessToken, rotated.RefreshToken, "", false)
}

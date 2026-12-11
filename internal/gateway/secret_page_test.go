package gateway

import "testing"

func TestSecretCursorBindsProjectPrincipalAndLimit(t *testing.T) {
	cursors, err := NewCursors()
	if err != nil {
		t.Fatal(err)
	}
	token, err := SecretNext(cursors, "alpha", "operator-a", "operator", 25, "service.token", "secret-id", true)
	if err != nil || token == "" {
		t.Fatalf("SecretNext() = %q, %v", token, err)
	}
	name, id, err := SecretAfter(cursors, "alpha", "operator-a", "operator", 25, token)
	if err != nil || name != "service.token" || id != "secret-id" {
		t.Fatalf("SecretAfter() = %q/%q, %v", name, id, err)
	}
	for _, request := range []struct {
		project, principal, principalType string
		limit                             int
	}{{"beta", "operator-a", "operator", 25}, {"alpha", "operator-b", "operator", 25}, {"alpha", "operator-a", "operator", 50}, {"alpha", "operator-a", "user", 25}} {
		if _, _, err := SecretAfter(cursors, request.project, request.principal, request.principalType, request.limit, token); err == nil {
			t.Fatalf("cursor accepted for project=%q principal=%s/%q limit=%d", request.project, request.principalType, request.principal, request.limit)
		}
	}
	if _, _, err := SecretAfter(cursors, "alpha", "operator-a", "operator", 25, token+"x"); err == nil {
		t.Fatal("tampered cursor accepted")
	}
}

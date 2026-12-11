package secrets

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/k18labs/nucleus/internal/testauth"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/projects"
)

type testKeyring struct{ key Key }

func (k testKeyring) Active() Key                { return k.key }
func (k testKeyring) ByID(id string) (Key, bool) { return k.key, id == k.key.ID }

type secretFixture struct {
	db        *sql.DB
	auth      *auth.Service
	actor     auth.AuthenticatedPrincipal
	scope     identity.ProjectScope
	service   *Service
	projectID string
	master    Key
}

func newSecretFixture(t *testing.T) *secretFixture {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	dbwrap := dbx.New(db, dbx.SQLite)
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(dbwrap, passwords)
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := bootstrap.Ensure(t.Context(), dbwrap, tokenPath, time.Hour); err != nil {
		t.Fatal(err)
	}
	bootstrapToken, err := bootstrap.ReadEnrollmentToken(t.Context(), dbwrap, tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	principal, err := authService.EnrollOperator(t.Context(), bootstrapToken, "owner@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := testauth.AuthenticateOperator(t.Context(), authService, "owner@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := authService.ValidateAccess(t.Context(), credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	project, err := projects.NewSQLiteRepository(dbwrap).Create(t.Context(), "Secret project", "secrets")
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range identity.BuiltInProjectRoles() {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES(?,?,?,?,1)`, project.ID, role.ID, role.Name, role.PermissionsJSON); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,?,?,?,?)`, project.ID, principal.Type(), principal.ID(), "owner", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	scope, err := authService.ResolveProjectScope(t.Context(), actor, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	master := Key{ID: "test-master-1", Bytes: bytes.Repeat([]byte{0x44}, MasterKeyBytes)}
	service, err := NewService(dbwrap, testKeyring{master})
	if err != nil {
		t.Fatal(err)
	}
	return &secretFixture{db: db, auth: authService, actor: actor, scope: scope, service: service, projectID: project.ID, master: master}
}

func TestSecretServiceStoresEncryptedImmutableVersionsAndMetadataOnly(t *testing.T) {
	f := newSecretFixture(t)
	ctx := audit.WithRequestID(t.Context(), "10000000-0000-4000-8000-000000000001")
	first, err := f.service.Create(ctx, f.actor, f.scope, "api-token", []byte("sensitive-first-value"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.service.AddVersion(ctx, f.actor, f.scope, first.ID, []byte("sensitive-second-value"))
	if err != nil || second.ActiveVersion != 2 {
		t.Fatalf("AddVersion() = %+v, %v", second, err)
	}
	var ciphertext, nonce, wrapped []byte
	var keyID string
	if err := f.db.QueryRowContext(ctx, `SELECT v.ciphertext,v.nonce,w.wrapped_key,w.key_id FROM secret_versions v JOIN secret_key_wrappings w USING(project_id,secret_id,version) WHERE v.project_id=? AND v.secret_id=? AND v.version=1`, f.projectID, first.ID).Scan(&ciphertext, &nonce, &wrapped, &keyID); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, []byte("sensitive-first-value")) || bytes.Contains(wrapped, []byte("sensitive-first-value")) || len(nonce) != 12 || keyID != f.master.ID {
		t.Fatal("secret plaintext or invalid encryption metadata stored in database")
	}
	if got, err := openStoredForTest(ctx, f.db, f.master, f.projectID, first.ID, 1); err != nil || string(got) != "sensitive-first-value" {
		t.Fatalf("open stored version 1 = %q, %v", got, err)
	}
	items, err := f.service.List(ctx, f.scope, 10)
	if err != nil || len(items) != 1 || items[0].ID != first.ID || items[0].ActiveVersion != 2 {
		t.Fatalf("List() = %+v, %v", items, err)
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"sensitive-first-value", "sensitive-second-value", "ciphertext", "wrapped_key", "nonce"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("metadata response contains %q: %s", forbidden, encoded)
		}
	}
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id=? AND action IN ('secret.create','secret.version.create')`, f.projectID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("secret audit count = %d, %v", count, err)
	}
}

func TestSecretServiceListPageContinuesInStableNameOrder(t *testing.T) {
	f := newSecretFixture(t)
	ctx := audit.WithRequestID(t.Context(), "10000000-0000-4000-8000-000000000099")
	for _, name := range []string{"secret-a", "secret-b", "secret-c"} {
		if _, err := f.service.Create(ctx, f.actor, f.scope, name, []byte("value")); err != nil {
			t.Fatal(err)
		}
	}
	first, afterName, afterID, more, err := f.service.ListPage(ctx, f.scope, "", "", 2)
	if err != nil || !more || len(first) != 2 || afterName != "secret-b" || afterID != first[1].ID {
		t.Fatalf("first page = %d items, after %q/%q, more %v, err %v", len(first), afterName, afterID, more, err)
	}
	second, _, _, more, err := f.service.ListPage(ctx, f.scope, afterName, afterID, 2)
	if err != nil || more || len(second) != 1 {
		t.Fatalf("second page = %d items, more %v, err %v", len(second), more, err)
	}
	if first[0].Name != "secret-a" || first[1].Name != "secret-b" || second[0].Name != "secret-c" {
		t.Fatalf("page order = %q, %q, %q", first[0].Name, first[1].Name, second[0].Name)
	}
}

func TestSecretServiceRevocationHidesMetadataAndRejectsFutureVersions(t *testing.T) {
	f := newSecretFixture(t)
	ctx := audit.WithRequestID(t.Context(), "10000000-0000-4000-8000-000000000050")
	created, err := f.service.Create(ctx, f.actor, f.scope, "revocable-token", []byte("retained ciphertext"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.Revoke(ctx, f.actor, f.scope, created.ID); err != nil {
		t.Fatalf("Revoke() = %v", err)
	}
	if err := f.service.Revoke(ctx, f.actor, f.scope, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeated Revoke() = %v, want not found", err)
	}
	items, err := f.service.List(ctx, f.scope, 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("List() after revoke = %+v, %v; want no metadata", items, err)
	}
	if _, err := f.service.AddVersion(ctx, f.actor, f.scope, created.ID, []byte("new value")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AddVersion() after revoke = %v, want not found", err)
	}
	var versionCount, wrappingCount, auditCount int
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM secret_versions WHERE project_id=? AND secret_id=?`, f.projectID, created.ID).Scan(&versionCount); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM secret_key_wrappings WHERE project_id=? AND secret_id=?`, f.projectID, created.ID).Scan(&wrappingCount); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id=? AND action='secret.revoke'`, f.projectID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if versionCount != 1 || wrappingCount != 1 || auditCount != 1 {
		t.Fatalf("revoked rows versions=%d wrappings=%d revoke-audits=%d", versionCount, wrappingCount, auditCount)
	}
}

func TestSecretServiceListReflectsCurrentRolePermissions(t *testing.T) {
	f := newSecretFixture(t)
	ctx := audit.WithRequestID(t.Context(), "10000000-0000-4000-8000-000000000051")
	if _, err := f.service.Create(ctx, f.actor, f.scope, "role-protected", []byte("value")); err != nil {
		t.Fatal(err)
	}
	items, err := f.service.List(ctx, f.scope, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("List before permission change = %+v, %v", items, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE roles SET permissions_json='[]',version=version+1 WHERE project_id=? AND id='owner'`, f.projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.List(ctx, f.scope, 10); !errors.Is(err, ErrDenied) {
		t.Fatalf("List after permission removal = %v, want ErrDenied", err)
	}
}

func TestSecretServiceRevalidatesScopeAndRollsBackAuditFailures(t *testing.T) {
	f := newSecretFixture(t)
	ctx := audit.WithRequestID(t.Context(), "10000000-0000-4000-8000-000000000002")
	withoutPermission, err := identity.NewProjectScope(f.scope.Principal(), f.projectID, "custom", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Create(ctx, f.actor, withoutPermission, "denied", []byte("value")); !errors.Is(err, ErrDenied) {
		t.Fatalf("Create without permission = %v", err)
	}
	if _, err := f.db.ExecContext(ctx, `CREATE TRIGGER reject_secret_audit BEFORE INSERT ON audit_events WHEN NEW.action LIKE 'secret.%' BEGIN SELECT RAISE(ABORT,'private audit marker'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Create(ctx, f.actor, f.scope, "rolled-back", []byte("do-not-persist")); err == nil || strings.Contains(err.Error(), "private audit marker") {
		t.Fatalf("Create audit failure = %v, want redacted error", err)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM secrets WHERE project_id=?`, f.projectID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("secret row after audit rollback = %d, %v", count, err)
	}
	if _, err := f.db.ExecContext(ctx, `DROP TRIGGER reject_secret_audit`); err != nil {
		t.Fatal(err)
	}
	created, err := f.service.Create(ctx, f.actor, f.scope, "revoked-role", []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `DELETE FROM memberships WHERE project_id=? AND principal_id=?`, f.projectID, f.actor.Principal().ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.AddVersion(ctx, f.actor, f.scope, created.ID, []byte("after-revocation")); !errors.Is(err, ErrDenied) {
		t.Fatalf("AddVersion after role revocation = %v", err)
	}
}

func TestSecretServiceRejectsMalformedInputsAndOtherProjectScopes(t *testing.T) {
	f := newSecretFixture(t)
	ctx := audit.WithRequestID(t.Context(), "10000000-0000-4000-8000-000000000003")
	for _, name := range []string{"", " leading", "contains/slash", strings.Repeat("x", MaxNameBytes+1)} {
		if _, err := f.service.Create(ctx, f.actor, f.scope, name, []byte("value")); !errors.Is(err, ErrInvalidService) {
			t.Errorf("Create(%q) = %v", name, err)
		}
	}
	if _, err := f.service.Create(ctx, f.actor, f.scope, "too-large", bytes.Repeat([]byte{'x'}, MaxSecretValueBytes+1)); !errors.Is(err, ErrInvalidService) {
		t.Fatalf("oversize Create() = %v", err)
	}
	otherProject, err := projects.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)).Create(ctx, "Other", "other")
	if err != nil {
		t.Fatal(err)
	}
	otherScope, err := f.auth.ResolveProjectScope(ctx, f.actor, otherProject.ID)
	if err == nil {
		t.Fatal("operator unexpectedly has membership in second project")
	}
	principal, err := identity.NewPrincipal(f.actor.Principal().ID(), identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	forgedScope, err := identity.NewProjectScope(principal, otherProject.ID, "owner", []string{PermissionManage})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Create(ctx, f.actor, forgedScope, "cross-project", []byte("value")); !errors.Is(err, ErrDenied) {
		t.Fatalf("Create with mismatched authenticated project = %v", err)
	}
	_ = otherScope
}

func TestMasterKeyRotationResumesAfterInterruptedBatch(t *testing.T) {
	f := newSecretFixture(t)
	keyPath := filepath.Join(t.TempDir(), "keys", "master.json")
	oldKeyring, err := EnsureKeyring(keyPath, bytes.NewReader(bytes.Repeat([]byte{0x25}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	old := oldKeyring.Active()
	defer clear(old.Bytes)
	service, err := NewService(dbx.New(f.db, dbx.SQLite), oldKeyring)
	if err != nil {
		t.Fatal(err)
	}
	ctx := audit.WithRequestID(t.Context(), "10000000-0000-4000-8000-000000000004")
	created := make([]Secret, 3)
	for i := range created {
		created[i], err = service.Create(ctx, f.actor, f.scope, []string{"one", "two", "three"}[i], []byte("protected-value"))
		if err != nil {
			t.Fatal(err)
		}
	}
	var before [][]byte
	for _, item := range created {
		var ciphertext []byte
		if err := f.db.QueryRowContext(ctx, `SELECT ciphertext FROM secret_versions WHERE project_id=? AND secret_id=? AND version=1`, f.projectID, item.ID).Scan(&ciphertext); err != nil {
			t.Fatal(err)
		}
		before = append(before, ciphertext)
	}

	interruptAfterKeyCreate := bytes.NewReader(bytes.Repeat([]byte{0x67}, 44))
	if err := RotateMasterKey(ctx, dbx.New(f.db, dbx.SQLite), keyPath, interruptAfterKeyCreate, 1); err == nil {
		t.Fatal("rotation unexpectedly completed with no randomness available for rewrapping")
	}
	interruptedKeyring, loadErr := LoadKeyring(keyPath)
	if loadErr != nil {
		t.Fatal("load interrupted keyring:", loadErr)
	}
	if interruptedKeyring.ActiveKeyID != interruptedKeyring.PendingKeyID || interruptedKeyring.PendingFromID == "" || interruptedKeyring.ActiveKeyID == interruptedKeyring.PendingFromID {
		t.Fatalf("expected interrupted rotation binding, active=%q pending=%q source=%q", interruptedKeyring.ActiveKeyID, interruptedKeyring.PendingKeyID, interruptedKeyring.PendingFromID)
	}
	var checkpointTo string
	var completed sql.NullString
	if err := f.db.QueryRowContext(ctx, `SELECT to_key_id,completed_at FROM secret_key_rotation WHERE slot=1`).Scan(&checkpointTo, &completed); err != nil || checkpointTo == "" || completed.Valid {
		t.Fatalf("rotation checkpoint = %q, completed=%v, err=%v", checkpointTo, completed.Valid, err)
	}
	if err := RotateMasterKey(ctx, dbx.New(f.db, dbx.SQLite), keyPath, nil, 1); err != nil {
		t.Fatalf("resume rotation: %v", err)
	}
	newKeyring, err := LoadKeyring(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	newKey := newKeyring.Active()
	defer clear(newKey.Bytes)
	if newKey.ID != checkpointTo {
		t.Fatal("resume changed the checkpointed active key")
	}
	for i, item := range created {
		var ciphertext []byte
		var count int
		if err := f.db.QueryRowContext(ctx, `SELECT ciphertext FROM secret_versions WHERE project_id=? AND secret_id=? AND version=1`, f.projectID, item.ID).Scan(&ciphertext); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(ciphertext, before[i]) {
			t.Fatal("master-key rotation changed immutable secret ciphertext")
		}
		if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM secret_key_wrappings WHERE project_id=? AND secret_id=? AND version=1 AND key_id=?`, f.projectID, item.ID, newKey.ID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("new key wrapping count=%d, err=%v", count, err)
		}
		opened, err := openStoredForTest(ctx, f.db, newKey, f.projectID, item.ID, 1)
		if err != nil || string(opened) != "protected-value" {
			t.Fatalf("decrypt after rotation = %q, %v", opened, err)
		}
		clear(opened)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT completed_at FROM secret_key_rotation WHERE slot=1`).Scan(&completed); err != nil || !completed.Valid {
		t.Fatalf("rotation did not record durable completion: %v", err)
	}
	if err := RotateMasterKey(ctx, dbx.New(f.db, dbx.SQLite), keyPath, nil, 2); err != nil {
		t.Fatalf("second rotation: %v", err)
	}
	secondKeyring, err := LoadKeyring(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	secondKey := secondKeyring.Active()
	defer clear(secondKey.Bytes)
	if secondKey.ID == newKey.ID {
		t.Fatal("a subsequent rotation reused the previous master key")
	}
	for _, item := range created {
		plaintext, err := openStoredForTest(ctx, f.db, secondKey, f.projectID, item.ID, 1)
		if err != nil || string(plaintext) != "protected-value" {
			t.Fatalf("open after second rotation = %q, %v", plaintext, err)
		}
		clear(plaintext)
	}
}

func TestMasterKeyRotationRejectsConcurrentRunner(t *testing.T) {
	f := newSecretFixture(t)
	keyPath := filepath.Join(t.TempDir(), "keys", "master.json")
	if _, err := EnsureKeyring(keyPath, bytes.NewReader(bytes.Repeat([]byte{0x35}, 44))); err != nil {
		t.Fatal(err)
	}
	lock := flock.New(keyPath+".rotation.lock", flock.SetPermissions(0o600))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if err := RotateMasterKey(t.Context(), dbx.New(f.db, dbx.SQLite), keyPath, nil, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("concurrent RotateMasterKey() = %v, want ErrConflict", err)
	}
}

func openStoredForTest(ctx context.Context, db *sql.DB, master Key, projectID, secretID string, version int64) ([]byte, error) {
	var encrypted Ciphertext
	var wrapped WrappedDataKey
	err := db.QueryRowContext(ctx, `SELECT v.format_version,v.nonce,v.ciphertext,w.key_id,w.nonce,w.wrapped_key FROM secret_versions v JOIN secret_key_wrappings w USING(project_id,secret_id,version) WHERE v.project_id=? AND v.secret_id=? AND v.version=? AND w.key_id=?`, projectID, secretID, version, master.ID).Scan(&encrypted.FormatVersion, &encrypted.Nonce, &encrypted.Data, &wrapped.KeyID, &wrapped.Nonce, &wrapped.Ciphertext)
	if err != nil {
		return nil, err
	}
	encrypted.WrappedKey = wrapped
	return Open(master, projectID, secretID, version, encrypted)
}

package postgres

import (
	"testing"

	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

func TestSecretsMigrationProjectScopeAndImmutableVersions(t *testing.T) {
	ctx := t.Context()
	db := testdb.OpenPostgres(t)
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const a = "10000000-0000-4000-8000-000000000001"
	const b = "10000000-0000-4000-8000-000000000002"
	exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES($1,'a','A','active',now()),($2,'b','B','active',now())`, a, b)
	exec(`INSERT INTO secrets(project_id,id,name,active_version,created_at,updated_at) VALUES($1,'10000000-0000-4000-8000-000000000003','api-token',1,now(),now())`, a)
	exec(`INSERT INTO secret_versions(project_id,secret_id,version,format_version,nonce,ciphertext,created_at) VALUES($1,'10000000-0000-4000-8000-000000000003',1,1,decode(repeat('00',12),'hex'),decode(repeat('00',16),'hex'),now())`, a)
	exec(`INSERT INTO secret_key_wrappings(project_id,secret_id,version,key_id,nonce,wrapped_key,created_at) VALUES($1,'10000000-0000-4000-8000-000000000003',1,'key-1',decode(repeat('00',12),'hex'),decode(repeat('00',48),'hex'),now())`, a)
	for _, query := range []string{
		`INSERT INTO secret_versions(project_id,secret_id,version,format_version,nonce,ciphertext,created_at) VALUES($1,'10000000-0000-4000-8000-000000000003',1,1,decode(repeat('00',12),'hex'),decode(repeat('00',16),'hex'),now())`,
		`INSERT INTO secret_key_wrappings(project_id,secret_id,version,key_id,nonce,wrapped_key,created_at) VALUES($1,'10000000-0000-4000-8000-000000000003',1,'key-1',decode(repeat('00',12),'hex'),decode(repeat('00',48),'hex'),now())`,
	} {
		if _, err := db.ExecContext(ctx, query, b); err == nil {
			t.Fatal("cross-project secret child row was accepted")
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE secret_versions SET ciphertext=decode(repeat('01',16),'hex') WHERE project_id=$1 AND secret_id='10000000-0000-4000-8000-000000000003' AND version=1`, a); err == nil {
		t.Fatal("secret ciphertext version update was accepted")
	}
	if _, err := db.ExecContext(ctx, `UPDATE secret_key_wrappings SET wrapped_key=decode(repeat('01',48),'hex') WHERE project_id=$1 AND secret_id='10000000-0000-4000-8000-000000000003' AND version=1`, a); err == nil {
		t.Fatal("secret key wrapping update was accepted")
	}
}

package secrets

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

func TestPostgresMasterKeyRotationResumesAfterInterruptedBatch(t *testing.T) {
	ctx := context.Background()
	pool := testdb.OpenPostgres(t)
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const projectID = "10000000-0000-4000-8000-000000000001"
	const secretID = "10000000-0000-4000-8000-000000000002"
	if _, err := pool.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES($1,'rotation','Rotation','active',now())`, projectID); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "keys", "master.json")
	keyring, err := EnsureKeyring(keyPath, bytes.NewReader(bytes.Repeat([]byte{0x18}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	old := keyring.Active()
	defer clear(old.Bytes)
	encrypted, err := Seal(nil, old, projectID, secretID, 1, []byte("postgres-rotation-value"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO secrets(project_id,id,name,active_version,created_at,updated_at) VALUES($1,$2,'token',1,now(),now())`, projectID, secretID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO secret_versions(project_id,secret_id,version,format_version,nonce,ciphertext,created_at) VALUES($1,$2,1,1,$3,$4,now())`, projectID, secretID, encrypted.Nonce, encrypted.Data); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO secret_key_wrappings(project_id,secret_id,version,key_id,nonce,wrapped_key,created_at) VALUES($1,$2,1,$3,$4,$5,now())`, projectID, secretID, encrypted.WrappedKey.KeyID, encrypted.WrappedKey.Nonce, encrypted.WrappedKey.Ciphertext); err != nil {
		t.Fatal(err)
	}
	var originalCiphertext []byte
	if err := pool.QueryRowContext(ctx, `SELECT ciphertext FROM secret_versions WHERE project_id=$1 AND secret_id=$2`, projectID, secretID).Scan(&originalCiphertext); err != nil {
		t.Fatal(err)
	}
	if err := RotateMasterKey(ctx, dbx.New(pool, dbx.Postgres), keyPath, bytes.NewReader(bytes.Repeat([]byte{0x72}, 44)), 1); err == nil {
		t.Fatal("rotation unexpectedly succeeded with exhausted rewrap randomness")
	}
	if err := RotateMasterKey(ctx, dbx.New(pool, dbx.Postgres), keyPath, nil, 1); err != nil {
		t.Fatalf("resume rotation: %v", err)
	}
	newKeyring, err := LoadKeyring(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	newKey := newKeyring.Active()
	defer clear(newKey.Bytes)
	var gotCiphertext []byte
	var wrapping WrappedDataKey
	if err := pool.QueryRowContext(ctx, `SELECT v.ciphertext,w.key_id,w.nonce,w.wrapped_key FROM secret_versions v JOIN secret_key_wrappings w USING(project_id,secret_id,version) WHERE v.project_id=$1 AND v.secret_id=$2 AND w.key_id=$3`, projectID, secretID, newKey.ID).Scan(&gotCiphertext, &wrapping.KeyID, &wrapping.Nonce, &wrapping.Ciphertext); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotCiphertext, originalCiphertext) {
		t.Fatal("PostgreSQL key rotation changed immutable ciphertext")
	}
	encrypted.WrappedKey = wrapping
	plaintext, err := Open(newKey, projectID, secretID, 1, encrypted)
	if err != nil || string(plaintext) != "postgres-rotation-value" {
		t.Fatalf("open rewrapped value = %q, %v", plaintext, err)
	}
	clear(plaintext)
}

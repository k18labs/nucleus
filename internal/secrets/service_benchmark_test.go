package secrets

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

// BenchmarkService measures authorized encrypted creation and metadata-only
// listing. It excludes password verification, transport, migration and keyring
// file I/O.
func BenchmarkService(b *testing.B) {
	for _, engine := range []string{"sqlite", "postgres"} {
		b.Run(engine, func(b *testing.B) {
			b.Run("create", func(b *testing.B) {
				fixture := newSecretBenchmarkFixture(b, engine)
				fixture.benchmarkCreate(b)
			})
			b.Run("list_100", func(b *testing.B) {
				fixture := newSecretBenchmarkFixture(b, engine)
				fixture.seedListRows(b, 100)
				fixture.benchmarkList(b)
			})
		})
	}
}

type secretBenchmarkFixture struct {
	service *Service
	actor   auth.AuthenticatedPrincipal
	scope   identity.ProjectScope
	ctx     context.Context
}

func newSecretBenchmarkFixture(b *testing.B, engine string) *secretBenchmarkFixture {
	ctx := context.Background()
	var pool *sql.DB
	var dialect dbx.Dialect
	switch engine {
	case "sqlite":
		opened, err := sqlite.Open(ctx, filepath.Join(b.TempDir(), "secrets-benchmark.db"))
		if err != nil {
			b.Fatal(err)
		}
		pool, dialect = opened, dbx.SQLite
		if err := sqlite.Migrate(ctx, pool); err != nil {
			b.Fatal(err)
		}
	case "postgres":
		dsn := testdb.PostgresDSN(b)
		opened, err := postgres.Open(ctx, postgres.Config{DSN: dsn, MaxOpenConns: 8, MaxIdleConns: 4, ConnMaxLifetime: time.Minute})
		if err != nil {
			b.Fatal(err)
		}
		pool, dialect = opened, dbx.Postgres
		if err := postgres.Migrate(ctx, pool); err != nil {
			b.Fatal(err)
		}
	default:
		b.Fatal("unknown benchmark engine")
	}
	database := dbx.New(pool, dialect)
	b.Cleanup(func() {
		_ = database.CloseStatements()
		_ = pool.Close()
	})

	projectID, userID, roleID := uuid.NewString(), uuid.NewString(), "secret_benchmark"
	permissions, _ := json.Marshal([]string{PermissionManage})
	queries := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, []any{projectID, "bench-" + projectID, "Secrets benchmark", benchmarkTime(engine)}},
		{`INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES(?,?,?,?,1)`, []any{projectID, roleID, roleID, string(permissions)}},
		{`INSERT INTO users(project_id,id,email_normalized,password_hash,verified_at,status,created_at) VALUES(?,?,?,NULL,?,'active',?)`, []any{projectID, userID, "secret-benchmark@example.test", benchmarkTime(engine), benchmarkTime(engine)}},
		{`INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,'user',?,?,?)`, []any{projectID, userID, roleID, benchmarkTime(engine)}},
	}
	for _, query := range queries {
		if _, err := database.ExecContext(ctx, query.sql, query.args...); err != nil {
			b.Fatal(err)
		}
	}
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		b.Fatal(err)
	}
	password := "a long password for the benchmark"
	passwordHash, err := passwords.Hash(ctx, password)
	if err != nil {
		b.Fatal(err)
	}
	verifiedAt := benchmarkTime(engine)
	if _, err := database.ExecContext(ctx, `UPDATE users SET password_hash=?, verified_at=? WHERE project_id=? AND id=?`, passwordHash, verifiedAt, projectID, userID); err != nil {
		b.Fatal(err)
	}
	authService, err := auth.NewService(database, passwords)
	if err != nil {
		b.Fatal(err)
	}
	credentials, err := authService.AuthenticateUser(ctx, projectID, "secret-benchmark@example.test", password)
	if err != nil {
		b.Fatal(err)
	}
	actor, err := authService.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		b.Fatal(err)
	}
	scope, err := authService.ResolveProjectScope(ctx, actor, projectID)
	if err != nil {
		b.Fatal(err)
	}
	key := Key{ID: "benchmark-key", Bytes: bytes.Repeat([]byte{0x42}, MasterKeyBytes)}
	b.Cleanup(func() { clear(key.Bytes) })
	service, err := NewService(database, benchmarkKeyring{key})
	if err != nil {
		b.Fatal(err)
	}
	return &secretBenchmarkFixture{
		service: service,
		actor:   actor,
		scope:   scope,
		ctx:     audit.WithRequestID(ctx, "10000000-0000-4000-8000-000000000001"),
	}
}

func (f *secretBenchmarkFixture) benchmarkCreate(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	prefix := uuid.NewString()
	for i := 0; i < b.N; i++ {
		if _, err := f.service.Create(f.ctx, f.actor, f.scope, fmt.Sprintf("v.%s.%08d", prefix, i), []byte("benchmark secret value")); err != nil {
			b.Fatal(err)
		}
	}
}

func (f *secretBenchmarkFixture) seedListRows(b *testing.B, count int) {
	b.Helper()
	for i := 0; i < count; i++ {
		if _, err := f.service.Create(f.ctx, f.actor, f.scope, fmt.Sprintf("list.%08d", i), []byte("seed value")); err != nil {
			b.Fatal(err)
		}
	}
}

func (f *secretBenchmarkFixture) benchmarkList(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := f.service.List(f.ctx, f.scope, MaxListLimit); err != nil {
			b.Fatal(err)
		}
	}
}

type benchmarkKeyring struct{ key Key }

func (k benchmarkKeyring) Active() Key                { return k.key }
func (k benchmarkKeyring) ByID(id string) (Key, bool) { return k.key, id == k.key.ID }

func benchmarkTime(engine string) any {
	if engine == "postgres" {
		return time.Now().UTC()
	}
	return time.Now().UTC().Format(time.RFC3339Nano)
}

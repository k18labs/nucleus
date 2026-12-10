package projects_test

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
	"github.com/k18labs/nucleus/internal/projects"
)

func TestRepositoryProjectCreationAndRecovery(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		repo := projects.NewRepository(dbx.New(pool, dialect))
		first := createProject(t, repo, "first")
		second := createProject(t, repo, "second")
		if first.CreatedAt.Location() != time.UTC {
			t.Fatalf("project time = %v, want UTC", first.CreatedAt)
		}
		got, err := repo.Get(ctx, first.ID)
		if err != nil || got != first {
			t.Fatalf("Get() = %+v, %v, want %+v", got, err, first)
		}
		if _, err := repo.Get(ctx, "not-a-project"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("Get() of unknown ID = %v, want sql.ErrNoRows", err)
		}
		if _, err := repo.Create(ctx, "Duplicate", first.Slug); !errors.Is(err, projects.ErrSlugExists) {
			t.Fatalf("duplicate slug = %v, want ErrSlugExists", err)
		}
		if _, err := repo.Create(ctx, "Reserved", "starter"); !errors.Is(err, projects.ErrSlugExists) {
			t.Fatalf("reserved slug = %v, want ErrSlugExists", err)
		}
		if _, err := repo.Create(ctx, "Invalid\x00project", "invalid-project"); !errors.Is(err, projects.ErrInvalidProject) {
			t.Fatalf("NUL in project name returned %v; want ErrInvalidProject", err)
		}

		all := []string{first.ID, second.ID}
		slices.Sort(all)
		ids, err := repo.ListIDs(ctx, "", 1)
		if err != nil || !slices.Equal(ids, all[:1]) {
			t.Fatalf("first catalog page = %v, %v, want %v", ids, err, all[:1])
		}
		ids, err = repo.ListIDs(ctx, ids[0], 1)
		if err != nil || !slices.Equal(ids, all[1:]) {
			t.Fatalf("second catalog page = %v, %v, want %v", ids, err, all[1:])
		}
	})
}

func TestRepositoryProjectVisibilityAndPagination(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(pool, dialect)
		repo := projects.NewRepository(db)
		const (
			operatorID = "507823b7-55f6-40b4-8a64-037acedc80f1"
			roleID     = "c7ca6bcc-7ed1-4bef-b6bd-d350041dde14"
			userID     = "fb458b94-f88b-4b6b-95f6-3e3a0bb971f6"
			stamp      = "2026-12-09T23:59:59.123456Z"
		)
		first := createProject(t, repo, "first")
		second := createProject(t, repo, "second")
		hidden := createProject(t, repo, "hidden")
		// Use a fixed timestamp for both visible projects to exercise the ID tie-break.
		projectExec(t, db, "UPDATE projects SET created_at = ?", stamp)
		projectExec(t, db, "INSERT INTO operators (id, normalized_email, password_hash, status, created_at) VALUES (?, 'operator@example.com', 'hash', 'active', ?)", operatorID, stamp)
		projectExec(t, db, "INSERT INTO roles (project_id, id, name, permissions_json, version) VALUES (?, ?, 'reader', '[]', 1), (?, ?, 'reader', '[]', 1)", first.ID, roleID, second.ID, roleID)
		projectExec(t, db, "INSERT INTO memberships (project_id, principal_type, principal_id, role_id, created_at) VALUES (?, 'operator', ?, ?, ?), (?, 'operator', ?, ?, ?)", first.ID, operatorID, roleID, stamp, second.ID, operatorID, roleID, stamp)
		projectExec(t, db, "INSERT INTO users (project_id, id, email_normalized, status, verified_at, created_at) VALUES (?, ?, 'user@example.com', 'active', ?, ?)", second.ID, userID, stamp, stamp)
		projectExec(t, db, "INSERT INTO memberships (project_id, principal_type, principal_id, role_id, created_at) VALUES (?, 'user', ?, ?, ?)", second.ID, userID, roleID, stamp)
		operator := projectPrincipal(t, operatorID, identity.PrincipalOperator)
		user := projectPrincipal(t, userID, identity.PrincipalUser)
		want := []string{first.ID, second.ID}
		slices.Sort(want)

		page, err := repo.ListForPrincipal(ctx, operator, "", projects.PagePosition{}, 1)
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != want[0] || page.Next == nil || page.Next.CreatedAtKey != stamp {
			t.Fatalf("first visible page = %+v, %v, want %s and a cursor", page, err, want[0])
		}
		page, err = repo.ListForPrincipal(ctx, operator, "", *page.Next, 1)
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != want[1] || page.Next != nil {
			t.Fatalf("second visible page = %+v, %v, want %s", page, err, want[1])
		}
		page, err = repo.ListForPrincipal(ctx, user, second.ID, projects.PagePosition{}, 1)
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != second.ID {
			t.Fatalf("user visible page = %+v, %v, want %s", page, err, second.ID)
		}
		page, err = repo.ListForPrincipal(ctx, user, hidden.ID, projects.PagePosition{}, 1)
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("user in a different project = %+v, %v, want empty page", page, err)
		}
		projectExec(t, db, "UPDATE users SET verified_at = NULL WHERE project_id = ? AND id = ?", second.ID, userID)
		page, err = repo.ListForPrincipal(ctx, user, second.ID, projects.PagePosition{}, 1)
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("unverified user = %+v, %v, want empty page", page, err)
		}
		projectExec(t, db, "UPDATE operators SET status = 'disabled' WHERE id = ?", operatorID)
		page, err = repo.ListForPrincipal(ctx, operator, "", projects.PagePosition{}, 1)
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("disabled operator = %+v, %v, want empty page", page, err)
		}
	})
}

func TestRepositoryStarterClaimIsTransactional(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(pool, dialect)
		repo := projects.NewRepository(db)
		starter, err := repo.CreateStarter(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.CreateStarter(ctx); !errors.Is(err, projects.ErrSlugExists) {
			t.Fatalf("duplicate starter = %v, want ErrSlugExists", err)
		}
		ordinary := createProject(t, repo, "ordinary")
		tx, err := db.BeginWriteTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := projects.ClaimStarterTx(ctx, tx, ordinary.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("ordinary project claim = %v, want sql.ErrNoRows", err)
		}
		got, err := projects.ClaimStarterTx(ctx, tx, starter.ID)
		if err != nil || got != starter {
			t.Fatalf("starter claim = %+v, %v, want %+v", got, err, starter)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		results := make(chan error, 2)
		start := make(chan struct{})
		claim := func() error {
			<-start
			tx, err := db.BeginWriteTx(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := projects.ClaimStarterTx(ctx, tx, starter.ID); err != nil {
				return err
			}
			return tx.Commit()
		}
		for range 2 {
			go func() { results <- claim() }()
		}
		close(start)
		var claims, unavailable int
		for range 2 {
			switch err := <-results; {
			case err == nil:
				claims++
			case errors.Is(err, sql.ErrNoRows):
				unavailable++
			default:
				t.Fatalf("concurrent starter claim: %v", err)
			}
		}
		if claims != 1 || unavailable != 1 {
			t.Fatalf("after rollback, got %d concurrent claims and %d no matches, want one each", claims, unavailable)
		}
		tx, err = db.BeginWriteTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := projects.ClaimStarterTx(ctx, tx, starter.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("claim after commit = %v, want sql.ErrNoRows", err)
		}
	})
}

func createProject(t *testing.T, repo projects.Repository, slug string) projects.Project {
	t.Helper()
	project, err := repo.Create(t.Context(), slug, slug)
	if err != nil {
		t.Fatalf("Create(%q): %v", slug, err)
	}
	return project
}

func projectExec(t *testing.T, db *dbx.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func projectPrincipal(t *testing.T, id string, kind identity.PrincipalType) identity.Principal {
	t.Helper()
	principal, err := identity.NewPrincipal(id, kind)
	if err != nil {
		t.Fatal(err)
	}
	return principal
}

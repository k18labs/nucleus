package projects_test

import (
	"context"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/projects"
)

func TestSQLiteRepositoryCreateGetListAndPersist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nucleus.db")
	db, err := nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	repo := projects.NewSQLiteRepository(db)

	created, err := repo.Create(ctx, "Alpha Project", "alpha-project")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(created.ID) || created.Name != "Alpha Project" || created.Slug != "alpha-project" || created.Status != projects.StatusActive || created.CreatedAt.Location() != time.UTC {
		t.Fatalf("Create() = %#v", created)
	}
	if got, err := repo.Get(ctx, created.ID); err != nil {
		t.Fatalf("Get() error = %v", err)
	} else if got != created {
		t.Fatalf("Get() = %#v, want %#v", got, created)
	}
	if listed, err := repo.List(ctx, 1); err != nil {
		t.Fatalf("List() error = %v", err)
	} else if len(listed) != 1 || listed[0] != created {
		t.Fatalf("List() = %#v, want [%#v]", listed, created)
	}
	second, err := repo.Create(ctx, "Beta Project", "beta-project")
	if err != nil {
		t.Fatalf("Create(second) error = %v", err)
	}
	if second.ID == created.ID {
		t.Fatalf("Create() reused project ID %q", created.ID)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	db, err = nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if got, err := projects.NewSQLiteRepository(db).Get(ctx, created.ID); err != nil {
		t.Fatalf("Get() after reopen error = %v", err)
	} else if got != created {
		t.Fatalf("Get() after reopen = %#v, want %#v", got, created)
	}
}

func TestSQLiteRepositoryValidatesNameAndSlugAndEnforcesUniqueness(t *testing.T) {
	t.Parallel()
	repo := newRepository(t)
	ctx := context.Background()

	invalidNames := []string{"", " padded", "padded ", string(make([]rune, 101))}
	for _, name := range invalidNames {
		if _, err := repo.Create(ctx, name, "valid-slug"); err == nil {
			t.Fatalf("Create(name=%q) succeeded, want error", name)
		}
	}
	invalidSlugs := []string{"", "Upper", "-leading", "trailing-", "double--hyphen", "under_score", string(make([]byte, 64))}
	for _, slug := range invalidSlugs {
		if _, err := repo.Create(ctx, "Valid Name", slug); err == nil {
			t.Fatalf("Create(slug=%q) succeeded, want error", slug)
		}
	}
	if _, err := repo.Create(ctx, "First", "unique"); err != nil {
		t.Fatalf("Create(first) error = %v", err)
	}
	if _, err := repo.Create(ctx, "Second", "unique"); err == nil {
		t.Fatal("Create(duplicate slug) succeeded, want error")
	}
}

func TestSQLiteRepositoryListRequiresBoundedLimit(t *testing.T) {
	t.Parallel()
	repo := newRepository(t)
	for _, limit := range []int{-1, 0, 101} {
		if _, err := repo.List(context.Background(), limit); err == nil {
			t.Fatalf("List(%d) succeeded, want error", limit)
		}
	}
}

func newRepository(t *testing.T) projects.Repository {
	t.Helper()
	db, err := nucleussqlite.Open(context.Background(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := nucleussqlite.Migrate(context.Background(), db); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return projects.NewSQLiteRepository(db)
}

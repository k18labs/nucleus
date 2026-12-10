package projects

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const maxListLimit = 100

type sqlRepository struct {
	db *dbx.DB
}

// NewRepository creates a project repository for the pool's dialect.
func NewRepository(db *dbx.DB) Repository {
	return &sqlRepository{db: db}
}

func NewSQLiteRepository(db *dbx.DB) Repository {
	return NewRepository(db)
}

func (r *sqlRepository) Create(ctx context.Context, name, slug string) (Project, error) {
	if r.db == nil {
		return Project{}, fmt.Errorf("create project: database is nil")
	}
	return createRegularProject(ctx, r.db, name, slug)
}

type projectWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	Dialect() dbx.Dialect
}

func createRegularProject(ctx context.Context, writer projectWriter, name, slug string) (Project, error) {
	if slug == starterSlug {
		return Project{}, ErrSlugExists
	}
	return createProject(ctx, writer, name, slug)
}

func createProject(ctx context.Context, writer projectWriter, name, slug string) (Project, error) {
	if err := validateName(name); err != nil {
		return Project{}, fmt.Errorf("%w: %v", ErrInvalidProject, err)
	}
	if err := validateSlug(slug); err != nil {
		return Project{}, fmt.Errorf("%w: %v", ErrInvalidProject, err)
	}
	id, err := randomUUID()
	if err != nil {
		return Project{}, fmt.Errorf("create project id: %w", err)
	}
	project := Project{ID: id, Name: name, Slug: slug, Status: StatusActive, CreatedAt: time.Now().UTC()}
	var createdAt any = project.CreatedAt.Format(time.RFC3339Nano)
	if writer.Dialect() == dbx.Postgres {
		project.CreatedAt = project.CreatedAt.Truncate(time.Microsecond)
		createdAt = project.CreatedAt
	}
	result, err := writer.ExecContext(ctx, `INSERT INTO projects(id, slug, name, status, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(slug) DO NOTHING`, project.ID, project.Slug, project.Name, project.Status, createdAt)
	if err != nil {
		return Project{}, fmt.Errorf("create project: %w", err)
	}
	created, err := result.RowsAffected()
	if err != nil {
		return Project{}, fmt.Errorf("check project creation: %w", err)
	}
	if created == 0 {
		return Project{}, ErrSlugExists
	}
	return project, nil
}

func (r *sqlRepository) Get(ctx context.Context, id string) (Project, error) {
	if r.db == nil {
		return Project{}, fmt.Errorf("get project: database is nil")
	}
	project, _, err := scanProject(r.db.QueryRowContext(ctx, `SELECT id, name, slug, status, created_at FROM projects WHERE id = ?`, projectIDParam(r.db.Dialect(), id)))
	return project, err
}

func (r *sqlRepository) List(ctx context.Context, limit int) ([]Project, error) {
	if limit < 1 || limit > maxListLimit {
		return nil, fmt.Errorf("list projects: limit must be between 1 and %d", maxListLimit)
	}
	page, err := r.list(ctx, limit, `SELECT id, name, slug, status, created_at FROM projects ORDER BY created_at, id LIMIT ?`, limit)
	return page.Items, err
}

// The query fetches at most limit rows for a plain list and one extra row
// for a page. The extra row only indicates that a continuation is needed.
func (r *sqlRepository) list(ctx context.Context, limit int, query string, args ...any) (Page, error) {
	if r.db == nil {
		return Page{}, fmt.Errorf("list projects: database is nil")
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return Page{}, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()
	page := Page{Items: make([]Project, 0)}
	var last PagePosition
	for rows.Next() {
		if len(page.Items) == limit {
			page.Next = &last
			break
		}
		project, createdAtKey, err := scanProject(rows)
		if err != nil {
			return Page{}, err
		}
		last = PagePosition{CreatedAtKey: createdAtKey, ID: project.ID}
		page.Items = append(page.Items, project)
	}
	if err := rows.Err(); err != nil {
		return Page{}, fmt.Errorf("list projects: %w", err)
	}
	return page, nil
}

type scanner interface {
	Scan(...any) error
}

func scanProject(row scanner) (Project, string, error) {
	var project Project
	createdAt := dbx.Timestamp{Layout: time.RFC3339Nano}
	if err := row.Scan(&project.ID, &project.Name, &project.Slug, &project.Status, &createdAt); err != nil {
		return Project{}, "", fmt.Errorf("read project: %w", err)
	}
	parsed, err := time.Parse(time.RFC3339Nano, createdAt.String)
	if err != nil {
		return Project{}, "", fmt.Errorf("read project creation time: %w", err)
	}
	project.CreatedAt = parsed.UTC()
	return project, createdAt.String, nil
}

func validateName(name string) error {
	if strings.ContainsRune(name, 0) {
		return fmt.Errorf("project name must not contain NUL characters")
	}
	if name == "" || strings.TrimSpace(name) != name || utf8.RuneCountInString(name) > 100 || !utf8.ValidString(name) {
		return fmt.Errorf("project name must be valid UTF-8, non-empty, trimmed, and at most 100 Unicode code points")
	}
	return nil
}

func validateSlug(slug string) error {
	if len(slug) < 1 || len(slug) > 63 || slug[0] == '-' || slug[len(slug)-1] == '-' {
		return fmt.Errorf("project slug must be 1-63 lowercase ASCII letters or digits separated by single hyphens")
	}
	previousHyphen := false
	for _, c := range []byte(slug) {
		if c == '-' {
			if previousHyphen {
				return fmt.Errorf("project slug must be 1-63 lowercase ASCII letters or digits separated by single hyphens")
			}
			previousHyphen = true
			continue
		}
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return fmt.Errorf("project slug must be 1-63 lowercase ASCII letters or digits separated by single hyphens")
		}
		previousHyphen = false
	}
	return nil
}

func randomUUID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", value[0:4], value[4:6], value[6:8], value[8:10], value[10:16]), nil
}

func (r *sqlRepository) ListIDs(ctx context.Context, afterID string, limit int) ([]string, error) {
	if r.db == nil || limit < 1 || limit > maxListLimit {
		return nil, ErrInvalidProject
	}
	query := "SELECT id FROM projects WHERE id > ? ORDER BY id LIMIT ?"
	args := []any{afterID, limit}
	if r.db.Dialect() == dbx.Postgres {
		if afterID == "" {
			query = "SELECT id FROM projects ORDER BY id LIMIT ?"
			args = []any{limit}
		} else if projectIDParam(dbx.Postgres, afterID) == nil {
			query = `SELECT id FROM projects WHERE CAST(id AS text) COLLATE "C" > ? ORDER BY id LIMIT ?`
		}
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func projectIDParam(dialect dbx.Dialect, value string) any {
	if dialect == dbx.Postgres {
		if id, err := uuid.Parse(value); err != nil || id.String() != value {
			return nil
		}
	}
	return value
}

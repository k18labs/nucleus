package projects

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
)

const (
	starterSlug      = "starter"
	DefaultListLimit = 50
	MaxListLimit     = 200
)

var (
	ErrSlugExists     = errors.New("project slug already exists or is reserved")
	ErrInvalidProject = errors.New("invalid project")
	ErrInvalidPage    = errors.New("invalid project page")
)

// CreateTx creates project metadata inside the caller's transaction.
func CreateTx(ctx context.Context, tx *sql.Tx, name, slug string) (Project, error) {
	if tx == nil {
		return Project{}, fmt.Errorf("create project: transaction is nil")
	}
	return createRegularProject(ctx, tx, name, slug)
}

func (r *sqliteRepository) CreateStarter(ctx context.Context) (Project, error) {
	if r.db == nil {
		return Project{}, fmt.Errorf("create starter project: database is nil")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Project{}, fmt.Errorf("begin starter creation: %w", err)
	}
	defer tx.Rollback()

	project, err := createProject(ctx, tx, "Starter Project", starterSlug)
	if err != nil {
		return Project{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO starter_project(slot, project_id, state) VALUES (1, ?, 'unowned')`, project.ID); err != nil {
		return Project{}, fmt.Errorf("reserve starter project: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Project{}, fmt.Errorf("commit starter creation: %w", err)
	}
	return project, nil
}

// ClaimStarterTx conditionally consumes the reservation. The UPDATE must be
// the transaction's first operation to acquire SQLite's write lock before
// checking who has membership. The caller commits the owner grant with it.
func ClaimStarterTx(ctx context.Context, tx *sql.Tx, projectID string) (Project, error) {
	if tx == nil {
		return Project{}, fmt.Errorf("claim starter project: transaction is nil")
	}
	var claimedID string
	err := tx.QueryRowContext(ctx, `UPDATE starter_project
		SET state = 'adopted'
		WHERE project_id = ? AND state = 'unowned'
		  AND EXISTS (SELECT 1 FROM projects WHERE id = starter_project.project_id AND slug = ?)
		  AND NOT EXISTS (SELECT 1 FROM memberships WHERE project_id = starter_project.project_id)
		RETURNING project_id`, projectID, starterSlug).Scan(&claimedID)
	if err != nil {
		return Project{}, fmt.Errorf("claim starter project: %w", err)
	}
	return scanProject(tx.QueryRowContext(ctx, `SELECT id, name, slug, status, created_at FROM projects WHERE id = ?`, claimedID))
}

// ListForPrincipal returns a page of explicit memberships. For a user,
// projectID is the project of the authenticated session.
func (r *sqliteRepository) ListForPrincipal(ctx context.Context, principal identity.Principal, projectID string, after PagePosition, limit int) (Page, error) {
	if !principal.Valid() || (principal.Type() == identity.PrincipalUser) != (projectID != "") {
		return Page{}, fmt.Errorf("list project memberships: invalid principal or session project")
	}
	if limit < 0 || after.CreatedAt.IsZero() != (after.ID == "") {
		return Page{}, ErrInvalidPage
	}
	if limit == 0 {
		limit = DefaultListLimit
	}
	limit = min(limit, MaxListLimit)
	items, err := r.list(ctx, `SELECT p.id, p.name, p.slug, p.status, p.created_at
		FROM (SELECT DISTINCT project_id FROM memberships
			WHERE principal_type = ?1 AND principal_id = ?2 AND (?3 = '' OR project_id = ?3)) AS m
		JOIN projects AS p ON p.id = m.project_id
		WHERE (
			(?3 = '' AND EXISTS (SELECT 1 FROM operators WHERE id = ?2 AND status = 'active'))
			OR (?3 <> '' AND EXISTS (
				SELECT 1 FROM users WHERE project_id = ?3 AND id = ?2 AND status = 'active' AND verified_at IS NOT NULL
			))
		)
		AND (?4 = '' OR (p.created_at, p.id) > (?5, ?4))
		ORDER BY p.created_at, p.id LIMIT ?6`,
		principal.Type(), principal.ID(), projectID, after.ID, after.CreatedAt.UTC().Format(time.RFC3339Nano), limit+1)
	if err != nil {
		return Page{}, err
	}
	if len(items) <= limit {
		return Page{Items: items}, nil
	}
	last := items[limit-1]
	return Page{Items: items[:limit], Next: &PagePosition{CreatedAt: last.CreatedAt, ID: last.ID}}, nil
}

package projects

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/k18labs/nucleus/internal/identity"
)

const starterSlug = "starter"

var (
	ErrSlugExists     = errors.New("project slug already exists or is reserved")
	ErrInvalidProject = errors.New("invalid project")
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

func (r *sqliteRepository) ListForPrincipal(ctx context.Context, principal identity.Principal, limit int) ([]Project, error) {
	if !principal.Valid() {
		return nil, fmt.Errorf("list project memberships: invalid principal")
	}
	// User IDs are project-local. Fail closed if an ID without a project
	// context could identify more than one user, including disabled users.
	return r.list(ctx, limit, `SELECT p.id, p.name, p.slug, p.status, p.created_at
		FROM (SELECT DISTINCT project_id FROM memberships WHERE principal_type = ?1 AND principal_id = ?2) AS m
		JOIN projects AS p ON p.id = m.project_id
		WHERE (?1 = 'operator' AND EXISTS (SELECT 1 FROM operators WHERE id = ?2 AND status = 'active'))
		   OR (?1 = 'user' AND EXISTS (
			   SELECT 1 FROM users AS u WHERE u.project_id = p.id AND u.id = ?2 AND u.status = 'active'
			     AND NOT EXISTS (SELECT 1 FROM users AS other WHERE other.id = u.id AND other.project_id <> u.project_id)
		   ))
		ORDER BY p.created_at, p.id LIMIT ?3`, principal.Type(), principal.ID())
}

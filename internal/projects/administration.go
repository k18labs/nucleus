package projects

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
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
func CreateTx(ctx context.Context, tx *dbx.Tx, name, slug string) (Project, error) {
	if tx == nil {
		return Project{}, fmt.Errorf("create project: transaction is nil")
	}
	return createRegularProject(ctx, tx, name, slug)
}

func (r *sqlRepository) CreateStarter(ctx context.Context) (Project, error) {
	if r.db == nil {
		return Project{}, fmt.Errorf("create starter project: database is nil")
	}
	tx, err := r.db.BeginWriteTx(ctx)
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

// ClaimStarterTx conditionally consumes the reservation. It serializes with
// membership writes before checking for members. The caller commits the
// owner grant with the claim.
func ClaimStarterTx(ctx context.Context, tx *dbx.Tx, projectID string) (Project, error) {
	if tx == nil {
		return Project{}, fmt.Errorf("claim starter project: transaction is nil")
	}
	if tx.Dialect() == dbx.Postgres {
		var lockedID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE id = ? FOR NO KEY UPDATE`,
			projectIDParam(dbx.Postgres, projectID)).Scan(&lockedID)
		if err != nil {
			return Project{}, fmt.Errorf("claim starter project: %w", err)
		}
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
	project, _, err := scanProject(tx.QueryRowContext(ctx, `SELECT id, name, slug, status, created_at FROM projects WHERE id = ?`, claimedID))
	return project, err
}

// ListForPrincipal returns a page of explicit memberships. For a user,
// projectID is the project of the authenticated session.
func (r *sqlRepository) ListForPrincipal(ctx context.Context, principal identity.Principal, projectID string, after PagePosition, limit int) (Page, error) {
	if !principal.Valid() || (principal.Type() == identity.PrincipalUser) != (projectID != "") {
		return Page{}, fmt.Errorf("list project memberships: invalid principal or session project")
	}
	if limit < 0 || (after.CreatedAtKey == "") != (after.ID == "") {
		return Page{}, ErrInvalidPage
	}
	if limit == 0 {
		limit = DefaultListLimit
	}
	limit = min(limit, MaxListLimit)
	if r.db != nil && r.db.Dialect() == dbx.Postgres {
		return r.listForPrincipalPostgres(ctx, principal, projectID, after, limit)
	}
	return r.list(ctx, limit, `SELECT p.id, p.name, p.slug, p.status, p.created_at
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
		principal.Type(), principal.ID(), projectID, after.ID, after.CreatedAtKey, limit+1)
}

func (r *sqlRepository) listForPrincipalPostgres(ctx context.Context, principal identity.Principal, projectID string, after PagePosition, limit int) (Page, error) {
	sessionProject := projectIDParam(dbx.Postgres, projectID)
	principalID := projectIDParam(dbx.Postgres, principal.ID())
	if principalID == nil || (projectID != "" && sessionProject == nil) {
		return Page{Items: []Project{}}, nil
	}
	var cursorTime, cursorID any
	if after.ID != "" {
		cursorID = projectIDParam(dbx.Postgres, after.ID)
		parsed, err := time.Parse(time.RFC3339Nano, after.CreatedAtKey)
		if err != nil || cursorID == nil {
			return Page{}, ErrInvalidPage
		}
		cursorTime = parsed
	}
	return r.list(ctx, limit, `WITH input AS (
			SELECT CAST(? AS text) AS principal_type, CAST(? AS uuid) AS principal_id,
				CAST(? AS uuid) AS session_project, CAST(? AS timestamptz) AS after_time, CAST(? AS uuid) AS after_id
		)
		SELECT p.id, p.name, p.slug, p.status, p.created_at
		FROM input AS i
		CROSS JOIN LATERAL (
			SELECT DISTINCT project_id FROM memberships
			WHERE principal_type = i.principal_type AND principal_id = i.principal_id
				AND (i.session_project IS NULL OR project_id = i.session_project)
		) AS m
		JOIN projects AS p ON p.id = m.project_id
		WHERE (
			(i.session_project IS NULL AND EXISTS (SELECT 1 FROM operators WHERE id = i.principal_id AND status = 'active'))
			OR (i.session_project IS NOT NULL AND EXISTS (
				SELECT 1 FROM users WHERE project_id = i.session_project AND id = i.principal_id AND status = 'active' AND verified_at IS NOT NULL
			))
		)
		AND (i.after_id IS NULL OR (p.created_at, p.id) > (i.after_time, i.after_id))
		ORDER BY p.created_at, p.id LIMIT ?`,
		principal.Type(), principalID, sessionProject, cursorTime, cursorID, limit+1)
}

// Package admin manages installation projects and project administration.
package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/projects"
)

var (
	ErrDenied              = errors.New("project administration access denied")
	ErrStarterUnavailable  = errors.New("starter project unavailable for adoption")
	ErrStarterSeedConflict = errors.New("starter project has incompatible seed metadata")
)

type Service struct {
	db       *sql.DB
	projects projects.Repository
	audit    *audit.Repository
	auth     *auth.Service
}

func NewService(db *sql.DB, login *auth.Service) *Service {
	return &Service{db: db, projects: projects.NewSQLiteRepository(db), audit: audit.NewRepository(db), auth: login}
}

// CreateProject gives only the authenticated creator an owner membership.
func (s *Service) CreateProject(ctx context.Context, scope identity.PlatformScope, name, slug string) (projects.Project, error) {
	if !scope.HasPermission(identity.PlatformPermissionProjectCreate) {
		return projects.Project{}, ErrDenied
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return projects.Project{}, fmt.Errorf("begin project creation: %w", err)
	}
	defer tx.Rollback()

	project, err := projects.CreateTx(ctx, tx, name, slug)
	if err != nil {
		return projects.Project{}, err
	}
	if err := s.establishOwnership(ctx, tx, scope, project.ID, "project.create"); err != nil {
		return projects.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return projects.Project{}, fmt.Errorf("commit project creation: %w", err)
	}
	return project, nil
}

// ListProjects is for an authenticated principal. An installation role does
// not contribute to project discovery.
func (s *Service) ListProjects(ctx context.Context, authenticated auth.AuthenticatedPrincipal, after projects.PagePosition, limit int) (projects.Page, error) {
	principal := authenticated.Principal()
	if authenticated.SessionID() == "" || !principal.Valid() {
		return projects.Page{}, ErrDenied
	}
	return s.projects.ListForPrincipal(ctx, principal, authenticated.ProjectID(), after, limit)
}

// AdoptStarter claims the reserved project under the same write lock used to
// set up ownership. It cannot assign an operator to an ordinary project.
func (s *Service) AdoptStarter(ctx context.Context, scope identity.PlatformScope, projectID string) (projects.Project, error) {
	if !scope.HasPermission(identity.PlatformPermissionProjectAdopt) {
		return projects.Project{}, ErrDenied
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return projects.Project{}, fmt.Errorf("begin starter adoption: %w", err)
	}
	defer tx.Rollback()

	project, err := projects.ClaimStarterTx(ctx, tx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return projects.Project{}, ErrStarterUnavailable
	}
	if err != nil {
		return projects.Project{}, err
	}
	if err := s.establishOwnership(ctx, tx, scope, project.ID, "project.adopt"); err != nil {
		return projects.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return projects.Project{}, fmt.Errorf("commit starter adoption: %w", err)
	}
	return project, nil
}

// The initial collection policy is gated by collection.create, which only
// the seeded owner role grants. Record permissions require an explicit allow policy.
func (s *Service) establishOwnership(ctx context.Context, tx *sql.Tx, scope identity.PlatformScope, projectID, action string) error {
	var assignedRoleID string
	for _, role := range identity.BuiltInProjectRoles() {
		id, err := seedProjectRole(ctx, tx, projectID, role)
		if err != nil {
			return err
		}
		if role.Name == identity.ProjectOwnerRoleName {
			assignedRoleID = id
		}
	}

	principal := scope.Principal()
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT INTO memberships(project_id, principal_type, principal_id, role_id, created_at)
		VALUES (?, ?, ?, ?, ?)`, projectID, principal.Type(), principal.ID(), assignedRoleID, createdAt); err != nil {
		return fmt.Errorf("create owner membership: %w", err)
	}
	if err := seedCollectionCreationPolicy(ctx, tx, projectID, createdAt); err != nil {
		return err
	}

	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return err
	}
	_, err = s.audit.AppendPlatformTx(ctx, tx, scope, audit.Metadata{
		Action: action, TargetType: "project", TargetID: projectID, Outcome: "success", RequestID: requestID,
	})
	return err
}

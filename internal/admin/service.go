// Package admin manages installation projects and project administration.
package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/projects"
)

var (
	ErrDenied              = errors.New("project administration access denied")
	ErrStarterUnavailable  = errors.New("starter project unavailable for adoption")
	ErrStarterSeedConflict = errors.New("starter project has incompatible seed metadata")
)

func validAdminID(dialect dbx.Dialect, value string) bool {
	if dialect != dbx.Postgres {
		return true
	}
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value
}

type Service struct {
	db       *dbx.DB
	projects projects.Repository
	audit    *audit.Repository
	auth     *auth.Service
}

// SessionWrites binds sensitive writes to the access credential that authenticated
// this request. It is immutable and may be shared only within that session.
type SessionWrites struct {
	service *Service
	actor   *auth.AuthenticatedPrincipal
}

func (s *Service) ForSession(actor auth.AuthenticatedPrincipal) SessionWrites {
	return SessionWrites{s, &actor}
}

func NewService(db *dbx.DB, login *auth.Service) *Service {
	return &Service{db: db, projects: projects.NewRepository(db), audit: audit.NewRepository(db), auth: login}
}

// CreateProject gives the trusted caller's principal an owner membership.
// Transport callers use ForSession to revalidate authorization in the transaction.
func (s *Service) CreateProject(ctx context.Context, scope identity.PlatformScope, name, slug string) (projects.Project, error) {
	return (SessionWrites{service: s}).CreateProject(ctx, scope, name, slug)
}

func (w SessionWrites) CreateProject(ctx context.Context, scope identity.PlatformScope, name, slug string) (projects.Project, error) {
	if !scope.HasPermission(identity.PlatformPermissionProjectCreate) {
		return projects.Project{}, ErrDenied
	}
	tx, err := w.service.db.BeginWriteTx(ctx)
	if err != nil {
		return projects.Project{}, fmt.Errorf("begin project creation: %w", err)
	}
	defer tx.Rollback()
	if w.actor != nil {
		if scope.Principal() != w.actor.Principal() {
			return projects.Project{}, ErrDenied
		}
		scope, err = w.service.auth.AuthorizePlatformWriteTx(ctx, tx, *w.actor, identity.PlatformPermissionProjectCreate)
		if err != nil {
			return projects.Project{}, err
		}
	}

	project, err := projects.CreateTx(ctx, tx, name, slug)
	if err != nil {
		return projects.Project{}, err
	}
	if err := w.service.establishOwnership(ctx, tx, scope, project.ID, "project.create"); err != nil {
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
	return (SessionWrites{service: s}).AdoptStarter(ctx, scope, projectID)
}

func (w SessionWrites) AdoptStarter(ctx context.Context, scope identity.PlatformScope, projectID string) (projects.Project, error) {
	if !scope.HasPermission(identity.PlatformPermissionProjectAdopt) {
		return projects.Project{}, ErrDenied
	}
	tx, err := w.service.db.BeginWriteTx(ctx)
	if err != nil {
		return projects.Project{}, fmt.Errorf("begin starter adoption: %w", err)
	}
	defer tx.Rollback()
	if w.actor != nil {
		if scope.Principal() != w.actor.Principal() {
			return projects.Project{}, ErrDenied
		}
		scope, err = w.service.auth.AuthorizePlatformWriteTx(ctx, tx, *w.actor, identity.PlatformPermissionProjectAdopt)
		if err != nil {
			return projects.Project{}, err
		}
	}

	project, err := projects.ClaimStarterTx(ctx, tx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return projects.Project{}, ErrStarterUnavailable
	}
	if err != nil {
		return projects.Project{}, err
	}
	if err := w.service.establishOwnership(ctx, tx, scope, project.ID, "project.adopt"); err != nil {
		return projects.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return projects.Project{}, fmt.Errorf("commit starter adoption: %w", err)
	}
	return project, nil
}

// The initial collection policy is gated by collection.create, which only
// the seeded owner role grants. Record permissions require an explicit allow policy.
func (s *Service) establishOwnership(ctx context.Context, tx *dbx.Tx, scope identity.PlatformScope, projectID, action string) error {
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
	// Collection discovery still requires current membership and collection.read.
	// A starter with its own metadata rules retains those explicit decisions.
	if _, err := tx.ExecContext(ctx, `INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at)
		SELECT ?, 'console-collection-read', 'collection', 'collection.read', 'allow', '{"op":"true"}', 1, ?
		WHERE NOT EXISTS (SELECT 1 FROM policies WHERE project_id=? AND
			(id='console-collection-read' OR (resource_type='collection' AND action='collection.read')))`,
		projectID, createdAt, projectID); err != nil {
		return fmt.Errorf("seed collection discovery policy: %w", err)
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

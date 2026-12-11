// Package audit records bounded, structured security events. It deliberately
// accepts metadata fields instead of request bodies or arbitrary payloads.
package audit

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const maxListLimit = 100

var (
	actionPattern     = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	targetTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	targetIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,36}$`)
)

type requestIDKey struct{}

// WithRequestID propagates the server-generated transport identifier to audit writers.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the transport identifier or generates one for a local operation.
func RequestID(ctx context.Context) (string, error) {
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		return id, nil
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("generate audit request ID: %w", err)
	}
	return id.String(), nil
}

// Metadata contains only stable identifiers and labels. It has no field for
// credentials, request bodies, or secret values.
type Metadata struct {
	Action     string
	TargetType string
	TargetID   string
	Outcome    string
	RequestID  string
}

// Event is a safe, structured audit row.
type Event struct {
	ID           string
	ProjectID    string
	Actor        identity.Principal
	ActorPresent bool
	Action       string
	TargetType   string
	TargetID     string
	Outcome      string
	RequestID    string
	CreatedAt    time.Time
}

// Repository persists append-only audit events.
type Repository struct{ db *dbx.DB }

func NewRepository(db *dbx.DB) *Repository { return &Repository{db: db} }

func (r *Repository) AppendProject(ctx context.Context, scope identity.ProjectScope, metadata Metadata) (Event, error) {
	if r == nil || r.db == nil {
		return Event{}, fmt.Errorf("append project audit event: database is nil")
	}
	if !scope.Valid() {
		return Event{}, fmt.Errorf("append project audit event: invalid project scope")
	}
	actor := scope.Principal()
	return r.append(ctx, r.db, scope.ProjectID(), &actor, metadata)
}

func (r *Repository) AppendPlatform(ctx context.Context, scope identity.PlatformScope, metadata Metadata) (Event, error) {
	if r == nil || r.db == nil {
		return Event{}, fmt.Errorf("append platform audit event: database is nil")
	}
	if !scope.Valid() {
		return Event{}, fmt.Errorf("append platform audit event: invalid platform scope")
	}
	actor := scope.Principal()
	return r.append(ctx, r.db, "", &actor, metadata)
}

// AppendPlatformTx appends an event to the caller's transaction so it commits
// or rolls back with the platform mutation.
func (r *Repository) AppendPlatformTx(ctx context.Context, tx *dbx.Tx, scope identity.PlatformScope, metadata Metadata) (Event, error) {
	if r == nil {
		return Event{}, fmt.Errorf("append platform audit event: repository is nil")
	}
	if !scope.Valid() {
		return Event{}, fmt.Errorf("append platform audit event: invalid platform scope")
	}
	if tx == nil {
		return Event{}, fmt.Errorf("append platform audit event: transaction is nil")
	}
	actor := scope.Principal()
	return r.append(ctx, tx, "", &actor, metadata)
}

// AppendPlatformAttemptTx records an authentication attempt in a caller-owned
// transaction. actor may be nil for an unauthenticated attempt.
func (r *Repository) AppendPlatformAttemptTx(ctx context.Context, tx *dbx.Tx, actor *identity.Principal, metadata Metadata) (Event, error) {
	if r == nil {
		return Event{}, fmt.Errorf("append platform attempt: repository is nil")
	}
	if tx == nil {
		return Event{}, fmt.Errorf("append platform attempt: transaction is nil")
	}
	if actor != nil && !actor.Valid() {
		return Event{}, fmt.Errorf("append platform attempt: invalid actor")
	}
	return r.append(ctx, tx, "", actor, metadata)
}

// AppendProjectTx appends an event for an already-resolved project scope to
// the caller's transaction so the event follows the project mutation.
func (r *Repository) AppendProjectTx(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, metadata Metadata) (Event, error) {
	if r == nil {
		return Event{}, fmt.Errorf("append project audit event: repository is nil")
	}
	if !scope.Valid() {
		return Event{}, fmt.Errorf("append project audit event: invalid project scope")
	}
	if tx == nil {
		return Event{}, fmt.Errorf("append project audit event: transaction is nil")
	}
	actor := scope.Principal()
	return r.append(ctx, tx, scope.ProjectID(), &actor, metadata)
}

// AppendProjectAttemptTx appends a project authentication attempt in a
// caller-owned transaction. actor may be nil for anonymous attempts. A known
// actor must be active and belong to projectID; project existence for
// anonymous attempts is enforced by the audit_events foreign key.
func (r *Repository) AppendProjectAttemptTx(ctx context.Context, tx *dbx.Tx, projectID string, actor *identity.Principal, metadata Metadata) (Event, error) {
	if r == nil {
		return Event{}, fmt.Errorf("append project attempt: repository is nil")
	}
	if tx == nil {
		return Event{}, fmt.Errorf("append project attempt: transaction is nil")
	}
	if projectID == "" {
		return Event{}, fmt.Errorf("append project attempt: project id is empty")
	}
	if actor != nil {
		if !actor.Valid() {
			return Event{}, fmt.Errorf("append project attempt: invalid actor")
		}
		if err := validateProjectActor(ctx, tx, projectID, *actor); err != nil {
			return Event{}, err
		}
	}
	return r.append(ctx, tx, projectID, actor, metadata)
}

func validateProjectActor(ctx context.Context, tx *dbx.Tx, projectID string, actor identity.Principal) error {
	var active bool
	var err error
	switch actor.Type() {
	case identity.PrincipalUser:
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE project_id = ? AND id = ? AND status = 'active')`, projectID, actor.ID()).Scan(&active)
	case identity.PrincipalOperator:
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM operators AS o
			JOIN memberships AS m ON m.principal_type = 'operator' AND m.principal_id = o.id
			WHERE o.id = ? AND o.status = 'active' AND m.project_id = ?
		)`, actor.ID(), projectID).Scan(&active)
	default:
		return fmt.Errorf("append project attempt: unsupported actor type")
	}
	if err != nil {
		return fmt.Errorf("append project attempt: validate actor membership: %w", err)
	}
	if !active {
		return fmt.Errorf("append project attempt: actor is not active in project")
	}
	return nil
}

type execContext interface {
	Dialect() dbx.Dialect
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (r *Repository) append(ctx context.Context, executor execContext, projectID string, actor *identity.Principal, metadata Metadata) (Event, error) {
	if executor == nil {
		return Event{}, fmt.Errorf("append audit event: database or transaction is nil")
	}
	if err := validateMetadata(metadata); err != nil {
		return Event{}, fmt.Errorf("append audit event: %w", err)
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Event{}, fmt.Errorf("generate audit event id: %w", err)
	}
	created := time.Now().UTC()
	var storedCreated any = created.Format(time.RFC3339Nano)
	if executor.Dialect() == dbx.Postgres {
		created = created.Truncate(time.Microsecond)
		storedCreated = created
	}
	var storedProject any
	if projectID != "" {
		storedProject = projectID
	}
	var actorType, actorID any
	actorColumn := "actor_id"
	if actor != nil && actor.Type() == identity.PrincipalService {
		actorColumn = "service_name"
		actorID = strings.TrimPrefix(actor.ID(), "service/")
	} else if actor != nil {
		actorType, actorID = actor.Type(), actor.ID()
	}
	_, err = executor.ExecContext(ctx, `INSERT INTO audit_events(id, project_id, actor_type, `+actorColumn+`, action, target_type, target_id, outcome, request_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id.String(), storedProject, actorType, actorID, metadata.Action, metadata.TargetType, metadata.TargetID, metadata.Outcome, metadata.RequestID, storedCreated)
	if err != nil {
		return Event{}, fmt.Errorf("append audit event: %w", err)
	}
	event := Event{ID: id.String(), ProjectID: projectID, Action: metadata.Action, TargetType: metadata.TargetType, TargetID: metadata.TargetID, Outcome: metadata.Outcome, RequestID: metadata.RequestID, CreatedAt: created}
	if actor != nil {
		event.Actor = *actor
		event.ActorPresent = true
	}
	return event, nil
}

func (r *Repository) ListProject(ctx context.Context, scope identity.ProjectScope, limit int) ([]Event, error) {
	if !scope.Valid() {
		return nil, fmt.Errorf("list project audit events: invalid project scope")
	}
	if !scope.HasPermission("audit.read") {
		return nil, fmt.Errorf("list project audit events: permission denied")
	}
	return r.list(ctx, scope.ProjectID(), limit)
}

func (r *Repository) ListPlatform(ctx context.Context, scope identity.PlatformScope, limit int) ([]Event, error) {
	if !scope.HasPermission(identity.PlatformPermissionAuditRead) {
		return nil, fmt.Errorf("list platform audit events: platform audit permission required")
	}
	return r.list(ctx, "", limit)
}

func (r *Repository) list(ctx context.Context, projectID string, limit int) ([]Event, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("list audit events: database is nil")
	}
	if limit < 1 || limit > maxListLimit {
		return nil, fmt.Errorf("list audit events: limit must be between 1 and %d", maxListLimit)
	}
	events, _, err := r.readPage(ctx, projectID, Position{}, limit)
	return events, err
}

type Position struct{ CreatedAtKey, ID string }

func (r *Repository) ListProjectPage(ctx context.Context, scope identity.ProjectScope, after Position, limit int) ([]Event, Position, error) {
	if !scope.Valid() || !scope.HasPermission("audit.read") {
		return nil, Position{}, fmt.Errorf("project audit permission required")
	}
	return r.readPage(ctx, scope.ProjectID(), after, limit)
}
func (r *Repository) ListPlatformPage(ctx context.Context, scope identity.PlatformScope, after Position, limit int) ([]Event, Position, error) {
	if !scope.HasPermission(identity.PlatformPermissionAuditRead) {
		return nil, Position{}, fmt.Errorf("platform audit permission required")
	}
	return r.readPage(ctx, "", after, limit)
}
func (r *Repository) readPage(ctx context.Context, projectID string, after Position, limit int) ([]Event, Position, error) {
	if limit < 1 || limit > 200 {
		return nil, Position{}, fmt.Errorf("invalid audit page limit")
	}
	query := `SELECT id, project_id, actor_type, actor_id, service_name, action, target_type, target_id, outcome, request_id, created_at
 FROM audit_events WHERE `
	args := []any{projectID}
	postgres := r.db.Dialect() == dbx.Postgres
	switch {
	case !postgres:
		query += "project_id IS NULLIF(?, '')"
	case projectID == "":
		// Separate NULL and project predicates can both seek the project/time index.
		query += "project_id IS NULL"
		args = nil
	default:
		query += "project_id = ?"
	}
	if after.ID != "" {
		query += " AND (created_at,id) < (?,?)"
		args = append(args, after.CreatedAtKey, after.ID)
	}
	query += " ORDER BY created_at DESC,id DESC LIMIT ?"
	args = append(args, limit+1)
	var last Position
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, Position{}, fmt.Errorf("list audit events: %w", err)
	}
	defer rows.Close()
	events := make([]Event, 0)
	for rows.Next() {
		if len(events) == limit {
			return events, last, nil
		}
		var event Event
		var storedProject sql.NullString
		var actorType, actorID, created string
		var storedActorType, storedActorID, serviceName sql.NullString
		if err := rows.Scan(&event.ID, &storedProject, &storedActorType, &storedActorID, &serviceName, &event.Action, &event.TargetType, &event.TargetID, &event.Outcome, &event.RequestID, &created); err != nil {
			return nil, Position{}, fmt.Errorf("scan audit event: %w", err)
		}
		if storedProject.Valid {
			event.ProjectID = storedProject.String
		}
		if storedActorType.Valid != storedActorID.Valid {
			return nil, Position{}, fmt.Errorf("scan audit actor: incomplete actor identity")
		}
		if serviceName.Valid {
			scope, err := identity.NewServiceScope(serviceName.String, event.ProjectID)
			if err != nil {
				return nil, Position{}, fmt.Errorf("scan service actor: %w", err)
			}
			event.Actor, event.ActorPresent = scope.Principal(), true
		} else if storedActorType.Valid {
			actorType, actorID = storedActorType.String, storedActorID.String
			event.Actor, err = identity.NewPrincipal(actorID, identity.PrincipalType(actorType))
			if err != nil {
				return nil, Position{}, fmt.Errorf("scan audit actor: %w", err)
			}
			event.ActorPresent = true
		}
		event.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, Position{}, fmt.Errorf("scan audit timestamp: %w", err)
		}
		if postgres {
			event.CreatedAt = event.CreatedAt.UTC()
			created = event.CreatedAt.Format(time.RFC3339Nano)
		}
		last = Position{created, event.ID}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, Position{}, fmt.Errorf("list audit events: %w", err)
	}
	return events, Position{}, nil
}

func validateMetadata(metadata Metadata) error {
	if !actionPattern.MatchString(metadata.Action) {
		return fmt.Errorf("action must be a bounded lowercase identifier")
	}
	if !targetTypePattern.MatchString(metadata.TargetType) {
		return fmt.Errorf("target type must be a bounded lowercase identifier")
	}
	if !targetIDPattern.MatchString(metadata.TargetID) {
		return fmt.Errorf("target id must be a bounded opaque identifier")
	}
	if metadata.Outcome != "success" && metadata.Outcome != "denied" && metadata.Outcome != "failure" {
		return fmt.Errorf("outcome must be success, denied, or failure")
	}
	requestID, err := uuid.Parse(metadata.RequestID)
	if err != nil || requestID.String() != metadata.RequestID {
		return fmt.Errorf("request id must be a canonical UUID")
	}
	return nil
}

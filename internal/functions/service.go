package functions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const (
	PermissionManage           = "function.manage"
	MaxNameBytes               = 64
	MaxListLimit               = 100
	MaxFunctionsPerProject     = 50
	MaxRevisionsPerFunction    = 100
	MaxArtifactBytesPerProject = 16 << 20
)

var (
	ErrDenied      = errors.New("function access denied")
	ErrNotFound    = errors.New("function not found")
	ErrConflict    = errors.New("function state conflict")
	ErrUnavailable = errors.New("function service unavailable")
	ErrQuota       = errors.New("function quota exceeded")
	namePattern    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
)

type Function struct {
	ID               string    `json:"id"`
	ProjectID        string    `json:"project_id"`
	Name             string    `json:"name"`
	ActiveRevisionID string    `json:"active_revision_id,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type Revision struct {
	ID             string    `json:"id"`
	FunctionID     string    `json:"function_id"`
	Version        int64     `json:"version"`
	ArtifactDigest string    `json:"artifact_digest"`
	Manifest       Manifest  `json:"manifest"`
	CreatedAt      time.Time `json:"created_at"`
}

type Service struct {
	db    *dbx.DB
	auth  *auth.Service
	audit *audit.Repository
	now   func() time.Time
}

func NewService(db *dbx.DB, authService *auth.Service) (*Service, error) {
	if db == nil || authService == nil {
		return nil, ErrInvalid
	}
	return &Service{db: db, auth: authService, audit: audit.NewRepository(db), now: time.Now}, nil
}

func (s *Service) Create(ctx context.Context, actor auth.AuthenticatedPrincipal, scope identity.ProjectScope, name string, artifact, manifestBytes []byte) (Function, error) {
	if s == nil || s.db == nil || actor.SessionID() == "" || actor.Principal() != scope.Principal() || (actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID()) || !validName(name) || ValidateArtifact(artifact) != nil {
		return Function{}, ErrInvalid
	}
	manifest, err := ParseManifest(manifestBytes)
	if err != nil {
		return Function{}, ErrInvalid
	}
	if !scope.HasPermission(PermissionManage) {
		return Function{}, ErrDenied
	}
	functionID, err := uuid.NewRandom()
	if err != nil {
		return Function{}, ErrUnavailable
	}
	revisionID, err := uuid.NewRandom()
	if err != nil {
		return Function{}, ErrUnavailable
	}
	now := s.now().UTC()
	digest := sha256.Sum256(artifact)
	canonicalManifest, err := json.Marshal(manifest)
	if err != nil {
		return Function{}, ErrInvalid
	}
	metadata, err := functionAudit(ctx, "function.create", functionID.String())
	if err != nil {
		return Function{}, ErrUnavailable
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return Function{}, ErrUnavailable
	}
	defer tx.Rollback()
	current, err := auth.RequireProjectPermissionTx(ctx, tx, scope, PermissionManage)
	if err != nil || current.Principal() != actor.Principal() {
		return Function{}, ErrDenied
	}
	if err := s.auth.RequireRecentPasswordTx(ctx, tx, actor); err != nil {
		return Function{}, err
	}
	if err := reserveFunctionUsage(ctx, tx, scope.ProjectID(), 1, int64(len(artifact))); err != nil {
		return Function{}, err
	}
	created := timeParam(tx.Dialect(), now)
	result, err := tx.ExecContext(ctx, `INSERT INTO functions(project_id,id,name,created_at,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(project_id,name) DO NOTHING`, scope.ProjectID(), functionID.String(), name, created, created)
	if err != nil {
		return Function{}, ErrUnavailable
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return Function{}, ErrUnavailable
	}
	if inserted != 1 {
		return Function{}, ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO function_revisions(project_id,function_id,id,version,artifact,artifact_digest,manifest_json,created_at) VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID(), functionID.String(), revisionID.String(), 1, artifact, digest[:], string(canonicalManifest), created); err != nil {
		return Function{}, ErrUnavailable
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO function_activations(project_id,function_id,revision_id,updated_at) VALUES(?,?,?,?)`, scope.ProjectID(), functionID.String(), revisionID.String(), created); err != nil {
		return Function{}, ErrUnavailable
	}
	if _, err := s.audit.AppendProjectTx(ctx, tx, current, metadata); err != nil {
		return Function{}, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return Function{}, ErrUnavailable
	}
	return Function{ID: functionID.String(), ProjectID: scope.ProjectID(), Name: name, ActiveRevisionID: revisionID.String(), CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Service) AddRevision(ctx context.Context, actor auth.AuthenticatedPrincipal, scope identity.ProjectScope, functionID string, artifact, manifestBytes []byte) (Revision, error) {
	if s == nil || s.db == nil || actor.SessionID() == "" || actor.Principal() != scope.Principal() || (actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID()) || !validUUID(functionID) || ValidateArtifact(artifact) != nil {
		return Revision{}, ErrInvalid
	}
	manifest, err := ParseManifest(manifestBytes)
	if err != nil {
		return Revision{}, ErrInvalid
	}
	if !scope.HasPermission(PermissionManage) {
		return Revision{}, ErrDenied
	}
	revisionID, err := uuid.NewRandom()
	if err != nil {
		return Revision{}, ErrUnavailable
	}
	digest := sha256.Sum256(artifact)
	canonicalManifest, err := json.Marshal(manifest)
	if err != nil {
		return Revision{}, ErrInvalid
	}
	now := s.now().UTC()
	metadata, err := functionAudit(ctx, "function.revision.create", functionID)
	if err != nil {
		return Revision{}, ErrUnavailable
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return Revision{}, ErrUnavailable
	}
	defer tx.Rollback()
	current, err := auth.RequireProjectPermissionTx(ctx, tx, scope, PermissionManage)
	if err != nil || current.Principal() != actor.Principal() {
		return Revision{}, ErrDenied
	}
	if err := s.auth.RequireRecentPasswordTx(ctx, tx, actor); err != nil {
		return Revision{}, err
	}
	functionQuery := `SELECT id FROM functions WHERE project_id=? AND id=?`
	if tx.Dialect() == dbx.Postgres {
		functionQuery += ` FOR UPDATE`
	}
	var exists string
	if err := tx.QueryRowContext(ctx, functionQuery, scope.ProjectID(), functionID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Revision{}, ErrNotFound
		}
		return Revision{}, ErrUnavailable
	}
	var version int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0)+1 FROM function_revisions WHERE project_id=? AND function_id=?`, scope.ProjectID(), functionID).Scan(&version); err != nil {
		return Revision{}, ErrUnavailable
	}
	if version > MaxRevisionsPerFunction {
		return Revision{}, ErrQuota
	}
	if err := reserveFunctionUsage(ctx, tx, scope.ProjectID(), 0, int64(len(artifact))); err != nil {
		return Revision{}, err
	}
	created := timeParam(tx.Dialect(), now)
	if _, err := tx.ExecContext(ctx, `INSERT INTO function_revisions(project_id,function_id,id,version,artifact,artifact_digest,manifest_json,created_at) VALUES(?,?,?,?,?,?,?,?)`, scope.ProjectID(), functionID, revisionID.String(), version, artifact, digest[:], string(canonicalManifest), created); err != nil {
		return Revision{}, ErrUnavailable
	}
	if _, err := s.audit.AppendProjectTx(ctx, tx, current, metadata); err != nil {
		return Revision{}, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return Revision{}, ErrUnavailable
	}
	return Revision{ID: revisionID.String(), FunctionID: functionID, Version: version, ArtifactDigest: hex.EncodeToString(digest[:]), Manifest: manifest, CreatedAt: now}, nil
}

func (s *Service) SetActive(ctx context.Context, actor auth.AuthenticatedPrincipal, scope identity.ProjectScope, functionID, revisionID string) (Function, error) {
	if s == nil || s.db == nil || actor.SessionID() == "" || actor.Principal() != scope.Principal() || (actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID()) || !validUUID(functionID) || !validUUID(revisionID) {
		return Function{}, ErrInvalid
	}
	if !scope.HasPermission(PermissionManage) {
		return Function{}, ErrDenied
	}
	now := s.now().UTC()
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return Function{}, ErrUnavailable
	}
	defer tx.Rollback()
	current, err := auth.RequireProjectPermissionTx(ctx, tx, scope, PermissionManage)
	if err != nil || current.Principal() != actor.Principal() {
		return Function{}, ErrDenied
	}
	if err := s.auth.RequireRecentPasswordTx(ctx, tx, actor); err != nil {
		return Function{}, err
	}
	query := `SELECT id,name,created_at,updated_at FROM functions WHERE project_id=? AND id=?`
	if tx.Dialect() == dbx.Postgres {
		query += ` FOR UPDATE`
	}
	var item Function
	var createdValue, updatedValue any
	if err := tx.QueryRowContext(ctx, query, scope.ProjectID(), functionID).Scan(&item.ID, &item.Name, &createdValue, &updatedValue); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Function{}, ErrNotFound
		}
		return Function{}, ErrUnavailable
	}
	var target string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM function_revisions WHERE project_id=? AND function_id=? AND id=?`, scope.ProjectID(), functionID, revisionID).Scan(&target); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Function{}, ErrNotFound
		}
		return Function{}, ErrUnavailable
	}
	var previous string
	previousErr := tx.QueryRowContext(ctx, `SELECT revision_id FROM function_activations WHERE project_id=? AND function_id=?`, scope.ProjectID(), functionID).Scan(&previous)
	if previousErr != nil && !errors.Is(previousErr, sql.ErrNoRows) {
		return Function{}, ErrUnavailable
	}
	if previous == revisionID {
		return Function{}, ErrConflict
	}
	action := "function.activate"
	if previousErr == nil {
		action = "function.rollback"
	}
	metadata, err := functionAudit(ctx, action, functionID)
	if err != nil {
		return Function{}, ErrUnavailable
	}
	updated := timeParam(tx.Dialect(), now)
	if _, err := tx.ExecContext(ctx, `INSERT INTO function_activations(project_id,function_id,revision_id,updated_at) VALUES(?,?,?,?) ON CONFLICT(project_id,function_id) DO UPDATE SET revision_id=excluded.revision_id,updated_at=excluded.updated_at`, scope.ProjectID(), functionID, revisionID, updated); err != nil {
		return Function{}, ErrUnavailable
	}
	if _, err := tx.ExecContext(ctx, `UPDATE functions SET updated_at=? WHERE project_id=? AND id=?`, updated, scope.ProjectID(), functionID); err != nil {
		return Function{}, ErrUnavailable
	}
	if _, err := s.audit.AppendProjectTx(ctx, tx, current, metadata); err != nil {
		return Function{}, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return Function{}, ErrUnavailable
	}
	item.ProjectID, item.ActiveRevisionID = scope.ProjectID(), revisionID
	item.CreatedAt, err = parseTimeValue(s.db.Dialect(), createdValue)
	if err != nil {
		return Function{}, ErrUnavailable
	}
	item.UpdatedAt, err = parseTimeValue(s.db.Dialect(), updatedValue)
	if err != nil {
		return Function{}, ErrUnavailable
	}
	item.UpdatedAt = now
	return item, nil
}

func (s *Service) List(ctx context.Context, scope identity.ProjectScope, limit int) ([]Function, error) {
	if s == nil || s.db == nil || !scope.Valid() || !scope.HasPermission(PermissionManage) || limit < 1 || limit > MaxListLimit {
		return nil, ErrDenied
	}
	tx, err := s.authorizedReadTx(ctx, scope)
	if err != nil {
		return nil, ErrDenied
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT f.id,f.project_id,f.name,COALESCE(a.revision_id,''),f.created_at,f.updated_at FROM functions f LEFT JOIN function_activations a ON a.project_id=f.project_id AND a.function_id=f.id WHERE f.project_id=? ORDER BY f.name,f.id LIMIT ?`, scope.ProjectID(), limit)
	if err != nil {
		return nil, ErrUnavailable
	}
	items := make([]Function, 0)
	for rows.Next() {
		var item Function
		var created, updated any
		if err := rows.Scan(&item.ID, &item.ProjectID, &item.Name, &item.ActiveRevisionID, &created, &updated); err != nil {
			return nil, ErrUnavailable
		}
		item.CreatedAt, err = parseTimeValue(s.db.Dialect(), created)
		if err != nil {
			return nil, ErrUnavailable
		}
		item.UpdatedAt, err = parseTimeValue(s.db.Dialect(), updated)
		if err != nil {
			return nil, ErrUnavailable
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, ErrUnavailable
	}
	if err := rows.Close(); err != nil {
		return nil, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return nil, ErrUnavailable
	}
	return items, nil
}

func (s *Service) ListRevisions(ctx context.Context, scope identity.ProjectScope, functionID string, limit int) ([]Revision, error) {
	if s == nil || s.db == nil || !scope.Valid() || !scope.HasPermission(PermissionManage) || !validUUID(functionID) || limit < 1 || limit > MaxListLimit {
		return nil, ErrDenied
	}
	tx, err := s.authorizedReadTx(ctx, scope)
	if err != nil {
		return nil, ErrDenied
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM functions WHERE project_id=? AND id=?`, scope.ProjectID(), functionID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, ErrUnavailable
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,function_id,version,artifact_digest,manifest_json,created_at FROM function_revisions WHERE project_id=? AND function_id=? ORDER BY version DESC LIMIT ?`, scope.ProjectID(), functionID, limit)
	if err != nil {
		return nil, ErrUnavailable
	}
	items := make([]Revision, 0)
	for rows.Next() {
		var item Revision
		var digest, manifest []byte
		var created any
		if err := rows.Scan(&item.ID, &item.FunctionID, &item.Version, &digest, &manifest, &created); err != nil {
			return nil, ErrUnavailable
		}
		if len(digest) != sha256.Size || json.Unmarshal(manifest, &item.Manifest) != nil {
			return nil, ErrUnavailable
		}
		item.ArtifactDigest = hex.EncodeToString(digest)
		item.CreatedAt, err = parseTimeValue(s.db.Dialect(), created)
		if err != nil {
			return nil, ErrUnavailable
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, ErrUnavailable
	}
	if err := rows.Close(); err != nil {
		return nil, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return nil, ErrUnavailable
	}
	return items, nil
}

func (s *Service) authorizedReadTx(ctx context.Context, scope identity.ProjectScope) (*dbx.Tx, error) {
	tx, err := s.db.BeginReadTx(ctx)
	if err != nil {
		return nil, ErrUnavailable
	}
	current, err := auth.RequireProjectPermissionTx(ctx, tx, scope, PermissionManage)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if !current.HasPermission(PermissionManage) {
		_ = tx.Rollback()
		return nil, ErrDenied
	}
	return tx, nil
}

func functionAudit(ctx context.Context, action, id string) (audit.Metadata, error) {
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return audit.Metadata{}, err
	}
	return audit.Metadata{Action: action, TargetType: "function", TargetID: id, Outcome: "success", RequestID: requestID}, nil
}

func reserveFunctionUsage(ctx context.Context, tx *dbx.Tx, projectID string, functions int64, artifactBytes int64) error {
	query := `INSERT INTO function_usage(project_id,function_count,artifact_bytes) VALUES(?,?,?) ON CONFLICT(project_id) DO UPDATE SET function_count=function_count+excluded.function_count,artifact_bytes=artifact_bytes+excluded.artifact_bytes WHERE function_count+excluded.function_count<=? AND artifact_bytes+excluded.artifact_bytes<=?`
	if tx.Dialect() == dbx.Postgres {
		query = `INSERT INTO function_usage(project_id,function_count,artifact_bytes) VALUES(?,?,?) ON CONFLICT(project_id) DO UPDATE SET function_count=function_usage.function_count+excluded.function_count,artifact_bytes=function_usage.artifact_bytes+excluded.artifact_bytes WHERE function_usage.function_count+excluded.function_count<=? AND function_usage.artifact_bytes+excluded.artifact_bytes<=?`
	}
	result, err := tx.ExecContext(ctx, query, projectID, functions, artifactBytes, MaxFunctionsPerProject, MaxArtifactBytesPerProject)
	if err != nil {
		return ErrUnavailable
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return ErrUnavailable
	}
	if changed != 1 {
		return ErrQuota
	}
	return nil
}

func validName(name string) bool { return len(name) <= MaxNameBytes && namePattern.MatchString(name) }
func validUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}
func timeParam(dialect dbx.Dialect, value time.Time) any {
	if dialect == dbx.Postgres {
		return value
	}
	return value.Format(time.RFC3339Nano)
}

func parseTimeValue(dialect dbx.Dialect, value any) (time.Time, error) {
	if dialect == dbx.Postgres {
		if t, ok := value.(time.Time); ok {
			return t.UTC(), nil
		}
	}
	s, ok := value.(string)
	if !ok {
		return time.Time{}, ErrUnavailable
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, ErrUnavailable
	}
	return parsed.UTC(), nil
}

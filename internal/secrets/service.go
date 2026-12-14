package secrets

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const (
	PermissionManage = "secret.manage"
	PermissionRead   = "secret.manage"
	MaxNameBytes     = 128
	MaxListLimit     = 200
)

var (
	ErrDenied         = errors.New("secret access denied")
	ErrInvalidService = errors.New("invalid secret input")
	ErrNotFound       = errors.New("secret not found")
	ErrConflict       = errors.New("secret already exists")
	ErrUnavailable    = errors.New("secret service unavailable")
	secretNameRE      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,127}$`)
)

type Secret struct {
	ID            string    `json:"id"`
	ProjectID     string    `json:"project_id"`
	Name          string    `json:"name"`
	ActiveVersion int64     `json:"active_version"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type Keyring interface {
	Active() Key
	ByID(string) (Key, bool)
}

type Service struct {
	db     *dbx.DB
	audit  *audit.Repository
	keys   Keyring
	random io.Reader
	now    func() time.Time
}

func NewService(db *dbx.DB, keys Keyring) (*Service, error) {
	if db == nil || keys == nil {
		return nil, ErrInvalid
	}
	active := keys.Active()
	defer clear(active.Bytes)
	if !validKey(active) {
		return nil, ErrInvalid
	}
	return &Service{db: db, audit: audit.NewRepository(db), keys: keys, random: nil, now: time.Now}, nil
}

func (s *Service) Create(ctx context.Context, actor auth.AuthenticatedPrincipal, scope identity.ProjectScope, name string, value []byte) (Secret, error) {
	if s == nil || s.db == nil || actor.SessionID() == "" || actor.Principal() != scope.Principal() || (actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID()) || !validName(name) || len(value) > MaxSecretValueBytes {
		return Secret{}, ErrInvalidService
	}
	if !scope.HasPermission(PermissionManage) {
		return Secret{}, ErrDenied
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Secret{}, ErrUnavailable
	}
	now := s.now().UTC()
	active := s.keys.Active()
	encrypted, err := Seal(s.random, active, scope.ProjectID(), id.String(), 1, value)
	clear(active.Bytes)
	if err != nil {
		return Secret{}, ErrInvalidService
	}
	metadata, err := secretAudit(ctx, "secret.create")
	if err != nil {
		return Secret{}, err
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return Secret{}, ErrUnavailable
	}
	defer tx.Rollback()
	current, err := auth.RequireProjectPermissionTx(ctx, tx, scope, PermissionManage)
	if err != nil || current.Principal() != actor.Principal() {
		return Secret{}, ErrDenied
	}
	created, err := s.createTx(ctx, tx, current, id.String(), name, 1, encrypted, now, metadata)
	if err != nil {
		return Secret{}, err
	}
	if err := tx.Commit(); err != nil {
		return Secret{}, ErrUnavailable
	}
	return created, nil
}

func (s *Service) AddVersion(ctx context.Context, actor auth.AuthenticatedPrincipal, scope identity.ProjectScope, secretID string, value []byte) (Secret, error) {
	if s == nil || s.db == nil || actor.SessionID() == "" || actor.Principal() != scope.Principal() || (actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID()) || !validUUID(secretID) || len(value) > MaxSecretValueBytes {
		return Secret{}, ErrInvalidService
	}
	if !scope.HasPermission(PermissionManage) {
		return Secret{}, ErrDenied
	}
	metadata, err := secretAudit(ctx, "secret.version.create")
	if err != nil {
		return Secret{}, err
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return Secret{}, ErrUnavailable
	}
	defer tx.Rollback()
	current, err := auth.RequireProjectPermissionTx(ctx, tx, scope, PermissionManage)
	if err != nil || current.Principal() != actor.Principal() {
		return Secret{}, ErrDenied
	}
	var item Secret
	var createdAt, updatedAt any
	query := `SELECT id, project_id, name, active_version, created_at, updated_at FROM secrets WHERE project_id=? AND id=? AND revoked_at IS NULL`
	if tx.Dialect() == dbx.Postgres {
		query += ` FOR UPDATE`
	}
	if err := tx.QueryRowContext(ctx, query, scope.ProjectID(), secretID).Scan(&item.ID, &item.ProjectID, &item.Name, &item.ActiveVersion, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Secret{}, ErrNotFound
		}
		return Secret{}, ErrUnavailable
	}
	item.CreatedAt, err = parseTimeValue(tx.Dialect(), createdAt)
	if err != nil {
		return Secret{}, ErrUnavailable
	}
	item.UpdatedAt, err = parseTimeValue(tx.Dialect(), updatedAt)
	if err != nil {
		return Secret{}, ErrUnavailable
	}
	version := item.ActiveVersion + 1
	active := s.keys.Active()
	encrypted, err := Seal(s.random, active, item.ProjectID, item.ID, version, value)
	clear(active.Bytes)
	if err != nil {
		return Secret{}, ErrInvalid
	}
	now := s.now().UTC()
	if err := s.insertVersion(ctx, tx, item.ProjectID, item.ID, version, encrypted, now); err != nil {
		return Secret{}, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE secrets SET active_version=?, updated_at=? WHERE project_id=? AND id=? AND active_version=?`, version, timeParam(tx.Dialect(), now), item.ProjectID, item.ID, item.ActiveVersion)
	if err != nil {
		return Secret{}, ErrUnavailable
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return Secret{}, ErrConflict
	}
	if _, err := s.audit.AppendProjectTx(ctx, tx, current, targetAudit(metadata, item.ID)); err != nil {
		return Secret{}, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return Secret{}, ErrUnavailable
	}
	item.ActiveVersion = version
	item.UpdatedAt = now
	return item, nil
}

func (s *Service) List(ctx context.Context, scope identity.ProjectScope, limit int) ([]Secret, error) {
	items, _, _, _, err := s.ListPage(ctx, scope, "", "", limit)
	return items, err
}

// ListPage returns visible secret metadata ordered by name and ID. The
// continuation position must be the last item's name and ID from this page.
func (s *Service) ListPage(ctx context.Context, scope identity.ProjectScope, afterName, afterID string, limit int) ([]Secret, string, string, bool, error) {
	if s == nil || s.db == nil || !scope.Valid() || !scope.HasPermission(PermissionRead) || limit < 1 || limit > MaxListLimit {
		return nil, "", "", false, ErrDenied
	}
	tx, err := s.db.BeginReadTx(ctx)
	if err != nil {
		return nil, "", "", false, ErrUnavailable
	}
	defer tx.Rollback()
	current, err := auth.RequireProjectPermissionTx(ctx, tx, scope, PermissionRead)
	if err != nil || !current.HasPermission(PermissionRead) {
		return nil, "", "", false, ErrDenied
	}
	query := `SELECT id, project_id, name, active_version, created_at, updated_at FROM secrets WHERE project_id=? AND revoked_at IS NULL AND (name > ? OR (name = ? AND id > ?)) ORDER BY name, id LIMIT ?`
	args := []any{scope.ProjectID(), afterName, afterName, afterID, limit + 1}
	if tx.Dialect() == dbx.Postgres {
		query = `SELECT id, project_id, name, active_version, created_at, updated_at FROM secrets WHERE project_id=? AND revoked_at IS NULL AND (name > ? OR (name = ? AND (NULLIF(?, '') IS NULL OR id > NULLIF(?, '')::uuid))) ORDER BY name, id LIMIT ?`
		args = []any{scope.ProjectID(), afterName, afterName, afterID, afterID, limit + 1}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", "", false, ErrUnavailable
	}
	defer rows.Close()
	items := make([]Secret, 0, limit+1)
	for rows.Next() {
		var item Secret
		var created, updated any
		if err := rows.Scan(&item.ID, &item.ProjectID, &item.Name, &item.ActiveVersion, &created, &updated); err != nil {
			return nil, "", "", false, ErrUnavailable
		}
		item.CreatedAt, err = parseTimeValue(s.db.Dialect(), created)
		if err != nil {
			return nil, "", "", false, ErrUnavailable
		}
		item.UpdatedAt, err = parseTimeValue(s.db.Dialect(), updated)
		if err != nil {
			return nil, "", "", false, ErrUnavailable
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, "", "", false, ErrUnavailable
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	var nextName, nextID string
	if len(items) > 0 {
		last := items[len(items)-1]
		nextName, nextID = last.Name, last.ID
	}
	if err := tx.Commit(); err != nil {
		return nil, "", "", false, ErrUnavailable
	}
	return items, nextName, nextID, more, nil
}

// Revoke stops metadata listing and future version creation while retaining
// encrypted versions and key wrappings for the configured retention policy.
func (s *Service) Revoke(ctx context.Context, actor auth.AuthenticatedPrincipal, scope identity.ProjectScope, secretID string) error {
	if s == nil || s.db == nil || actor.SessionID() == "" || actor.Principal() != scope.Principal() || (actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID()) || !validUUID(secretID) {
		return ErrInvalidService
	}
	if !scope.HasPermission(PermissionManage) {
		return ErrDenied
	}
	metadata, err := secretAudit(ctx, "secret.revoke")
	if err != nil {
		return err
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return ErrUnavailable
	}
	defer tx.Rollback()
	current, err := auth.RequireProjectPermissionTx(ctx, tx, scope, PermissionManage)
	if err != nil || current.Principal() != actor.Principal() {
		return ErrDenied
	}
	result, err := tx.ExecContext(ctx, `UPDATE secrets SET revoked_at=? WHERE project_id=? AND id=? AND revoked_at IS NULL`, timeParam(tx.Dialect(), s.now().UTC()), scope.ProjectID(), secretID)
	if err != nil {
		return ErrUnavailable
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return ErrUnavailable
	}
	if changed != 1 {
		return ErrNotFound
	}
	if _, err := s.audit.AppendProjectTx(ctx, tx, current, targetAudit(metadata, secretID)); err != nil {
		return ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) createTx(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, id, name string, version int64, encrypted Ciphertext, now time.Time, metadata audit.Metadata) (Secret, error) {
	created := timeParam(tx.Dialect(), now)
	if _, err := tx.ExecContext(ctx, `INSERT INTO secrets(project_id,id,name,active_version,created_at,updated_at) VALUES(?,?,?,?,?,?)`, scope.ProjectID(), id, name, version, created, created); err != nil {
		var existing string
		if lookupErr := tx.QueryRowContext(ctx, `SELECT id FROM secrets WHERE project_id=? AND name=?`, scope.ProjectID(), name).Scan(&existing); lookupErr == nil {
			return Secret{}, ErrConflict
		}
		return Secret{}, ErrUnavailable
	}
	if err := s.insertVersion(ctx, tx, scope.ProjectID(), id, version, encrypted, now); err != nil {
		return Secret{}, err
	}
	if _, err := s.audit.AppendProjectTx(ctx, tx, scope, targetAudit(metadata, id)); err != nil {
		return Secret{}, ErrUnavailable
	}
	return Secret{ID: id, ProjectID: scope.ProjectID(), Name: name, ActiveVersion: version, CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Service) insertVersion(ctx context.Context, tx *dbx.Tx, projectID, secretID string, version int64, encrypted Ciphertext, now time.Time) error {
	created := timeParam(tx.Dialect(), now)
	if _, err := tx.ExecContext(ctx, `INSERT INTO secret_versions(project_id,secret_id,version,format_version,nonce,ciphertext,created_at) VALUES(?,?,?,?,?,?,?)`, projectID, secretID, version, encrypted.FormatVersion, encrypted.Nonce, encrypted.Data, created); err != nil {
		return ErrUnavailable
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO secret_key_wrappings(project_id,secret_id,version,key_id,nonce,wrapped_key,created_at) VALUES(?,?,?,?,?,?,?)`, projectID, secretID, version, encrypted.WrappedKey.KeyID, encrypted.WrappedKey.Nonce, encrypted.WrappedKey.Ciphertext, created); err != nil {
		return ErrUnavailable
	}
	return nil
}

func secretAudit(ctx context.Context, action string) (audit.Metadata, error) {
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return audit.Metadata{}, err
	}
	return audit.Metadata{Action: action, TargetType: "secret", Outcome: "success", RequestID: requestID}, nil
}

func targetAudit(metadata audit.Metadata, targetID string) audit.Metadata {
	metadata.TargetID = targetID
	return metadata
}

func validName(name string) bool {
	return secretNameRE.MatchString(name) && strings.TrimSpace(name) == name
}

func validUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func timeParam(dialect dbx.Dialect, value time.Time) any {
	if dialect == dbx.Postgres {
		return value.UTC()
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func parseTimeValue(dialect dbx.Dialect, value any) (time.Time, error) {
	if dialect == dbx.Postgres {
		if parsed, ok := value.(time.Time); ok {
			return parsed.UTC(), nil
		}
	}
	if text, ok := value.(string); ok {
		return time.Parse(time.RFC3339Nano, text)
	}
	if raw, ok := value.([]byte); ok {
		return time.Parse(time.RFC3339Nano, string(raw))
	}
	return time.Time{}, ErrInvalidService
}

package auth

import (
	"context"
	"database/sql"
	"errors"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

type BrowserState struct {
	ID, ProjectID                 string
	AccessCurrent, RecentPassword bool
}

// ProbeBrowserSession identifies the current cookie pair without rotating it.
// Expired access may still identify its renewable session. A consumed refresh
// credential, a mismatched pair or a disabled account yields no session ID.
func (s *Service) ProbeBrowserSession(ctx context.Context, access, refresh string) (BrowserState, error) {
	accessHash, err := credentialHash(access)
	if err != nil {
		return BrowserState{}, ErrInvalidCredentials
	}
	refreshHash, err := credentialHash(refresh)
	if err != nil {
		return BrowserState{}, ErrInvalidCredentials
	}
	var state BrowserState
	proof := dbx.Timestamp{Layout: authTimeLayout}
	now := s.now().UTC()
	query := `SELECT s.id,coalesce(s.project_id,''),s.access_expires_at>?1,s.password_verified_at FROM sessions s
 JOIN session_refresh_tokens r ON r.session_id=s.id AND r.family_id=s.family_id AND r.token_hash=s.refresh_hash
 WHERE s.access_hash=?2 AND s.refresh_hash=?3 AND s.revoked_at IS NULL AND s.expires_at>?1
 AND r.consumed_at IS NULL AND r.expires_at>?1 AND (
  (s.principal_type='operator' AND s.project_id IS NULL AND EXISTS
   (SELECT 1 FROM operators WHERE id=s.principal_id AND status='active'))
  OR (s.principal_type='user' AND EXISTS
   (SELECT 1 FROM users WHERE project_id=s.project_id AND id=s.principal_id AND status='active' AND verified_at IS NOT NULL))
 )`
	var reader authQueryRower = s.db
	if s.db.Dialect() == dbx.Postgres {
		query = `SELECT s.id,coalesce(s.project_id::text,''),s.access_expires_at>$1,s.password_verified_at FROM sessions s
 JOIN session_refresh_tokens r ON r.session_id=s.id AND r.family_id=s.family_id AND r.token_hash=s.refresh_hash
 WHERE s.access_hash=$2 AND s.refresh_hash=$3 AND s.revoked_at IS NULL AND s.expires_at>$1
 AND r.consumed_at IS NULL AND r.expires_at>$1 AND (
  (s.principal_type='operator' AND s.project_id IS NULL AND EXISTS
   (SELECT 1 FROM operators WHERE id=s.principal_id AND status='active'))
  OR (s.principal_type='user' AND EXISTS
   (SELECT 1 FROM users WHERE project_id=s.project_id AND id=s.principal_id AND status='active' AND verified_at IS NOT NULL))
 )`
		reader = s.db.Native()
	}
	err = reader.QueryRowContext(ctx, query, authTimeParam(s.db.Dialect(), now), accessHash[:], refreshHash[:]).Scan(&state.ID, &state.ProjectID, &state.AccessCurrent, &proof)
	if errors.Is(err, sql.ErrNoRows) {
		return BrowserState{}, ErrInvalidCredentials
	}
	state.RecentPassword = state.AccessCurrent && passwordProofCurrent(proof.String, now)
	return state, err
}

package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/k18labs/nucleus/internal/identity"
)

// RecoverProjectUploads claims each abandoned reservation before removing its
// bytes. If completion wins the database race, the completed blob is preserved.
// A crash after release but before removal is safe because released uploads are
// included in the next recovery scan.
func (s *Service) RecoverProjectUploads(ctx context.Context, scope identity.ProjectScope) error {
	if !scope.Valid() || scope.Principal().Type() != identity.PrincipalService {
		return ErrDenied
	}
	after := ""
	for {
		items, err := s.repo.ListRecoverableUploads(ctx, scope, after, MaxListLimit)
		if err != nil {
			return err
		}
		for _, u := range items {
			m, err := metadata(ctx, "upload.recover", "upload")
			if err != nil {
				return err
			}
			if _, err = s.repo.ReleaseUpload(ctx, scope, u.BucketID, u.ID, s.now(), m); err != nil {
				if errors.Is(err, ErrConflict) {
					// Completion changed the reservation to completed after this
					// scan. Never remove bytes based on the stale snapshot.
					after = u.ID
					continue
				}
				return err
			}
			if !u.hasReadyBlob {
				if err = s.blobs.Remove(ctx, BlobKey{ProjectID: scope.ProjectID(), ID: u.ID}); err != nil {
					return err
				}
			}
			after = u.ID
		}
		if len(items) < MaxListLimit {
			return nil
		}
	}
}

// RecoverProjectObjectDeletions retries committed metadata deletions whose
// blob removal did not complete, retaining each journal entry until removal
// and journal acknowledgement both succeed.
func (s *Service) RecoverProjectObjectDeletions(ctx context.Context, scope identity.ProjectScope) error {
	if !scope.Valid() || scope.Principal().Type() != identity.PrincipalService {
		return ErrDenied
	}
	after := ""
	for {
		ids, err := s.repo.ListDeleteRecovery(ctx, scope, after, MaxListLimit)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.blobs.Remove(ctx, BlobKey{ProjectID: scope.ProjectID(), ID: id}); err != nil {
				return fmt.Errorf("remove deleted object bytes: %w", err)
			}
			if err := s.repo.CompleteDeleteRecovery(ctx, scope, id); err != nil {
				return err
			}
			after = id
		}
		if len(ids) < MaxListLimit {
			return nil
		}
	}
}

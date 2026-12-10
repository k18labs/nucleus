package storage

import (
	"context"

	"github.com/k18labs/nucleus/internal/identity"
)

// RecoverProjectUploads runs at startup under exclusive database and blob
// locks. Remove bytes first so an interrupted recovery can retry safely.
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
			if !u.hasReadyBlob {
				if err = s.blobs.Remove(ctx, BlobKey{ProjectID: scope.ProjectID(), ID: u.ID}); err != nil {
					return err
				}
			}
			m, err := metadata(ctx, "upload.recover", "upload")
			if err != nil {
				return err
			}
			if _, err = s.repo.ReleaseUpload(ctx, scope, u.BucketID, u.ID, s.now(), m); err != nil {
				return err
			}
			after = u.ID
		}
		if len(items) < MaxListLimit {
			return nil
		}
	}
}

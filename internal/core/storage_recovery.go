package core

import (
	"context"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/storage"
)

func recoverUploads(ctx context.Context, catalog projects.Repository, files *storage.Service) error {
	const limit = 100
	after := ""
	for {
		ids, err := catalog.ListIDs(ctx, after, limit)
		if err != nil {
			return err
		}
		for _, id := range ids {
			scope, err := identity.NewStorageRecoveryScope(id)
			if err != nil {
				return err
			}
			if err := files.RecoverProjectUploads(ctx, scope); err != nil {
				return err
			}
			after = id
		}
		if len(ids) < limit {
			return nil
		}
	}
}

package core

import (
	"context"
	"log/slog"
	"time"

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
			if err := files.RecoverProjectObjectDeletions(ctx, scope); err != nil {
				return err
			}
			after = id
		}
		if len(ids) < limit {
			return nil
		}
	}
}

const storageDeletionRecoveryInterval = time.Minute
const storageRecoveryProjectPageLimit = 100
const storageRecoveryRunTimeout = 5 * time.Minute

func runStorageDeletionRecovery(ctx context.Context, catalog projects.Repository, files *storage.Service, logger *slog.Logger) {
	runPeriodicStorageDeletionRecovery(ctx, time.NewTicker(storageDeletionRecoveryInterval), catalog, files, logger, recoverObjectDeletions)
}

type storageDeletionRecoveryFunc func(context.Context, projects.Repository, *storage.Service) error

func runPeriodicStorageDeletionRecovery(ctx context.Context, ticker *time.Ticker, catalog projects.Repository, files *storage.Service, logger *slog.Logger, recover storageDeletionRecoveryFunc) {
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runCtx, cancel := context.WithTimeout(ctx, storageRecoveryRunTimeout)
			err := recover(runCtx, catalog, files)
			cancel()
			if err != nil && ctx.Err() == nil {
				logger.Error("storage deletion recovery failed", "error", err)
			}
		}
	}
}

func recoverObjectDeletions(ctx context.Context, catalog projects.Repository, files *storage.Service) error {
	after := ""
	for {
		ids, err := catalog.ListIDs(ctx, after, storageRecoveryProjectPageLimit)
		if err != nil {
			return err
		}
		for _, id := range ids {
			scope, err := identity.NewStorageRecoveryScope(id)
			if err != nil {
				return err
			}
			if err := files.RecoverProjectObjectDeletions(ctx, scope); err != nil {
				return err
			}
			after = id
		}
		if len(ids) < storageRecoveryProjectPageLimit {
			return nil
		}
	}
}

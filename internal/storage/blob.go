package storage

import (
	"context"
	"crypto/sha256"
	"io"
)

// StagedBlob exposes the size and SHA-256 digest measured by Stage.
// The store that issued the value can use it to commit the staged data.
type StagedBlob interface {
	Size() int64
	Digest() [sha256.Size]byte
}

// RecoveryReport counts staging entries removed or preserved by Reconcile.
type RecoveryReport struct {
	Removed   int
	Preserved int
}

// BlobStore holds object bytes independently of project-scoped metadata.
// Its upload and blob identifiers are opaque, server-generated UUIDs.
type BlobStore interface {
	Stage(ctx context.Context, uploadID string, src io.Reader, maxBytes int64) (StagedBlob, error)
	// Commit returns ErrConflict when the destination already exists and
	// preserves it. Other I/O errors can occur after publication, so callers
	// must clean up their uniquely allocated blob ID on those errors.
	Commit(ctx context.Context, staged StagedBlob, blobID string) error
	Open(ctx context.Context, blobID string) (io.ReadCloser, error)
	Remove(ctx context.Context, blobID string) error
	Reconcile(ctx context.Context, liveUploadIDs map[string]struct{}) (RecoveryReport, error)
	Close() error
}

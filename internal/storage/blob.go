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

// CommitError describes a failed commit. Published is true only if the
// failed call created the destination entry.
type CommitError struct {
	Published bool
	Err       error
}

func (e *CommitError) Error() string {
	if e.Err == nil {
		return "commit blob failed"
	}
	return e.Err.Error()
}

func (e *CommitError) Unwrap() error { return e.Err }

// BlobStore holds object bytes independently of project-scoped metadata.
// Its upload and blob identifiers are opaque, server-generated UUIDs.
type BlobStore interface {
	Stage(ctx context.Context, uploadID string, src io.Reader, maxBytes int64) (StagedBlob, error)
	// A destination collision detected by Commit returns an error matching
	// ErrConflict. A failed commit authorizes removal of the destination only
	// when its CommitError reports Published, which is false for collisions.
	Commit(ctx context.Context, staged StagedBlob, blobID string) error
	// Discard releases only the token-owned staging entry, including a leftover
	// staging link after publication. Repeated discard of that token is safe.
	Discard(ctx context.Context, staged StagedBlob) error
	Open(ctx context.Context, blobID string) (io.ReadCloser, error)
	Remove(ctx context.Context, blobID string) error
	Reconcile(ctx context.Context, liveUploadIDs map[string]struct{}) (RecoveryReport, error)
	Close() error
}

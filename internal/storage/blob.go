package storage

import (
	"context"
	"crypto/sha256"
	"io"

	"github.com/google/uuid"
)

// BlobKey identifies staged or committed bytes within a project.
type BlobKey struct {
	ProjectID string
	ID        string
}

// UploadKey identifies a live staging reservation within a project.
type UploadKey struct {
	ProjectID string
	ID        string
}

// Valid reports whether the key contains a safe project identifier and a
// canonical, nonzero opaque UUID.
func (key BlobKey) Valid() bool {
	if len(key.ProjectID) < 1 || len(key.ProjectID) > 64 {
		return false
	}
	for _, c := range key.ProjectID {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	id, err := uuid.Parse(key.ID)
	return err == nil && id != uuid.Nil && id.String() == key.ID
}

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
	Stage(ctx context.Context, key BlobKey, src io.Reader, maxBytes int64) (StagedBlob, error)
	// A destination collision detected by Commit returns an error matching
	// ErrConflict. A failed commit authorizes removal of the destination only
	// when its CommitError reports Published, which is false for collisions.
	Commit(ctx context.Context, staged StagedBlob, key BlobKey) error
	// Discard releases only the token-owned staging entry, including a leftover
	// staging link after publication. Repeated discard of that token is safe.
	Discard(ctx context.Context, staged StagedBlob) error
	Open(ctx context.Context, key BlobKey) (io.ReadCloser, error)
	Remove(ctx context.Context, key BlobKey) error
	// Reconcile uses a complete live snapshot for the adapter's configured
	// recovery scope. An empty map means no live uploads in that scope.
	Reconcile(ctx context.Context, live map[UploadKey]struct{}) (RecoveryReport, error)
	Close() error
}

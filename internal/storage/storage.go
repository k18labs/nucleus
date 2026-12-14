// Package storage defines project-scoped object storage metadata.
package storage

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
)

var (
	ErrDenied            = errors.New("storage access denied")
	ErrUnavailable       = errors.New("object bytes unavailable")
	ErrDigestMismatch    = errors.New("object digest differs from expected SHA-256")
	ErrInvalid           = errors.New("invalid storage argument")
	ErrNotFound          = errors.New("storage resource not found")
	ErrConflict          = errors.New("storage resource conflicts with existing state")
	ErrObjectTooLarge    = errors.New("object exceeds maximum size")
	ErrBucketQuota       = errors.New("bucket storage quota exceeded")
	ErrProjectQuota      = errors.New("project storage quota exceeded")
	ErrConcurrentUploads = errors.New("project concurrent upload limit exceeded")
	ErrUploadExpired     = errors.New("upload reservation expired")
	ErrSizeMismatch      = errors.New("object size differs from reservation")
)

const MaxListLimit = 200

type Limits struct {
	MaxObjectBytes       int64
	BucketQuotaBytes     int64
	ProjectQuotaBytes    int64
	MaxConcurrentUploads int
	ReservationTTL       time.Duration
}

// QuotaStats is the aggregate installation storage usage. It contains no
// project, bucket, or object identifiers and is suitable for operator metrics.
type QuotaStats struct {
	CommittedBytes int64
	ReservedBytes  int64
	QuotaBytes     int64
}

type Bucket struct {
	ProjectID     string
	ID            string
	Name          string
	QuotaBytes    int64
	PolicyVersion int64
	CreatedAt     time.Time
}

type ObjectStatus string

const ObjectReady ObjectStatus = "ready"

type Object struct {
	ProjectID   string
	BucketID    string
	ID          string
	ObjectKey   string
	BlobID      string
	Size        int64
	Digest      [sha256.Size]byte
	ContentType string
	Status      ObjectStatus
	Version     int64
	CreatedAt   time.Time
}

type UploadState string

const (
	UploadReserved  UploadState = "reserved"
	UploadCompleted UploadState = "completed"
	UploadReleased  UploadState = "released"
	UploadExpired   UploadState = "expired"
)

type Upload struct {
	// Historical blob IDs could overlap an unrelated reservation. Recovery must
	// preserve bytes referenced by ready metadata anywhere in the installation.
	hasReadyBlob bool
	ProjectID    string
	BucketID     string
	ID           string
	ExpectedSize int64
	ExpiresAt    time.Time
	State        UploadState
	CreatedAt    time.Time
}

// ObjectCompletion describes a blob the application has already verified and
// committed to the adapter. ObjectKey is display metadata. BlobID is an opaque
// server-generated adapter identifier.
type ObjectCompletion struct {
	PolicyVersion int64 // bucket policy observed before authorizing completion
	ObjectKey     string
	BlobID        string
	Size          int64
	Digest        [sha256.Size]byte
	ContentType   string
}

// Repository requires an authenticated project scope on every operation. Its
// callers apply permissions and resource policy before invoking it. List
// methods return up to limit entries in ascending ID order after afterID.
// An empty afterID starts at the first entry. Reservation creation and
// completion evaluate time once they can write.
type Repository interface {
	StorageStats(context.Context, time.Time) (QuotaStats, error)
	CreateBucket(ctx context.Context, scope identity.ProjectScope, name string, now time.Time, metadata audit.Metadata) (Bucket, error)
	ListVisibleBuckets(ctx context.Context, scope identity.ProjectScope, afterID string, limit int, exceptions []string, wildcard bool) ([]Bucket, error)
	GetBucket(ctx context.Context, scope identity.ProjectScope, bucketID string) (Bucket, error)
	ListBuckets(ctx context.Context, scope identity.ProjectScope, afterID string, limit int) ([]Bucket, error)

	GetObjectByBlobID(ctx context.Context, scope identity.ProjectScope, bucketID, blobID string) (Object, error)
	GetObject(ctx context.Context, scope identity.ProjectScope, bucketID, objectID string) (Object, error)
	ListObjects(ctx context.Context, scope identity.ProjectScope, bucketID, afterID string, limit int) ([]Object, error)
	DeleteObject(ctx context.Context, scope identity.ProjectScope, bucketID, objectID string, metadata audit.Metadata) (Object, error)
	ListDeleteRecovery(ctx context.Context, scope identity.ProjectScope, afterBlobID string, limit int) ([]string, error)
	CompleteDeleteRecovery(ctx context.Context, scope identity.ProjectScope, blobID string) error

	ReserveUpload(ctx context.Context, scope identity.ProjectScope, bucketID string, expectedSize int64, metadata audit.Metadata) (Upload, error)
	ListRecoverableUploads(ctx context.Context, scope identity.ProjectScope, afterID string, limit int) ([]Upload, error)
	GetUpload(ctx context.Context, scope identity.ProjectScope, bucketID, uploadID string, now time.Time) (Upload, error)
	CompleteUpload(ctx context.Context, scope identity.ProjectScope, bucketID, uploadID string, object ObjectCompletion, metadata audit.Metadata) (Object, error)
	ReleaseUpload(ctx context.Context, scope identity.ProjectScope, bucketID, uploadID string, now time.Time, metadata audit.Metadata) (Upload, error)
	CountActiveUploads(ctx context.Context, scope identity.ProjectScope, now time.Time) (int, error)
}

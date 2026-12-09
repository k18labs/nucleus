package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
)

var testNow = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

func storageFixture(t *testing.T, limits Limits) (*sql.DB, Repository, identity.ProjectScope, identity.ProjectScope) {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	principal, err := identity.NewPrincipal("test-operator", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	makeScope := func(project string) identity.ProjectScope {
		_, err := db.ExecContext(t.Context(), "INSERT INTO projects VALUES (?,?,?,'active','before')", project, project, project)
		if err != nil {
			t.Fatal(err)
		}
		scope, err := identity.NewProjectScope(principal, project, "test-role", nil)
		if err != nil {
			t.Fatal(err)
		}
		return scope
	}
	return db, NewSQLiteRepository(db, limits), makeScope("project-a"), makeScope("project-b")
}

func testLimits() Limits {
	return Limits{MaxObjectBytes: 6, BucketQuotaBytes: 9, ProjectQuotaBytes: 12, MaxConcurrentUploads: 4, ReservationTTL: time.Minute}
}

func createBucket(t *testing.T, repo Repository, scope identity.ProjectScope, name string) Bucket {
	t.Helper()
	bucket, err := repo.CreateBucket(t.Context(), scope, name, testNow)
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	return bucket
}

func reserve(t *testing.T, repo Repository, scope identity.ProjectScope, bucketID string, size int64) Upload {
	t.Helper()
	upload, err := repo.ReserveUpload(t.Context(), scope, bucketID, size, testNow)
	if err != nil {
		t.Fatalf("ReserveUpload: %v", err)
	}
	if upload.State != UploadReserved || upload.ExpectedSize != size {
		t.Fatalf("unexpected reservation: %+v", upload)
	}
	return upload
}

func complete(t *testing.T, repo Repository, scope identity.ProjectScope, upload Upload) Object {
	t.Helper()
	object, err := repo.CompleteUpload(t.Context(), scope, upload.BucketID, upload.ID, ObjectCompletion{
		BlobID: upload.ID, Size: upload.ExpectedSize, Digest: [32]byte{1}, ContentType: "application/octet-stream",
	}, testNow)
	if err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
	return object
}

func TestStorageRepositoryScopesMetadataAndNames(t *testing.T) {
	_, repo, a, b := storageFixture(t, testLimits())
	ctx := t.Context()
	bucket := createBucket(t, repo, a, "files")
	other := createBucket(t, repo, b, "files")
	if _, err := repo.CreateBucket(ctx, a, "files", testNow); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate bucket: %v", err)
	}
	if _, err := repo.GetBucket(ctx, b, bucket.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign bucket lookup: %v", err)
	}
	if buckets, err := repo.ListBuckets(ctx, a, "", 10); err != nil || len(buckets) != 1 || buckets[0] != bucket {
		t.Fatalf("bucket list: %+v, %v", buckets, err)
	}
	if _, err := repo.ListBuckets(ctx, identity.ProjectScope{}, "", 10); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing project scope: %v", err)
	}
	if _, err := repo.ReserveUpload(ctx, b, bucket.ID, 1, testNow); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reservation for foreign bucket: %v", err)
	}
	upload := reserve(t, repo, a, bucket.ID, 2)
	if _, err := repo.GetUpload(ctx, b, bucket.ID, upload.ID, testNow); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign upload lookup: %v", err)
	}
	if _, err := repo.ReleaseUpload(ctx, b, bucket.ID, upload.ID, testNow); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign release: %v", err)
	}
	if _, err := repo.CompleteUpload(ctx, b, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 2}, testNow); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign completion: %v", err)
	}
	if objects, err := repo.ListObjects(ctx, a, bucket.ID, "", 10); err != nil || len(objects) != 0 {
		t.Fatalf("objects before completion: %+v, %v", objects, err)
	}
	object := complete(t, repo, a, upload)
	for _, bucketID := range []string{bucket.ID, other.ID} {
		if _, err := repo.GetObject(ctx, b, bucketID, object.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign object lookup: %v", err)
		}
		if _, err := repo.DeleteObject(ctx, b, bucketID, object.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign object delete: %v", err)
		}
	}
	if _, err := repo.ListObjects(ctx, b, bucket.ID, "", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign object listing: %v", err)
	}
	if objects, err := repo.ListObjects(ctx, a, bucket.ID, "", 10); err != nil || len(objects) != 1 || objects[0] != object {
		t.Fatalf("committed objects: %+v, %v", objects, err)
	}
	if _, err := repo.CompleteUpload(ctx, a, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 2}, testNow); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate completion: %v", err)
	}
	if deleted, err := repo.DeleteObject(ctx, a, bucket.ID, object.ID); err != nil || deleted != object {
		t.Fatalf("delete metadata: %+v, %v", deleted, err)
	}
	if _, err := repo.GetObject(ctx, a, bucket.ID, object.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted object lookup: %v", err)
	}
}

func TestStorageRepositoryAccountsForReservedAndCommittedBytes(t *testing.T) {
	_, repo, a, b := storageFixture(t, testLimits())
	ctx := t.Context()
	first := createBucket(t, repo, a, "first")
	second := createBucket(t, repo, a, "second")
	foreign := createBucket(t, repo, b, "first")
	if _, err := repo.ReserveUpload(ctx, a, first.ID, 7, testNow); !errors.Is(err, ErrObjectTooLarge) {
		t.Fatalf("oversized reservation: %v", err)
	}
	upload := reserve(t, repo, a, first.ID, 6)
	if _, err := repo.ReserveUpload(ctx, a, first.ID, 4, testNow); !errors.Is(err, ErrBucketQuota) {
		t.Fatalf("bucket quota with reserved bytes: %v", err)
	}
	if _, err := repo.CompleteUpload(ctx, a, first.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 5}, testNow); !errors.Is(err, ErrSizeMismatch) {
		t.Fatalf("completion size mismatch: %v", err)
	}
	object := complete(t, repo, a, upload)
	if _, err := repo.ReserveUpload(ctx, a, first.ID, 4, testNow); !errors.Is(err, ErrBucketQuota) {
		t.Fatalf("bucket quota with committed bytes: %v", err)
	}
	other := reserve(t, repo, a, second.ID, 6)
	if _, err := repo.ReserveUpload(ctx, a, second.ID, 1, testNow); !errors.Is(err, ErrProjectQuota) {
		t.Fatalf("project quota across buckets: %v", err)
	}
	reserve(t, repo, b, foreign.ID, 6)
	for range 2 {
		if released, err := repo.ReleaseUpload(ctx, a, second.ID, other.ID, testNow); err != nil || released.State != UploadReleased {
			t.Fatalf("release: %+v, %v", released, err)
		}
	}
	reserve(t, repo, a, second.ID, 6)
	if _, err := repo.DeleteObject(ctx, a, first.ID, object.ID); err != nil {
		t.Fatal(err)
	}
	reserve(t, repo, a, first.ID, 6)
}

func TestStorageRepositorySerializesConcurrentReservations(t *testing.T) {
	cases := []struct {
		name      string
		limits    Limits
		rejection error
	}{
		{"active upload limit", Limits{MaxObjectBytes: 3, BucketQuotaBytes: 50, ProjectQuotaBytes: 50, MaxConcurrentUploads: 2, ReservationTTL: time.Minute}, ErrConcurrentUploads},
		{"project byte quota", Limits{MaxObjectBytes: 3, BucketQuotaBytes: 50, ProjectQuotaBytes: 6, MaxConcurrentUploads: 12, ReservationTTL: time.Minute}, ErrProjectQuota},
		{"bucket byte quota", Limits{MaxObjectBytes: 3, BucketQuotaBytes: 6, ProjectQuotaBytes: 50, MaxConcurrentUploads: 12, ReservationTTL: time.Minute}, ErrBucketQuota},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, repo, scope, _ := storageFixture(t, tc.limits)
			first := createBucket(t, repo, scope, "first")
			second := createBucket(t, repo, scope, "second")
			const attempts = 12
			start := make(chan struct{})
			results := make(chan error, attempts)
			var workers sync.WaitGroup
			for attempt := range attempts {
				bucketID := first.ID
				if attempt%2 == 1 && tc.rejection != ErrBucketQuota {
					bucketID = second.ID
				}
				workers.Go(func() {
					<-start
					_, err := repo.ReserveUpload(t.Context(), scope, bucketID, 3, testNow)
					results <- err
				})
			}
			close(start)
			workers.Wait()
			close(results)
			successes := 0
			for err := range results {
				switch {
				case err == nil:
					successes++
				case errors.Is(err, tc.rejection):
				default:
					t.Fatalf("unexpected reservation failure: %v", err)
				}
			}
			if count, err := repo.CountActiveUploads(t.Context(), scope, testNow); successes != 2 || err != nil || count != 2 {
				t.Fatalf("successful reservations = %d, active = %d, err = %v", successes, count, err)
			}
		})
	}
}

func TestStorageRepositoryExpiresReservationsAtDeadline(t *testing.T) {
	limits := testLimits()
	limits.MaxConcurrentUploads = 1
	_, repo, scope, _ := storageFixture(t, limits)
	bucket := createBucket(t, repo, scope, "files")
	upload := reserve(t, repo, scope, bucket.ID, 6)
	deadline := testNow.Add(limits.ReservationTTL)
	if count, err := repo.CountActiveUploads(t.Context(), scope, deadline.Add(-time.Nanosecond)); err != nil || count != 1 {
		t.Fatalf("active just before deadline: %d, %v", count, err)
	}
	if count, err := repo.CountActiveUploads(t.Context(), scope, deadline); err != nil || count != 0 {
		t.Fatalf("active at deadline: %d, %v", count, err)
	}
	if expired, err := repo.GetUpload(t.Context(), scope, bucket.ID, upload.ID, deadline); err != nil || expired.State != UploadExpired {
		t.Fatalf("expired upload: %+v, %v", expired, err)
	}
	if _, err := repo.CompleteUpload(t.Context(), scope, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 6}, deadline); !errors.Is(err, ErrUploadExpired) {
		t.Fatalf("expired completion: %v", err)
	}
	if _, err := repo.ReserveUpload(t.Context(), scope, bucket.ID, 6, deadline); err != nil {
		t.Fatalf("expired reservation still holds quota: %v", err)
	}
	// A completion may have captured its timestamp before waiting for the
	// writer. Once the capacity was reassigned, that timestamp cannot revive
	// the previous reservation.
	if _, err := repo.CompleteUpload(t.Context(), scope, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 6},
		deadline.Add(-time.Nanosecond)); !errors.Is(err, ErrUploadExpired) {
		t.Fatalf("completion with stale time after capacity was reassigned: %v", err)
	}
	if expired, err := repo.ReleaseUpload(t.Context(), scope, bucket.ID, upload.ID, deadline); err != nil || expired.State != UploadExpired {
		t.Fatalf("expired release: %+v, %v", expired, err)
	}
}

func TestStorageRepositoryRollsBackCompletionIfBlobMetadataConflicts(t *testing.T) {
	_, repo, a, b := storageFixture(t, testLimits())
	first := createBucket(t, repo, a, "files")
	second := createBucket(t, repo, b, "files")
	committed := complete(t, repo, a, reserve(t, repo, a, first.ID, 1))
	pending := reserve(t, repo, b, second.ID, 1)
	payload := ObjectCompletion{BlobID: committed.BlobID, Size: 1}
	if _, err := repo.CompleteUpload(t.Context(), b, second.ID, pending.ID, payload, testNow); !errors.Is(err, ErrConflict) {
		t.Fatalf("reuse of committed blob ID: %v", err)
	}
	if upload, err := repo.GetUpload(t.Context(), b, second.ID, pending.ID, testNow); err != nil || upload.State != UploadReserved {
		t.Fatalf("upload state after failed metadata write: %+v, %v", upload, err)
	}
	if objects, err := repo.ListObjects(t.Context(), b, second.ID, "", 10); err != nil || len(objects) != 0 {
		t.Fatalf("objects after failed metadata write: %+v, %v", objects, err)
	}
	complete(t, repo, b, pending)
	if _, err := repo.ReleaseUpload(t.Context(), b, second.ID, pending.ID, testNow); !errors.Is(err, ErrConflict) {
		t.Fatalf("release after completed upload: %v", err)
	}
}

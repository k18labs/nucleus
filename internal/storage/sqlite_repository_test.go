package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
)

var testAudit = audit.Metadata{Action: "storage.test", TargetType: "test", Outcome: "success", RequestID: "00000000-0000-4000-8000-000000000001"}

var testNow = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

func storageFixture(t *testing.T, limits Limits) (*sql.DB, *sqliteRepository, identity.ProjectScope, identity.ProjectScope) {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	repo, first, second := seedStorageFixture(t, dbx.New(db, dbx.SQLite), limits)
	return db, repo, first, second
}

func seedStorageFixture(t *testing.T, db *dbx.DB, limits Limits) (*sqliteRepository, identity.ProjectScope, identity.ProjectScope) {
	t.Helper()
	principal, err := identity.NewPrincipal("00000000-0000-4000-8000-000000000010", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	makeScope := func(project, slug string) identity.ProjectScope {
		_, err := db.ExecContext(t.Context(), "INSERT INTO projects(id,slug,name,status,created_at) VALUES (?,?,?,'active',?)", project, slug, slug, testNow.Format(time.RFC3339Nano))
		if err != nil {
			t.Fatal(err)
		}
		scope, err := identity.NewProjectScope(principal, project, "test-role", nil)
		if err != nil {
			t.Fatal(err)
		}
		return scope
	}
	repo := &sqliteRepository{db: db, limits: limits, uploadID: uuid.NewRandom, now: func() time.Time { return testNow }}
	return repo, makeScope("00000000-0000-4000-8000-000000000101", "project-a"), makeScope("00000000-0000-4000-8000-000000000102", "project-b")
}

func runStorageRepositoryTest(t *testing.T, limits Limits, test func(*testing.T, *sql.DB, *sqliteRepository, identity.ProjectScope, identity.ProjectScope)) {
	t.Helper()
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		repo, first, second := seedStorageFixture(t, dbx.New(pool, dialect), limits)
		test(t, pool, repo, first, second)
	})
}

func testLimits() Limits {
	return Limits{MaxObjectBytes: 6, BucketQuotaBytes: 9, ProjectQuotaBytes: 12, MaxConcurrentUploads: 4, ReservationTTL: time.Minute}
}

func TestStorageStatsAggregatesCommittedAndReservedUsage(t *testing.T) {
	limits := testLimits()
	_, repo, first, _ := storageFixture(t, limits)
	bucket := createBucket(t, repo, first, "metrics")
	upload := reserve(t, repo, first, bucket.ID, 5)
	stats, err := repo.StorageStats(t.Context(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if stats.CommittedBytes != 0 || stats.ReservedBytes != 5 || stats.QuotaBytes != limits.ProjectQuotaBytes*2 {
		t.Fatalf("reserved storage metrics = %+v", stats)
	}
	object := ObjectCompletion{ObjectKey: "one", BlobID: upload.ID, Size: 5, ContentType: "application/octet-stream", PolicyVersion: bucket.PolicyVersion}
	if _, err := repo.CompleteUpload(t.Context(), first, bucket.ID, upload.ID, object, testAudit); err != nil {
		t.Fatal(err)
	}
	stats, err = repo.StorageStats(t.Context(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if stats.CommittedBytes != 5 || stats.ReservedBytes != 0 || stats.QuotaBytes != limits.ProjectQuotaBytes*2 {
		t.Fatalf("committed storage metrics = %+v", stats)
	}
}

func createBucket(t *testing.T, repo Repository, scope identity.ProjectScope, name string) Bucket {
	t.Helper()
	bucket, err := repo.CreateBucket(t.Context(), scope, name, testNow, testAudit)
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	return bucket
}

func reserve(t *testing.T, repo Repository, scope identity.ProjectScope, bucketID string, size int64) Upload {
	t.Helper()
	upload, err := repo.ReserveUpload(t.Context(), scope, bucketID, size, testAudit)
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
	}, testAudit)
	if err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
	return object
}

func TestStorageRepositoryScopesMetadataAndNames(t *testing.T) {
	runStorageRepositoryTest(t, testLimits(), func(t *testing.T, _ *sql.DB, repo *sqliteRepository, a, b identity.ProjectScope) {
		ctx := t.Context()
		bucket := createBucket(t, repo, a, "files")
		other := createBucket(t, repo, b, "files")
		if _, err := repo.CreateBucket(ctx, a, "files", testNow, testAudit); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate bucket: %v", err)
		}
		if _, err := repo.GetBucket(ctx, b, bucket.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign bucket lookup: %v", err)
		}
		if buckets, err := repo.ListBuckets(ctx, a, "", 10); err != nil || len(buckets) != 1 || buckets[0] != bucket {
			t.Fatalf("bucket list: %+v, %v", buckets, err)
		}
		if visible, err := repo.ListVisibleBuckets(ctx, a, "", 10, []string{bucket.ID, other.ID, "not-an-id", "\x00"}, false); err != nil || len(visible) != 1 || visible[0].ID != bucket.ID {
			t.Fatalf("explicitly visible buckets: %+v, %v", visible, err)
		}
		if visible, err := repo.ListVisibleBuckets(ctx, a, "", 10, []string{bucket.ID}, true); err != nil || len(visible) != 0 {
			t.Fatalf("excluded bucket appeared in wildcard list: %+v, %v", visible, err)
		}
		if _, err := repo.ListBuckets(ctx, identity.ProjectScope{}, "", 10); !errors.Is(err, ErrInvalid) {
			t.Fatalf("missing project scope: %v", err)
		}
		if _, err := repo.ReserveUpload(ctx, b, bucket.ID, 1, testAudit); !errors.Is(err, ErrNotFound) {
			t.Fatalf("reservation for foreign bucket: %v", err)
		}
		upload := reserve(t, repo, a, bucket.ID, 2)
		if _, err := repo.GetUpload(ctx, b, bucket.ID, upload.ID, testNow); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign upload lookup: %v", err)
		}
		if _, err := repo.ReleaseUpload(ctx, b, bucket.ID, upload.ID, testNow, testAudit); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign release: %v", err)
		}
		if _, err := repo.CompleteUpload(ctx, b, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 2}, testAudit); !errors.Is(err, ErrNotFound) {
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
			if _, err := repo.DeleteObject(ctx, b, bucketID, object.ID, testAudit); !errors.Is(err, ErrNotFound) {
				t.Fatalf("foreign object delete: %v", err)
			}
		}
		if _, err := repo.ListObjects(ctx, b, bucket.ID, "", 10); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign object listing: %v", err)
		}
		if objects, err := repo.ListObjects(ctx, a, bucket.ID, "", 10); err != nil || len(objects) != 1 || objects[0] != object {
			t.Fatalf("committed objects: %+v, %v", objects, err)
		}
		if _, err := repo.CompleteUpload(ctx, a, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 2}, testAudit); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate completion: %v", err)
		}
		if deleted, err := repo.DeleteObject(ctx, a, bucket.ID, object.ID, testAudit); err != nil || deleted != object {
			t.Fatalf("delete metadata: %+v, %v", deleted, err)
		}
		pending, err := repo.ListDeleteRecovery(ctx, a, "", MaxListLimit)
		if err != nil || len(pending) != 1 || pending[0] != object.BlobID {
			t.Fatalf("delete recovery journal = %v, %v", pending, err)
		}
		if err := repo.CompleteDeleteRecovery(ctx, b, object.BlobID); err != nil {
			t.Fatalf("foreign project acknowledgement should be an idempotent no-op: %v", err)
		}
		if err := repo.CompleteDeleteRecovery(ctx, a, "invalid"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid recovery blob ID: %v", err)
		}
		if err := repo.CompleteDeleteRecovery(ctx, a, object.BlobID); err != nil {
			t.Fatalf("complete deletion recovery: %v", err)
		}
		if err := repo.CompleteDeleteRecovery(ctx, a, object.BlobID); err != nil {
			t.Fatalf("concurrent/retried acknowledgement: %v", err)
		}
		pending, err = repo.ListDeleteRecovery(ctx, a, "", MaxListLimit)
		if err != nil || len(pending) != 0 {
			t.Fatalf("cleared delete recovery journal = %v, %v", pending, err)
		}
		if _, err := repo.GetObject(ctx, a, bucket.ID, object.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("deleted object lookup: %v", err)
		}
	})
}

func TestStorageRepositoryAccountsForReservedAndCommittedBytes(t *testing.T) {
	runStorageRepositoryTest(t, testLimits(), func(t *testing.T, _ *sql.DB, repo *sqliteRepository, a, b identity.ProjectScope) {
		ctx := t.Context()
		first := createBucket(t, repo, a, "first")
		second := createBucket(t, repo, a, "second")
		foreign := createBucket(t, repo, b, "first")
		if _, err := repo.ReserveUpload(ctx, a, first.ID, 7, testAudit); !errors.Is(err, ErrObjectTooLarge) {
			t.Fatalf("oversized reservation: %v", err)
		}
		upload := reserve(t, repo, a, first.ID, 6)
		if _, err := repo.ReserveUpload(ctx, a, first.ID, 4, testAudit); !errors.Is(err, ErrBucketQuota) {
			t.Fatalf("bucket quota with reserved bytes: %v", err)
		}
		if _, err := repo.CompleteUpload(ctx, a, first.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 5}, testAudit); !errors.Is(err, ErrSizeMismatch) {
			t.Fatalf("completion size mismatch: %v", err)
		}
		object := complete(t, repo, a, upload)
		if _, err := repo.ReserveUpload(ctx, a, first.ID, 4, testAudit); !errors.Is(err, ErrBucketQuota) {
			t.Fatalf("bucket quota with committed bytes: %v", err)
		}
		other := reserve(t, repo, a, second.ID, 6)
		if _, err := repo.ReserveUpload(ctx, a, second.ID, 1, testAudit); !errors.Is(err, ErrProjectQuota) {
			t.Fatalf("project quota across buckets: %v", err)
		}
		reserve(t, repo, b, foreign.ID, 6)
		for range 2 {
			if released, err := repo.ReleaseUpload(ctx, a, second.ID, other.ID, testNow, testAudit); err != nil || released.State != UploadReleased {
				t.Fatalf("release: %+v, %v", released, err)
			}
		}
		reserve(t, repo, a, second.ID, 6)
		if _, err := repo.DeleteObject(ctx, a, first.ID, object.ID, testAudit); err != nil {
			t.Fatal(err)
		}
		reserve(t, repo, a, first.ID, 6)
	})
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
			runStorageRepositoryTest(t, tc.limits, func(t *testing.T, _ *sql.DB, repo *sqliteRepository, scope, _ identity.ProjectScope) {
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
						_, err := repo.ReserveUpload(t.Context(), scope, bucketID, 3, testAudit)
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
		})
	}
}

func TestStorageRepositoryExpiresReservationsAtDeadline(t *testing.T) {
	limits := testLimits()
	limits.MaxConcurrentUploads = 1
	runStorageRepositoryTest(t, limits, func(t *testing.T, _ *sql.DB, repo *sqliteRepository, scope, _ identity.ProjectScope) {
		bucket := createBucket(t, repo, scope, "files")
		upload := reserve(t, repo, scope, bucket.ID, 6)
		deadline := testNow.Add(limits.ReservationTTL)
		repo.now = func() time.Time { return deadline }
		if count, err := repo.CountActiveUploads(t.Context(), scope, deadline.Add(-time.Nanosecond)); err != nil || count != 1 {
			t.Fatalf("active just before deadline: %d, %v", count, err)
		}
		if count, err := repo.CountActiveUploads(t.Context(), scope, deadline); err != nil || count != 0 {
			t.Fatalf("active at deadline: %d, %v", count, err)
		}
		if expired, err := repo.GetUpload(t.Context(), scope, bucket.ID, upload.ID, deadline); err != nil || expired.State != UploadExpired {
			t.Fatalf("expired upload: %+v, %v", expired, err)
		}
		if _, err := repo.CompleteUpload(t.Context(), scope, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 6}, testAudit); !errors.Is(err, ErrUploadExpired) {
			t.Fatalf("expired completion: %v", err)
		}
		if _, err := repo.ReserveUpload(t.Context(), scope, bucket.ID, 6, testAudit); err != nil {
			t.Fatalf("expired reservation still holds quota: %v", err)
		}
		// A completion may have captured its timestamp before waiting for the
		// writer. Once the capacity was reassigned, that timestamp cannot revive
		// the previous reservation.
		repo.now = func() time.Time { return deadline.Add(-time.Nanosecond) }
		if _, err := repo.CompleteUpload(t.Context(), scope, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 6}, testAudit); !errors.Is(err, ErrUploadExpired) {
			t.Fatalf("completion with stale time after capacity was reassigned: %v", err)
		}
		if expired, err := repo.ReleaseUpload(t.Context(), scope, bucket.ID, upload.ID, deadline, testAudit); err != nil || expired.State != UploadExpired {
			t.Fatalf("expired release: %+v, %v", expired, err)
		}
	})
}

func TestStorageRepositoryCompletionIsAtomicAndHasOneWinner(t *testing.T) {
	runStorageRepositoryTest(t, testLimits(), func(t *testing.T, _ *sql.DB, repo *sqliteRepository, scope, _ identity.ProjectScope) {
		ctx := t.Context()
		bucket := createBucket(t, repo, scope, "files")
		badAudit := testAudit
		badAudit.Action = ""
		if _, err := repo.ReserveUpload(ctx, scope, bucket.ID, 1, badAudit); err == nil {
			t.Fatal("reservation succeeded without an audit event")
		}
		if count, err := repo.CountActiveUploads(ctx, scope, testNow); err != nil || count != 0 {
			t.Fatalf("active uploads after audit failure = %d, %v", count, err)
		}
		upload := reserve(t, repo, scope, bucket.ID, 1)
		completion := ObjectCompletion{BlobID: upload.ID, Size: 1, PolicyVersion: bucket.PolicyVersion}
		if _, err := repo.CompleteUpload(ctx, scope, bucket.ID, upload.ID, completion, badAudit); err == nil {
			t.Fatal("completion succeeded without an audit event")
		}
		if got, err := repo.GetUpload(ctx, scope, bucket.ID, upload.ID, testNow); err != nil || got.State != UploadReserved {
			t.Fatalf("upload after completion audit failure = %+v, %v", got, err)
		}
		if _, err := repo.GetObjectByBlobID(ctx, scope, bucket.ID, upload.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("object after completion audit failure = %v", err)
		}
		if _, err := repo.db.ExecContext(ctx, `UPDATE buckets SET policy_version=policy_version+1 WHERE project_id=? AND id=?`, scope.ProjectID(), bucket.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.CompleteUpload(ctx, scope, bucket.ID, upload.ID, completion, testAudit); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale policy completion = %v, want ErrConflict", err)
		}
		completion.PolicyVersion++
		const attempts = 8
		start := make(chan struct{})
		results := make(chan error, attempts)
		for range attempts {
			go func() {
				<-start
				_, err := repo.CompleteUpload(ctx, scope, bucket.ID, upload.ID, completion, testAudit)
				results <- err
			}()
		}
		close(start)
		winners := 0
		for range attempts {
			err := <-results
			if err == nil {
				winners++
			} else if !errors.Is(err, ErrConflict) {
				t.Errorf("unexpected completion failure: %v", err)
			}
		}
		if winners != 1 {
			t.Fatalf("completion winners = %d, want one", winners)
		}
		objects, err := repo.ListObjects(ctx, scope, bucket.ID, "", 10)
		if err != nil || len(objects) != 1 || objects[0].BlobID != upload.ID {
			t.Fatalf("committed objects = %+v, %v", objects, err)
		}
	})
}

func TestStorageRepositoryRollsBackCompletionIfBlobMetadataConflicts(t *testing.T) {
	runStorageRepositoryTest(t, testLimits(), func(t *testing.T, _ *sql.DB, repo *sqliteRepository, a, b identity.ProjectScope) {
		first := createBucket(t, repo, a, "files")
		second := createBucket(t, repo, b, "files")
		committed := complete(t, repo, a, reserve(t, repo, a, first.ID, 1))
		pending := reserve(t, repo, b, second.ID, 1)
		const setBlobID = "UPDATE objects SET blob_id=? WHERE project_id=? AND id=?"
		// Older objects could use blob IDs independent of their reservations.
		if _, err := repo.db.ExecContext(t.Context(), setBlobID, pending.ID, a.ProjectID(), committed.ID); err != nil {
			t.Fatal(err)
		}
		payload := ObjectCompletion{BlobID: pending.ID, Size: pending.ExpectedSize}
		if _, err := repo.CompleteUpload(t.Context(), b, second.ID, pending.ID, payload, testAudit); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "blob ID already exists") {
			t.Fatalf("uniqueness conflict when writing object metadata: %v", err)
		}
		if upload, err := repo.GetUpload(t.Context(), b, second.ID, pending.ID, testNow); err != nil || upload.State != UploadReserved {
			t.Fatalf("upload state after failed metadata write: %+v, %v", upload, err)
		}
		if objects, err := repo.ListObjects(t.Context(), b, second.ID, "", 10); err != nil || len(objects) != 0 {
			t.Fatalf("objects after failed metadata write: %+v, %v", objects, err)
		}
		if _, err := repo.db.ExecContext(t.Context(), setBlobID, committed.BlobID, a.ProjectID(), committed.ID); err != nil {
			t.Fatal(err)
		}
		complete(t, repo, b, pending)
		if _, err := repo.ReleaseUpload(t.Context(), b, second.ID, pending.ID, testNow, testAudit); !errors.Is(err, ErrConflict) {
			t.Fatalf("release after completed upload: %v", err)
		}
	})
}

func TestStorageRepositorySamplesReservationTimeAfterWriterWait(t *testing.T) {
	limits := testLimits()
	limits.ReservationTTL = time.Second
	db, repo, scope, _ := storageFixture(t, limits)
	bucket := createBucket(t, repo, scope, "files")
	var elapsed atomic.Int64
	now := func() time.Time { return testNow.Add(time.Duration(elapsed.Load())) }
	repo.now = now

	writer := holdStorageWriter(t, db, scope.ProjectID())
	type result struct {
		upload Upload
		err    error
	}
	done := make(chan result, 1)
	go func() {
		upload, err := repo.ReserveUpload(t.Context(), scope, bucket.ID, 1, testAudit)
		done <- result{upload, err}
	}()
	waitForStorageWriter(t, db)
	elapsed.Store(int64(2 * time.Second))
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}

	reserved := <-done
	if reserved.err != nil {
		t.Fatal(reserved.err)
	}
	if want := now().Add(limits.ReservationTTL); !reserved.upload.ExpiresAt.Equal(want) {
		t.Fatalf("reservation expires at %v, want %v", reserved.upload.ExpiresAt, want)
	}
}

func TestStorageRepositoryChecksCompletionExpiryAfterWriterWait(t *testing.T) {
	limits := testLimits()
	limits.ReservationTTL = time.Second
	db, repo, scope, _ := storageFixture(t, limits)
	bucket := createBucket(t, repo, scope, "files")
	upload := reserve(t, repo, scope, bucket.ID, 1)
	var elapsed atomic.Int64
	now := func() time.Time { return testNow.Add(time.Duration(elapsed.Load())) }
	repo.now = now

	writer := holdStorageWriter(t, db, scope.ProjectID())
	done := make(chan error, 1)
	go func() {
		_, err := repo.CompleteUpload(t.Context(), scope, bucket.ID, upload.ID, ObjectCompletion{BlobID: upload.ID, Size: 1}, testAudit)
		done <- err
	}()
	waitForStorageWriter(t, db)
	elapsed.Store(int64(2 * time.Second))
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := <-done; !errors.Is(err, ErrUploadExpired) {
		t.Fatalf("complete after writer wait = %v, want %v", err, ErrUploadExpired)
	}
	if objects, err := repo.ListObjects(t.Context(), scope, bucket.ID, "", 10); err != nil || len(objects) != 0 {
		t.Fatalf("objects after expired completion: %+v, %v", objects, err)
	}
}

func holdStorageWriter(t *testing.T, db *sql.DB, projectID string) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.ExecContext(t.Context(), "UPDATE projects SET name = name WHERE id = ?", projectID); err != nil {
		t.Fatal(err)
	}
	return tx
}

func waitForStorageWriter(t *testing.T, db *sql.DB) {
	t.Helper()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for db.Stats().InUse < 2 {
		select {
		case <-poll.C:
		case <-timeout.C:
			t.Fatal("storage operation never checked out a connection while the writer held its lock")
		}
	}
}

package storage

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

func TestReserveRejectsLegacyReadyBlobID(t *testing.T) {
	runStorageRepositoryTest(t, testLimits(), func(t *testing.T, _ *sql.DB, repo *sqliteRepository, first, second identity.ProjectScope) {
		a := createBucket(t, repo, first, "a")
		b := createBucket(t, repo, second, "b")
		const collision = "734e68dc-2194-41ea-84f3-ac5bfa61b2cc"
		prior := complete(t, repo, first, reserve(t, repo, first, a.ID, 1))
		if _, err := repo.db.ExecContext(t.Context(), "UPDATE objects SET blob_id=? WHERE project_id=? AND id=?", collision, first.ProjectID(), prior.ID); err != nil {
			t.Fatal(err)
		}
		repo.uploadID = func() (uuid.UUID, error) { return uuid.Parse(collision) }
		if _, err := repo.ReserveUpload(t.Context(), second, b.ID, 1, testAudit); !errors.Is(err, ErrConflict) {
			t.Fatal("ready blob ID collision", err)
		}
		if _, err := repo.GetUpload(t.Context(), second, b.ID, collision, time.Now()); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		existing, err := repo.GetObjectByBlobID(t.Context(), first, a.ID, collision)
		if err != nil || existing.ID != prior.ID {
			t.Fatal(existing, err)
		}
		if _, err = repo.GetObjectByBlobID(t.Context(), second, b.ID, collision); !errors.Is(err, ErrNotFound) {
			t.Fatal("cross-project blob", err)
		}
	})
}
func TestListRecoverableUploadsPagesNoncompletedStates(t *testing.T) {
	runStorageRepositoryTest(t, testLimits(), func(t *testing.T, pool *sql.DB, repo *sqliteRepository, a, b identity.ProjectScope) {
		bucket := createBucket(t, repo, a, "files")
		other := createBucket(t, repo, b, "files")
		ready := reserve(t, repo, a, bucket.ID, 0)
		complete(t, repo, a, ready)
		pending := reserve(t, repo, a, bucket.ID, 0)
		released := reserve(t, repo, a, bucket.ID, 0)
		expired := reserve(t, repo, a, bucket.ID, 0)
		if _, err := repo.ReleaseUpload(t.Context(), a, bucket.ID, released.ID, testNow, testAudit); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.ReleaseUpload(t.Context(), a, bucket.ID, expired.ID, testNow.Add(time.Hour), testAudit); err != nil {
			t.Fatal(err)
		}
		reserve(t, repo, b, other.ID, 0)
		// Drop the idle connections and reconstruct the repository to exercise
		// recovery against durable state through new connections.
		pool.SetMaxIdleConns(0)
		repo = &sqliteRepository{db: dbx.New(pool, repo.db.Dialect()), limits: testLimits(), now: func() time.Time { return testNow }}
		want := map[string]UploadState{pending.ID: UploadReserved, released.ID: UploadReleased, expired.ID: UploadExpired}
		after := ""
		for {
			rows, err := repo.ListRecoverableUploads(t.Context(), a, after, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) == 0 {
				break
			}
			u := rows[0]
			if len(rows) != 1 || u.ID <= after || want[u.ID] != u.State {
				t.Fatal(rows)
			}
			delete(want, u.ID)
			after = u.ID
		}
		if len(want) > 0 {
			t.Fatal(want)
		}
	})
}

func TestObjectDeleteRecoveryIsProjectScopedAndPaged(t *testing.T) {
	runStorageRepositoryTest(t, testLimits(), func(t *testing.T, _ *sql.DB, repo *sqliteRepository, a, b identity.ProjectScope) {
		bucketA := createBucket(t, repo, a, "files")
		bucketB := createBucket(t, repo, b, "files")
		var deleted []string
		for range 3 {
			upload := reserve(t, repo, a, bucketA.ID, 0)
			object := complete(t, repo, a, upload)
			if _, err := repo.DeleteObject(t.Context(), a, bucketA.ID, object.ID, testAudit); err != nil {
				t.Fatal(err)
			}
			deleted = append(deleted, object.BlobID)
		}
		otherUpload := reserve(t, repo, b, bucketB.ID, 0)
		otherObject := complete(t, repo, b, otherUpload)
		if _, err := repo.DeleteObject(t.Context(), b, bucketB.ID, otherObject.ID, testAudit); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.ListDeleteRecovery(t.Context(), b, "", 0); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid batch limit: %v", err)
		}
		after := ""
		slices.Sort(deleted)
		for i, want := range deleted {
			page, err := repo.ListDeleteRecovery(t.Context(), a, after, 1)
			if err != nil || len(page) != 1 || page[0] != want {
				t.Fatalf("recovery page %d = %v, %v; want %v", i, page, err, want)
			}
			after = page[0]
		}
		if err := repo.CompleteDeleteRecovery(t.Context(), a, otherObject.BlobID); err != nil {
			t.Fatalf("foreign journal acknowledgement should be an idempotent no-op: %v", err)
		}
		for _, id := range deleted {
			if err := repo.CompleteDeleteRecovery(t.Context(), a, id); err != nil {
				t.Fatal(err)
			}
		}
		remaining, err := repo.ListDeleteRecovery(t.Context(), a, "", MaxListLimit)
		if err != nil || len(remaining) != 0 {
			t.Fatalf("project A pending journal = %v, %v", remaining, err)
		}
		remaining, err = repo.ListDeleteRecovery(t.Context(), b, "", MaxListLimit)
		if err != nil || len(remaining) != 1 || remaining[0] != otherObject.BlobID {
			t.Fatalf("project B journal = %v, %v", remaining, err)
		}
	})
}

func TestUploadIDUniqueAcrossProjects(t *testing.T) {
	runStorageRepositoryTest(t, testLimits(), func(t *testing.T, _ *sql.DB, repo *sqliteRepository, first, second identity.ProjectScope) {
		a := createBucket(t, repo, first, "a")
		b := createBucket(t, repo, second, "b")
		existing := reserve(t, repo, first, a.ID, 1)
		repo.uploadID = func() (uuid.UUID, error) { return uuid.Parse(existing.ID) }
		if _, err := repo.ReserveUpload(t.Context(), second, b.ID, 1, testAudit); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		if _, err := repo.GetUpload(t.Context(), second, b.ID, existing.ID, testNow); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

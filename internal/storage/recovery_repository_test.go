package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestReserveRejectsLegacyReadyBlobID(t *testing.T) {
	db, repo, first, second := storageFixture(t, testLimits())
	a := createBucket(t, repo, first, "a")
	b := createBucket(t, repo, second, "b")
	const collision = "734e68dc-2194-41ea-84f3-ac5bfa61b2cc"
	prior := complete(t, repo, first, reserve(t, repo, first, a.ID, 1))
	if _, err := db.Exec("UPDATE objects SET blob_id=? WHERE project_id=? AND id=?", collision, first.ProjectID(), prior.ID); err != nil {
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
}
func TestListRecoverableUploadsPagesNoncompletedStates(t *testing.T) {
	_, repo, a, b := storageFixture(t, testLimits())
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
}

func TestUploadIDUniqueAcrossProjects(t *testing.T) {
	_, repo, first, second := storageFixture(t, testLimits())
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
}

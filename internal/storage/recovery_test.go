package storage_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/local"
)

type uncertainCompletion struct {
	storage.Repository
	committed, unavailable, attempted bool
}

var responseLost = errors.New("completion response lost")

func TestRecoverInterruptedPublicationAfterReopen(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		const projectID = "00000000-0000-4000-8000-000000000101"
		owner := actor(t, projectID, "00000000-0000-4000-8000-000000000010", identity.PrincipalOperator)
		db := dbx.New(pool, dialect)
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,'recovery','Recovery','active',?)`, projectID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		limits := storage.Limits{MaxObjectBytes: 4, BucketQuotaBytes: 8, ProjectQuotaBytes: 8, MaxConcurrentUploads: 2, ReservationTTL: time.Minute}
		build := func(blobs storage.BlobStore) (*storage.Service, storage.Repository) {
			t.Helper()
			repo := storage.NewSQLiteRepository(db, limits)
			svc, err := storage.NewService(repo, blobs, policy.NewSQLiteRepository(db), audit.NewRepository(db), limits, "https://example.test")
			if err != nil {
				t.Fatal(err)
			}
			return svc, repo
		}
		root := filepath.Join(t.TempDir(), "blobs")
		before, err := local.New(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = before.Close() })
		svc, _ := build(before)
		bucket, err := svc.CreateBucket(ctx, owner, "private")
		if err != nil {
			t.Fatal(err)
		}
		f := fixture{owner: owner, bucket: bucket, svc: svc}
		ready := f.put(t)
		abandoned := f.reserve(t, 4)
		abandonedKey := storage.BlobKey{ProjectID: projectID, ID: abandoned.ID}
		staged, err := before.Stage(ctx, abandonedKey, strings.NewReader("data"), limits.MaxObjectBytes)
		if err != nil {
			t.Fatal(err)
		}
		if err := before.Commit(ctx, staged, abandonedKey); err != nil {
			t.Fatal(err)
		}
		// The process stopped after publishing bytes, before the metadata commit.
		if err := before.Close(); err != nil {
			t.Fatal(err)
		}
		pool.SetMaxIdleConns(0)
		db = dbx.New(pool, dialect)
		after, err := local.New(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = after.Close() })
		restarted, repo := build(after)
		recovery, err := identity.NewServiceScope("upload-recovery", projectID)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := restarted.RecoverProjectUploads(ctx, recovery); err != nil {
				t.Fatal(err)
			}
		}
		if body, err := after.Open(ctx, abandonedKey); !errors.Is(err, storage.ErrNotFound) {
			if body != nil {
				_ = body.Close()
			}
			t.Fatalf("interrupted publication survived recovery: %v", err)
		}
		if state, err := repo.GetUpload(ctx, owner, bucket.ID, abandoned.ID, time.Now()); err != nil || state.State != storage.UploadReleased {
			t.Fatalf("interrupted upload = %+v, %v", state, err)
		}
		if object, err := repo.GetObjectByBlobID(ctx, owner, bucket.ID, ready.BlobID); err != nil || object.ID != ready.ID {
			t.Fatalf("completed object metadata = %+v, %v", object, err)
		}
		body, err := after.Open(ctx, storage.BlobKey{ProjectID: projectID, ID: ready.BlobID})
		if err != nil {
			t.Fatalf("completed object bytes: %v", err)
		}
		_ = body.Close()
		if _, err := restarted.CreateUpload(ctx, owner, bucket.ID, 4); err != nil {
			t.Fatalf("recovered upload still holds quota: %v", err)
		}
	})
}

func (r *uncertainCompletion) CompleteUpload(ctx context.Context, scope identity.ProjectScope, bucket, id string, o storage.ObjectCompletion, m audit.Metadata) (storage.Object, error) {
	r.attempted = true
	if r.committed {
		if _, err := r.Repository.CompleteUpload(ctx, scope, bucket, id, o, m); err != nil {
			return storage.Object{}, err
		}
	}
	return storage.Object{}, responseLost
}
func (r *uncertainCompletion) GetUpload(ctx context.Context, scope identity.ProjectScope, bucket, id string, now time.Time) (storage.Upload, error) {
	if r.attempted && r.unavailable {
		return storage.Upload{}, errors.New("database unavailable")
	}
	return r.Repository.GetUpload(ctx, scope, bucket, id, now)
}
func TestMetadataCommitOutcomeDeterminesCleanup(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		committed, unavailable bool
	}{{"committed", true, false}, {"rolled back", false, false}, {"unknown committed", true, true}, {"unknown pending", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			u := f.reserve(t, 4)
			repo := &uncertainCompletion{Repository: storage.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite), f.limits), committed: tc.committed, unavailable: tc.unavailable}
			svc, err := storage.NewService(repo, f.blobs, policy.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)), audit.NewRepository(dbx.New(f.db, dbx.SQLite)), f.limits, "https://example.test")
			if err != nil {
				t.Fatal(err)
			}
			obj, err := svc.CompleteUpload(ctx, f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("data"))
			if tc.committed && !tc.unavailable {
				if err != nil || obj.BlobID != u.ID {
					t.Fatal("lost committed result", obj, err)
				}
			} else if !errors.Is(err, responseLost) {
				t.Fatal(err)
			}
			body, err := f.blobs.Open(ctx, storage.BlobKey{ProjectID: f.owner.ProjectID(), ID: u.ID})
			if tc.committed || tc.unavailable {
				if err != nil {
					t.Fatal("lost published bytes", err)
				}
				body.Close()
			} else if !errors.Is(err, storage.ErrNotFound) {
				t.Fatal("retained rolled back bytes", err)
			}
			actual, err := repo.Repository.GetUpload(ctx, f.owner, f.bucket.ID, u.ID, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			want := storage.UploadReleased
			if tc.committed {
				want = storage.UploadCompleted
			} else if tc.unavailable {
				want = storage.UploadReserved
			}
			if actual.State != want {
				t.Fatal(actual.State, want)
			}
		})
	}
}

type pausedUploadRead struct {
	storage.Repository
	first        atomic.Bool
	read, resume chan struct{}
}

func (r *pausedUploadRead) GetUpload(ctx context.Context, scope identity.ProjectScope, bucket, id string, now time.Time) (storage.Upload, error) {
	u, err := r.Repository.GetUpload(ctx, scope, bucket, id, now)
	if r.first.CompareAndSwap(false, true) {
		close(r.read)
		<-r.resume
	}
	return u, err
}
func TestDuplicateCannotUseStaleReservationAfterWinnerDeletesObject(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	u := f.reserve(t, 4)
	repo := &pausedUploadRead{Repository: storage.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite), f.limits), read: make(chan struct{}), resume: make(chan struct{})}
	svc, err := storage.NewService(repo, f.blobs, policy.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)), audit.NewRepository(dbx.New(f.db, dbx.SQLite)), f.limits, "https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() {
		_, e := svc.CompleteUpload(ctx, f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("data"))
		first <- e
	}()
	<-repo.read
	object, err := svc.CompleteUpload(ctx, f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("data"))
	if err == nil {
		if e := svc.DeleteObject(ctx, f.owner, f.bucket.ID, object.ID); e != nil {
			t.Error(e)
		}
	}
	if !errors.Is(err, storage.ErrConflict) {
		t.Errorf("concurrent completion %v", err)
	}
	close(repo.resume)
	if err := <-first; err != nil {
		t.Fatal("first request", err)
	}
}

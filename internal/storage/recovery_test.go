package storage_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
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

type gatedRecoveryRepository struct {
	storage.Repository
	entered chan struct{}
	resume  chan struct{}
}

type failOnceRemoveStore struct {
	storage.BlobStore
	fail bool
}

func (s *failOnceRemoveStore) Remove(ctx context.Context, key storage.BlobKey) error {
	if s.fail {
		s.fail = false
		return errors.New("temporary object removal failure")
	}
	return s.BlobStore.Remove(ctx, key)
}

func (r *gatedRecoveryRepository) ListRecoverableUploads(ctx context.Context, scope identity.ProjectScope, afterID string, limit int) ([]storage.Upload, error) {
	items, err := r.Repository.ListRecoverableUploads(ctx, scope, afterID, limit)
	if err != nil {
		return nil, err
	}
	if afterID == "" && len(items) > 0 {
		close(r.entered)
		select {
		case <-r.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return items, nil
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
			repo := repositoryForDialect(db, dialect, limits)
			svc, err := storage.NewService(repo, blobs, policy.NewRepository(db), audit.NewRepository(db), limits, "https://example.test")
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

func TestRecoveryDoesNotRemoveBlobCompletedAfterScan(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		projectID := uuid.NewString()
		db := dbx.New(pool, dialect)
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,'recovery-race','Recovery race','active',?)`, projectID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal("could not create recovery race project")
		}
		owner := actor(t, projectID, "recovery-race-owner", identity.PrincipalOperator)
		limits := storage.Limits{MaxObjectBytes: 4, BucketQuotaBytes: 8, ProjectQuotaBytes: 8, MaxConcurrentUploads: 2, ReservationTTL: time.Minute}
		blobs, err := local.New(filepath.Join(t.TempDir(), "objects"))
		if err != nil {
			t.Fatal("could not open race test blob store")
		}
		t.Cleanup(func() { _ = blobs.Close() })
		repo := repositoryForDialect(db, dialect, limits)
		policies, auditRepo := policy.NewRepository(db), audit.NewRepository(db)
		service, err := storage.NewService(repo, blobs, policies, auditRepo, limits, "https://example.test")
		if err != nil {
			t.Fatal("could not construct completion service")
		}
		bucket, err := service.CreateBucket(ctx, owner, "recovery-race")
		if err != nil {
			t.Fatal("could not create recovery race bucket")
		}
		upload, err := service.CreateUpload(ctx, owner, bucket.ID, 4)
		if err != nil {
			t.Fatal("could not reserve recovery race upload")
		}
		recoveryScope, err := identity.NewStorageRecoveryScope(projectID)
		if err != nil {
			t.Fatal(err)
		}
		gate := &gatedRecoveryRepository{Repository: repo, entered: make(chan struct{}), resume: make(chan struct{})}
		recoveryService, err := storage.NewService(gate, blobs, policies, auditRepo, limits, "https://example.test")
		if err != nil {
			t.Fatal("could not construct gated recovery service")
		}
		recovered := make(chan error, 1)
		go func() { recovered <- recoveryService.RecoverProjectUploads(ctx, recoveryScope) }()
		select {
		case <-gate.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("recovery did not finish its pending-upload snapshot")
		}
		object, err := service.CompleteUpload(ctx, owner, bucket.ID, upload.ID, "ready.txt", nil, strings.NewReader("data"))
		if err != nil {
			close(gate.resume)
			t.Fatalf("completion could not win after the recovery snapshot: %v", err)
		}
		close(gate.resume)
		if err := <-recovered; err != nil {
			t.Fatalf("recovery rejected the completed reservation: %v", err)
		}
		body, err := blobs.Open(ctx, storage.BlobKey{ProjectID: owner.ProjectID(), ID: upload.ID})
		if err != nil {
			t.Fatalf("recovery removed completed object bytes: %v", err)
		}
		defer body.Close()
		if got, err := io.ReadAll(body); err != nil || string(got) != "data" || object.BlobID != upload.ID {
			t.Fatalf("completed object bytes = %q, object = %+v, error = %v", got, object, err)
		}
	})
}

func repositoryForDialect(db *dbx.DB, dialect dbx.Dialect, limits storage.Limits) storage.Repository {
	if dialect == dbx.Postgres {
		return storage.NewPostgresRepository(db, limits)
	}
	return storage.NewSQLiteRepository(db, limits)
}

func TestRecoveryRetriesByteRemovalAfterReservationRelease(t *testing.T) {
	f := newFixture(t)
	upload := f.reserve(t, 4)
	key := storage.BlobKey{ProjectID: f.owner.ProjectID(), ID: upload.ID}
	stage, err := f.blobs.Stage(t.Context(), key, strings.NewReader("data"), 4)
	if err != nil {
		t.Fatal("could not create abandoned staged bytes")
	}
	if err := f.blobs.Commit(t.Context(), stage, key); err != nil {
		t.Fatal("could not publish abandoned bytes")
	}
	scope, err := identity.NewStorageRecoveryScope(f.owner.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	failing := &failOnceRemoveStore{BlobStore: f.blobs, fail: true}
	db := dbx.New(f.db, dbx.SQLite)
	repo := storage.NewSQLiteRepository(db, f.limits)
	first, err := storage.NewService(repo, failing, policy.NewSQLiteRepository(db), audit.NewRepository(db), f.limits, "https://example.test")
	if err != nil {
		t.Fatal("could not construct the failing recovery service")
	}
	if err := first.RecoverProjectUploads(t.Context(), scope); err == nil {
		t.Fatal("recovery ignored the failed byte removal")
	}
	state, err := repo.GetUpload(t.Context(), f.owner, f.bucket.ID, upload.ID, time.Now())
	if err != nil || state.State != storage.UploadReleased {
		t.Fatalf("reservation was not claimed before removal: %+v, %v", state, err)
	}
	if err := f.svc.RecoverProjectUploads(t.Context(), scope); err != nil {
		t.Fatalf("retry after a removal failure: %v", err)
	}
	if _, err := f.blobs.Open(t.Context(), key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("retry retained abandoned bytes: %v", err)
	}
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

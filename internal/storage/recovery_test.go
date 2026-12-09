package storage_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/storage"
)

type uncertainCompletion struct {
	storage.Repository
	committed, unavailable, attempted bool
}

var responseLost = errors.New("completion response lost")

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
			body, err := f.blobs.Open(ctx, u.ID)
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

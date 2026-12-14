package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/local"
)

func TestRestartRecoversPublicationBeforeMetadataCommit(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig(t)
	app, err := Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	project, err := app.projects.Create(ctx, "Files", "files")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := identity.NewPrincipal("alice", identity.PrincipalUser)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewProjectScope(actor, project.ID, "owner", []string{"bucket.create", "object.create", "object.read"})
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := app.storage.CreateBucket(ctx, scope, "files")
	if err != nil {
		t.Fatal(err)
	}
	reserve := func() storage.Upload {
		u, e := app.storage.CreateUpload(ctx, scope, bucket.ID, 3)
		if e != nil {
			t.Fatal(e)
		}
		return u
	}
	ready := reserve()
	o, err := app.storage.CompleteUpload(ctx, scope, bucket.ID, ready.ID, "", nil, bytes.NewReader([]byte("yes")))
	if err != nil {
		t.Fatal(err)
	}
	pending := reserve()
	pendingKey := storage.BlobKey{ProjectID: scope.ProjectID(), ID: pending.ID}
	stage, err := app.blobs.Stage(ctx, pendingKey, bytes.NewReader([]byte("new")), 3)
	if err != nil {
		t.Fatal(err)
	}
	if err = app.blobs.Commit(ctx, stage, pendingKey); err != nil {
		t.Fatal(err)
	}
	// Old metadata used independent blob IDs. Simulate a historical ready
	// object's ID overlapping another project's stale reservation.
	legacyProject, err := app.projects.Create(ctx, "Legacy", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	legacyScope, err := identity.NewProjectScope(actor, legacyProject.ID, "owner", []string{"bucket.create", "object.create"})
	if err != nil {
		t.Fatal(err)
	}
	legacyBucket, err := app.storage.CreateBucket(ctx, legacyScope, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	overlap, err := app.storage.CreateUpload(ctx, legacyScope, legacyBucket.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	overlapKey := storage.BlobKey{ProjectID: legacyScope.ProjectID(), ID: overlap.ID}
	stage, err = app.blobs.Stage(ctx, overlapKey, bytes.NewReader([]byte("yes")), 3)
	if err != nil {
		t.Fatal(err)
	}
	if err = app.blobs.Commit(ctx, stage, overlapKey); err != nil {
		t.Fatal(err)
	}
	if _, err = app.db.Exec(`INSERT INTO objects(project_id,bucket_id,id,object_key,blob_id,size,digest,content_type,status,version,created_at)
 SELECT project_id,bucket_id,'legacy-ready',object_key,?,size,digest,content_type,status,version,created_at FROM objects WHERE id=?`, overlap.ID, o.ID); err != nil {
		t.Fatal(err)
	}
	if err = app.Close(); err != nil {
		t.Fatal(err)
	}
	app, err = Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if r, e := app.blobs.Open(ctx, pendingKey); !errors.Is(e, storage.ErrNotFound) {
		if r != nil {
			r.Close()
		}
		t.Errorf("uncommitted publication survived: %v", e)
	}
	var state string
	if err = app.db.QueryRow("SELECT state FROM uploads WHERE id=?", pending.ID).Scan(&state); err != nil || state != "released" {
		t.Errorf("recovered state %s, %v", state, err)
	}
	var count int
	if err = app.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='upload.recover' AND project_id=? AND target_id=?", project.ID, pending.ID).Scan(&count); err != nil || count != 1 {
		t.Errorf("recovery audit %d, %v", count, err)
	}
	object, body, err := app.storage.GetObject(ctx, scope, bucket.ID, o.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil || string(data) != "yes" || object.BlobID != ready.ID {
		t.Fatal("committed object", object.BlobID, ready.ID, string(data), err)
	}
	_, live, err := app.storage.GetObject(ctx, scope, bucket.ID, "legacy-ready")
	if err != nil {
		t.Fatal(err)
	}
	live.Close()
	if err = app.db.QueryRow("SELECT state FROM uploads WHERE id=?", overlap.ID).Scan(&state); err != nil || state != "released" {
		t.Fatal(state, err)
	}

}

func TestStartupRetriesJournaledObjectDeletion(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	app, err := Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	project, err := app.projects.Create(ctx, "Delete recovery", "delete-recovery")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := identity.NewPrincipal("operator", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewProjectScope(actor, project.ID, "owner", []string{"bucket.create", "object.create", "object.delete"})
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := app.storage.CreateBucket(ctx, scope, "files")
	if err != nil {
		t.Fatal(err)
	}
	upload, err := app.storage.CreateUpload(ctx, scope, bucket.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	object, err := app.storage.CompleteUpload(ctx, scope, bucket.ID, upload.ID, "", nil, strings.NewReader("yes"))
	if err != nil {
		t.Fatal(err)
	}
	failing, err := local.New(cfg.Storage.Path)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := &failOnceDeleteStore{BlobStore: failing, fail: true}
	repositoryDB := dbx.New(app.db, dbx.SQLite)
	limits := storage.Limits{
		MaxObjectBytes: cfg.Limits.StorageMaxObjectBytes, BucketQuotaBytes: cfg.Limits.StorageBucketQuotaBytes,
		ProjectQuotaBytes: cfg.Limits.StorageProjectQuotaBytes, MaxConcurrentUploads: cfg.Limits.StorageMaxConcurrentUploads,
		ReservationTTL: cfg.Limits.StorageReservationTTL,
	}
	service, err := storage.NewService(storage.NewSQLiteRepository(repositoryDB, limits), wrapped, policy.NewSQLiteRepository(repositoryDB), audit.NewRepository(repositoryDB), limits, "https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.DeleteObject(ctx, scope, bucket.ID, object.ID); err == nil {
		t.Fatal("injected blob removal failure was hidden")
	}
	key := storage.BlobKey{ProjectID: scope.ProjectID(), ID: object.BlobID}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	app, err = Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if _, err := app.blobs.Open(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("startup retained deleted object bytes: %v", err)
	}
	var pending int
	if err := app.db.QueryRowContext(ctx, `SELECT count(*) FROM storage_delete_recovery WHERE project_id=?`, scope.ProjectID()).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("startup recovery journal entries = %d, %v", pending, err)
	}
}

type failOnceDeleteStore struct {
	storage.BlobStore
	fail bool
}

func (s *failOnceDeleteStore) Remove(ctx context.Context, key storage.BlobKey) error {
	if s.fail {
		s.fail = false
		return errors.New("injected blob deletion failure")
	}
	return s.BlobStore.Remove(ctx, key)
}

func TestPeriodicDeletionRecoveryStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runStorageDeletionRecovery(ctx, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("periodic storage recovery did not stop after cancellation")
	}
}

func TestPeriodicDeletionRecoveryRetriesAfterFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ticker := time.NewTicker(5 * time.Millisecond)
	done := make(chan struct{})
	var calls atomic.Int32
	go func() {
		defer close(done)
		runPeriodicStorageDeletionRecovery(ctx, ticker, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context, projects.Repository, *storage.Service) error {
			if calls.Add(1) == 1 {
				return errors.New("injected recovery failure")
			}
			cancel()
			return nil
		})
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("periodic storage recovery did not retry and stop")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("recovery attempts = %d, want retry after first failure", got)
	}
}

func TestRecoverObjectDeletionsPagesProjectCatalog(t *testing.T) {
	f := newRESTFixture(t)
	if err := recoverObjectDeletions(t.Context(), f.app.projects, f.app.storage); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryRemovalFailureKeepsReservation(t *testing.T) {
	cfg := testConfig(t)
	ctx := t.Context()
	app, err := Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	p, err := app.projects.Create(ctx, "Files", "files")
	if err != nil {
		t.Fatal(err)
	}
	const id = "651a90f8-f2bf-423d-8d15-ae5591aab8e7"
	if _, err := app.db.Exec("INSERT INTO buckets VALUES (?,'b','files',10,1,'2026-12-09T00:00:00.000000000Z')", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec("INSERT INTO uploads VALUES (?,'b',?,1,'2099-01-01T00:00:00.000000000Z','reserved','2026-12-09T00:00:00.000000000Z')", p.ID, id); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(cfg.Storage.Path, "objects", id)
	if err := os.Mkdir(entry, 0700); err != nil {
		t.Fatal(err)
	}
	if other, err := Start(ctx, cfg, discardLogger()); err == nil {
		other.Close()
		t.Fatal("started with unremovable blob")
	}
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	app, err = Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	var count int
	if err := app.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='upload.recover' AND target_id=?", id).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

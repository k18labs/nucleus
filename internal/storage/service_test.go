package storage_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/local"
)

type fixture struct {
	root   string
	db     *sql.DB
	blobs  storage.BlobStore
	svc    *storage.Service
	owner  identity.ProjectScope
	bucket storage.Bucket
	limits storage.Limits
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err = sqlite.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "INSERT INTO projects VALUES ('p','p','p','active','before'),('q','q','q','active','before')")
	root := filepath.Join(t.TempDir(), "blobs")
	b, err := local.New(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	f := &fixture{root: root, db: db, blobs: b, owner: actor(t, "p", "a", identity.PrincipalOperator), limits: storage.Limits{MaxObjectBytes: 4, BucketQuotaBytes: 4, ProjectQuotaBytes: 5, MaxConcurrentUploads: 2, ReservationTTL: time.Minute}}
	f.svc = f.service(t, b)
	f.bucket, err = f.svc.CreateBucket(t.Context(), f.owner, "private")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) service(t *testing.T, blobs storage.BlobStore) *storage.Service {
	t.Helper()
	s, err := storage.NewService(storage.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite), f.limits), blobs, policy.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)), audit.NewRepository(dbx.New(f.db, dbx.SQLite)), f.limits, "https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func actor(t *testing.T, project, id string, kind identity.PrincipalType) identity.ProjectScope {
	t.Helper()
	p, err := identity.NewPrincipal(id, kind)
	if err != nil {
		t.Fatal(err)
	}
	s, err := identity.NewProjectScope(p, project, "role", []string{"bucket.create", "bucket.read", "object.create", "object.read", "object.delete"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) reserve(t *testing.T, size int64) storage.Upload {
	t.Helper()
	u, e := f.svc.CreateUpload(t.Context(), f.owner, f.bucket.ID, size)
	if e != nil {
		t.Fatal(e)
	}
	return u
}

func (f *fixture) put(t *testing.T) storage.Object {
	t.Helper()
	u := f.reserve(t, 4)
	d := sha256.Sum256([]byte("data"))
	o, e := f.svc.CompleteUpload(t.Context(), f.owner, f.bucket.ID, u.ID, "name.html", &d, strings.NewReader("data"))
	if e != nil || o.Size != 4 || o.Digest != d || o.ContentType != "application/octet-stream" {
		t.Fatalf("put: %+v, %v", o, e)
	}
	return o
}

func TestPrivateStorage(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	o := f.put(t)
	for _, other := range []identity.ProjectScope{actor(t, "p", "b", identity.PrincipalOperator), actor(t, "p", "a", identity.PrincipalUser), actor(t, "q", "a", identity.PrincipalOperator)} {
		if _, body, e := f.svc.GetObject(ctx, other, f.bucket.ID, o.ID); e == nil || body != nil {
			t.Fatal("read private object")
		}
		if _, e := f.svc.CreateUpload(ctx, other, f.bucket.ID, 0); e == nil {
			t.Fatal("private write")
		}
		if items, _, _, e := f.svc.ListObjectsPage(ctx, other, f.bucket.ID, "", 2); e == nil || len(items) != 0 {
			t.Fatal("private list")
		}
		if e := f.svc.DeleteObject(ctx, other, f.bucket.ID, o.ID); e == nil {
			t.Fatal("private delete")
		}
	}
	if _, e := f.svc.CreateUpload(ctx, f.owner, f.bucket.ID, 1); !errors.Is(e, storage.ErrBucketQuota) {
		t.Fatalf("quota: %v", e)
	}
	b, _, _, e := f.svc.ListBucketsPage(ctx, actor(t, "p", "b", identity.PrincipalOperator), "", 1)
	if e != nil || len(b) != 1 {
		t.Fatal(b, e)
	}
	_, body, e := f.svc.GetObject(ctx, f.owner, f.bucket.ID, o.ID)
	if e != nil {
		t.Fatal(e)
	}
	data, e := io.ReadAll(body)
	body.Close()
	if e != nil || string(data) != "data" {
		t.Fatal(string(data), e)
	}
	var reads int
	if e = f.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='object.read' AND target_id=?", o.ID).Scan(&reads); e != nil || reads != 1 {
		t.Fatal(reads, e)
	}
}

func TestStorageAuditFailureAndRetry(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	exec(t, f.db, "CREATE TRIGGER reject BEFORE INSERT ON audit_events WHEN NEW.action='object.create' BEGIN SELECT RAISE(ABORT,'audit fault'); END")
	u := f.reserve(t, 4)
	if _, e := f.svc.CompleteUpload(ctx, f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("data")); e == nil {
		t.Fatal("published without audit")
	}
	for _, dir := range []string{"objects", "staging"} {
		entries, err := os.ReadDir(filepath.Join(f.root, dir))
		if err != nil || len(entries) != 0 {
			t.Fatalf("after failed metadata commit %s has %d entries, %v", dir, len(entries), err)
		}
	}
	exec(t, f.db, "DROP TRIGGER reject")
	o := f.put(t)
	exec(t, f.db, "CREATE TRIGGER reject BEFORE INSERT ON audit_events WHEN NEW.action IN ('object.read','object.delete') BEGIN SELECT RAISE(ABORT,'audit fault'); END")
	if _, r, e := f.svc.GetObject(ctx, f.owner, f.bucket.ID, o.ID); e == nil || r != nil {
		t.Fatal("read without audit")
	}
	if e := f.svc.DeleteObject(ctx, f.owner, f.bucket.ID, o.ID); e == nil {
		t.Fatal("deleted without audit")
	}
	exec(t, f.db, "DROP TRIGGER reject")
	_, r, e := f.svc.GetObject(ctx, f.owner, f.bucket.ID, o.ID)
	if e != nil || r == nil {
		t.Fatalf("object bytes lost after delete audit failure: reader=%v err=%v", r, e)
	}
	if body, readErr := io.ReadAll(r); readErr != nil || string(body) != "data" {
		_ = r.Close()
		t.Fatalf("object data after delete audit failure = %q, %v", body, readErr)
	}
	_ = r.Close()
	if e := f.svc.DeleteObject(ctx, f.owner, f.bucket.ID, o.ID); e != nil {
		t.Fatal(e)
	}
	if _, r, e := f.svc.GetObject(ctx, f.owner, f.bucket.ID, o.ID); !errors.Is(e, storage.ErrNotFound) || r != nil {
		t.Fatalf("successfully deleted object remains visible: reader=%v err=%v", r, e)
	}
}

func TestStorageDeleteSurfacesBlobRemovalFailureAfterMetadataCommit(t *testing.T) {
	f := newFixture(t)
	o := f.put(t)
	failing := &failOnceRemoveStore{BlobStore: f.blobs, fail: true}
	svc := f.service(t, failing)
	if err := svc.DeleteObject(t.Context(), f.owner, f.bucket.ID, o.ID); err == nil {
		t.Fatal("delete hid post-commit blob removal failure")
	}
	if _, reader, err := svc.GetObject(t.Context(), f.owner, f.bucket.ID, o.ID); !errors.Is(err, storage.ErrNotFound) || reader != nil {
		t.Fatalf("metadata remained visible after committed delete: reader=%v err=%v", reader, err)
	}
	key := storage.BlobKey{ProjectID: f.owner.ProjectID(), ID: o.BlobID}
	reader, err := f.blobs.Open(t.Context(), key)
	if err != nil {
		t.Fatalf("test expected residual bytes following injected removal error: %v", err)
	}
	_ = reader.Close()
	recovery, err := identity.NewStorageRecoveryScope(f.owner.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RecoverProjectObjectDeletions(t.Context(), recovery); err != nil {
		t.Fatalf("retry pending removal: %v", err)
	}
	if _, err := f.blobs.Open(t.Context(), key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("retry retained deleted object bytes: %v", err)
	}
	repo := storage.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite), f.limits)
	pending, err := repo.ListDeleteRecovery(t.Context(), recovery, "", storage.MaxListLimit)
	if err != nil || len(pending) != 0 {
		t.Fatalf("recovery journal after successful retry = %v, %v", pending, err)
	}
}

func TestStorageTickets(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	o := f.put(t)
	url, e := f.svc.CreateDownloadURL(ctx, f.owner, f.bucket.ID, o.ID)
	if e != nil {
		t.Fatal(e)
	}
	token, ok := strings.CutPrefix(url, "https://example.test/v1/projects/p/storage/signed/")
	if !ok {
		t.Fatal("wrong URL path")
	}
	_, body, e := f.svc.GetSignedObject(ctx, "p", token)
	if e != nil {
		t.Fatal(e)
	}
	body.Close()
	for _, bad := range []struct {
		svc            *storage.Service
		project, token string
	}{{f.svc, "q", token}, {f.service(t, f.blobs), "p", token}, {f.svc, "p", token + "A"}} {
		if _, r, e := bad.svc.GetSignedObject(ctx, bad.project, bad.token); e == nil || r != nil {
			t.Fatal("redeemed invalid ticket")
		}
	}
	raw, mac, _ := strings.Cut(token, ".")
	payload, e := base64.RawURLEncoding.DecodeString(raw)
	if e != nil {
		t.Fatal(e)
	}
	for _, field := range []string{"object", "expiry"} {
		var c map[string]any
		if e = json.Unmarshal(payload, &c); e != nil {
			t.Fatal(e)
		}
		if field == "object" {
			c[field] = "other"
		} else {
			c[field] = 1
		}
		modified, _ := json.Marshal(c)
		if _, r, e := f.svc.GetSignedObject(ctx, "p", base64.RawURLEncoding.EncodeToString(modified)+"."+mac); e == nil || r != nil {
			t.Fatal("tampering")
		}
	}
	exec(t, f.db, "DELETE FROM policies WHERE action='object.read'")
	if _, r, e := f.svc.GetSignedObject(ctx, "p", token); e == nil || r != nil {
		t.Fatal("ignored revocation")
	}
}

func TestStorageReservedCompletion(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	u := f.reserve(t, 4)
	exec(t, f.db, "INSERT INTO policies(project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at) VALUES ('p','deny','object',?,'object.create','deny','{\"op\":\"true\"}',1,'now')", f.bucket.ID)
	if _, e := f.svc.CompleteUpload(ctx, f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("data")); !errors.Is(e, storage.ErrDenied) {
		t.Fatal(e)
	}
	exec(t, f.db, "DELETE FROM policies WHERE id='deny'")
	if _, err := f.svc.CompleteUpload(ctx, f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("bad")); !errors.Is(err, storage.ErrSizeMismatch) {
		t.Fatal(err)
	}
	for _, input := range []string{"", "xxxxx", "xxxx"} {
		u = f.reserve(t, 4)
		d := sha256.Sum256([]byte("data"))
		if _, e := f.svc.CompleteUpload(ctx, f.owner, f.bucket.ID, u.ID, "", &d, strings.NewReader(input)); e == nil {
			t.Fatalf("accepted %q", input)
		}
	}
	u = f.reserve(t, 4)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := f.svc.CompleteUpload(ctx, f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("data"))
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	success := 0
	for e := range errs {
		if e == nil {
			success++
		} else if !errors.Is(e, storage.ErrConflict) {
			t.Fatal(e)
		}
	}
	if success != 1 {
		t.Fatal(success)
	}
}

type faultStore struct {
	storage.BlobStore
	fault   error
	removed int
}

func (s *faultStore) Commit(context.Context, storage.StagedBlob, storage.BlobKey) error {
	return s.fault
}
func (s *faultStore) Remove(ctx context.Context, key storage.BlobKey) error {
	s.removed++
	return s.BlobStore.Remove(ctx, key)
}

func TestStorageCleanupFollowsPublicationOwnership(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		err   error
		count int
	}{{storage.ErrConflict, 0}, {errors.New("write"), 0}, {&storage.CommitError{Err: errors.New("sync")}, 0}, {&storage.CommitError{Err: errors.New("sync"), Published: true}, 1}} {
		b := &faultStore{BlobStore: f.blobs, fault: tc.err}
		u := f.reserve(t, 4)
		_, e := f.service(t, b).CompleteUpload(t.Context(), f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("data"))
		if !errors.Is(e, tc.err) || b.removed != tc.count {
			t.Fatal(e, b.removed)
		}
	}
}

type blobKeyRecorder struct {
	storage.BlobStore
	staged, committed, opened storage.BlobKey
	removed                   []storage.BlobKey
}

func (r *blobKeyRecorder) Stage(ctx context.Context, key storage.BlobKey, src io.Reader, maxBytes int64) (storage.StagedBlob, error) {
	r.staged = key
	return r.BlobStore.Stage(ctx, key, src, maxBytes)
}

func (r *blobKeyRecorder) Commit(ctx context.Context, staged storage.StagedBlob, key storage.BlobKey) error {
	r.committed = key
	return r.BlobStore.Commit(ctx, staged, key)
}

func (r *blobKeyRecorder) Open(ctx context.Context, key storage.BlobKey) (io.ReadCloser, error) {
	r.opened = key
	return r.BlobStore.Open(ctx, key)
}

func (r *blobKeyRecorder) Remove(ctx context.Context, key storage.BlobKey) error {
	r.removed = append(r.removed, key)
	return r.BlobStore.Remove(ctx, key)
}

func TestStorageDerivesBlobKeysFromProjectScope(t *testing.T) {
	f := newFixture(t)
	recorder := &blobKeyRecorder{BlobStore: f.blobs}
	f.svc = f.service(t, recorder)
	ctx := t.Context()
	reservation := f.reserve(t, 4)
	object, err := f.svc.CompleteUpload(ctx, f.owner, f.bucket.ID, reservation.ID, "other-project/example", nil, strings.NewReader("data"))
	if err != nil {
		t.Fatal(err)
	}
	_, file, err := f.svc.GetObject(ctx, f.owner, f.bucket.ID, object.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteObject(ctx, f.owner, f.bucket.ID, object.ID); err != nil {
		t.Fatal(err)
	}
	want := storage.BlobKey{ProjectID: f.owner.ProjectID(), ID: reservation.ID}
	if recorder.staged != want || recorder.committed != want || recorder.opened != want {
		t.Fatalf("storage keys from project scope: staged=%v committed=%v opened=%v, want %v", recorder.staged, recorder.committed, recorder.opened, want)
	}
	if len(recorder.removed) != 1 || recorder.removed[0] != want {
		t.Fatalf("delete used %v, want %v", recorder.removed, want)
	}

	abandoned := f.reserve(t, 4)
	recovery, err := identity.NewStorageRecoveryScope(f.owner.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RecoverProjectUploads(ctx, recovery); err != nil {
		t.Fatal(err)
	}
	want = storage.BlobKey{ProjectID: recovery.ProjectID(), ID: abandoned.ID}
	if len(recorder.removed) != 2 || recorder.removed[1] != want {
		t.Fatalf("recovery removals = %v, want abandoned key %v", recorder.removed, want)
	}
}

type blockingReader struct {
	started, release chan struct{}
	done             bool
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	close(r.started)
	<-r.release
	r.done = true
	return copy(p, "x"), io.EOF
}

func TestStorageDiscardDoesNotWaitForOtherUploads(t *testing.T) {
	f := newFixture(t)
	slow := f.reserve(t, 1)
	bad := f.reserve(t, 1)
	ctx := t.Context()
	reader := &blockingReader{started: make(chan struct{}), release: make(chan struct{})}
	first := make(chan error, 1)
	go func() { _, e := f.svc.CompleteUpload(ctx, f.owner, f.bucket.ID, slow.ID, "", nil, reader); first <- e }()
	<-reader.started
	second := make(chan error, 1)
	go func() {
		_, e := f.svc.CompleteUpload(ctx, f.owner, f.bucket.ID, bad.ID, "", nil, strings.NewReader(""))
		second <- e
	}()
	select {
	case err := <-second:
		if !errors.Is(err, storage.ErrSizeMismatch) {
			t.Error(err)
		}
	case <-time.After(time.Second):
		t.Error("unrelated stream prevented failed stage cleanup")
	}
	close(reader.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

func TestStorageHiddenBucketPagination(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		exec(t, f.db, "INSERT INTO buckets VALUES ('p',?,?,5,1,'2026-12-09T00:00:00.000000000Z')", id, id)
	}
	exec(t, f.db, "DELETE FROM policies WHERE action='bucket.read'")
	for _, id := range []string{"a", "c"} {
		exec(t, f.db, `INSERT INTO policies(project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at) VALUES ('p',?,'bucket',?,'bucket.read','allow','{"op":"true"}',1,'now')`, id, id)
	}
	first, next, more, err := f.svc.ListBucketsPage(ctx, f.owner, "", 1)
	if err != nil || len(first) != 1 || first[0].ID != "a" || next != "a" || !more {
		t.Fatal(first, next, more, err)
	}
	last, next, more, err := f.svc.ListBucketsPage(ctx, f.owner, next, 1)
	if err != nil || len(last) != 1 || last[0].ID != "c" || next != "c" || more {
		t.Fatal(last, next, more, err)
	}
}

type policyChangingStore struct {
	storage.BlobStore
	db     *sql.DB
	bucket string
}

func (s policyChangingStore) Commit(ctx context.Context, staged storage.StagedBlob, key storage.BlobKey) error {
	if err := s.BlobStore.Commit(ctx, staged, key); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "UPDATE buckets SET policy_version=policy_version+1 WHERE project_id='p' AND id=?", s.bucket)
	return err
}

func TestStoragePolicyChangeAfterPublicationPreventsCompletion(t *testing.T) {
	f := newFixture(t)
	u := f.reserve(t, 4)
	svc := f.service(t, policyChangingStore{f.blobs, f.db, f.bucket.ID})
	if _, err := svc.CompleteUpload(t.Context(), f.owner, f.bucket.ID, u.ID, "", nil, strings.NewReader("data")); !errors.Is(err, storage.ErrConflict) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(f.root, "objects"))
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if _, err = f.svc.CreateUpload(t.Context(), f.owner, f.bucket.ID, 4); err != nil {
		t.Fatal(err)
	}
}

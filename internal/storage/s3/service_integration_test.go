package s3

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/storage"
)

func TestRustFSStorageServiceAcceptance(t *testing.T) {
	a, client := newRustFSFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	db, err := sqlite.Open(ctx, t.TempDir()+"/nucleus.db")
	if err != nil {
		t.Fatal("could not open the service acceptance database")
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal("could not migrate the service acceptance database")
	}
	for _, project := range []string{"project-a", "project-b"} {
		if _, err := db.ExecContext(ctx, "INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)", project, project, project, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal("could not create a service acceptance project")
		}
	}
	limits := storage.Limits{MaxObjectBytes: 4, BucketQuotaBytes: 4, ProjectQuotaBytes: 8, MaxConcurrentUploads: 3, ReservationTTL: time.Minute}
	dbFacade := dbx.New(db, dbx.SQLite)
	repo := storage.NewSQLiteRepository(dbFacade, limits)
	policies := policy.NewSQLiteRepository(dbFacade)
	newService := func(blobs storage.BlobStore) *storage.Service {
		t.Helper()
		service, err := storage.NewService(repo, blobs, policies, audit.NewRepository(dbFacade), limits, "https://example.test")
		if err != nil {
			t.Fatal("could not construct the storage service")
		}
		return service
	}
	ownerA := s3AcceptanceScope(t, "project-a", "owner-a")
	ownerB := s3AcceptanceScope(t, "project-b", "owner-b")
	service := newService(a)
	bucketA, err := service.CreateBucket(ctx, ownerA, "private-a")
	if err != nil {
		t.Fatal("could not create project A bucket")
	}
	bucketB, err := service.CreateBucket(ctx, ownerB, "private-b")
	if err != nil {
		t.Fatal("could not create project B bucket")
	}
	bucketRecovery, err := service.CreateBucket(ctx, ownerA, "recovery-a")
	if err != nil {
		t.Fatal("could not create project A recovery bucket")
	}

	first, err := service.CreateUpload(ctx, ownerA, bucketA.ID, 4)
	if err != nil {
		t.Fatal("could not reserve the service acceptance upload")
	}
	digest := sha256.Sum256([]byte("data"))
	ready, err := service.CompleteUpload(ctx, ownerA, bucketA.ID, first.ID, "private.txt", &digest, strings.NewReader("data"))
	if err != nil || ready.Status != storage.ObjectReady || ready.Digest != digest {
		t.Fatalf("S3 service upload = %+v, %v", ready, err)
	}
	if _, err := service.CreateUpload(ctx, ownerA, bucketA.ID, 1); !errors.Is(err, storage.ErrBucketQuota) {
		t.Fatalf("S3 service ignored bucket quota: %v", err)
	}
	if _, _, err := service.GetObject(ctx, ownerB, bucketA.ID, ready.ID); err == nil {
		t.Fatal("project B read project A's object")
	}
	read, body, err := service.GetObject(ctx, ownerA, bucketA.ID, ready.ID)
	if err != nil || read.BlobID != ready.BlobID {
		t.Fatalf("S3 service read returned %+v, %v", read, err)
	}
	data, readErr := io.ReadAll(body)
	closeErr := body.Close()
	if readErr != nil || closeErr != nil || string(data) != "data" {
		t.Fatal("S3 service read returned incorrect bytes")
	}

	badDigestUpload, err := service.CreateUpload(ctx, ownerB, bucketB.ID, 4)
	if err != nil {
		t.Fatal("could not reserve integrity-mismatch upload")
	}
	wrongDigest := sha256.Sum256([]byte("nope"))
	if _, err := service.CompleteUpload(ctx, ownerB, bucketB.ID, badDigestUpload.ID, "", &wrongDigest, strings.NewReader("data")); !errors.Is(err, storage.ErrDigestMismatch) {
		t.Fatalf("S3 service accepted an integrity mismatch: %v", err)
	}

	collision, err := service.CreateUpload(ctx, ownerB, bucketB.ID, 4)
	if err != nil {
		t.Fatal("could not reserve collision fixture")
	}
	collisionKey := storage.BlobKey{ProjectID: ownerB.ProjectID(), ID: collision.ID}
	wantExisting := "preserve me"
	if _, err := client.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String(a.cfg.Bucket), Key: aws.String(a.objectKey(collisionKey)), Body: strings.NewReader(wantExisting)}); err != nil {
		t.Fatal("could not seed immutable destination collision")
	}
	if _, err := service.CompleteUpload(ctx, ownerB, bucketB.ID, collision.ID, "", nil, strings.NewReader("data")); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("S3 service collision returned %v", err)
	}
	collisionBody, err := client.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String(a.cfg.Bucket), Key: aws.String(a.objectKey(collisionKey))})
	if err != nil {
		t.Fatal("S3 service removed the pre-existing collision object")
	}
	collisionBytes, readErr := io.ReadAll(collisionBody.Body)
	closeErr = collisionBody.Body.Close()
	if readErr != nil || closeErr != nil || string(collisionBytes) != wantExisting {
		t.Fatal("S3 service overwrote the pre-existing collision object")
	}

	if _, err := db.ExecContext(ctx, "DELETE FROM policies WHERE project_id=? AND resource_type='object' AND resource_id=? AND action='object.read'", ownerA.ProjectID(), bucketA.ID); err != nil {
		t.Fatal("could not revoke project A read policy")
	}
	if _, body, err := service.GetObject(ctx, ownerA, bucketA.ID, ready.ID); err == nil || body != nil {
		t.Fatal("S3 service ignored read policy revocation")
	}

	interrupted, err := service.CreateUpload(ctx, ownerA, bucketRecovery.ID, 4)
	if err != nil {
		t.Fatal("could not reserve interrupted upload")
	}
	interruptedKey := storage.BlobKey{ProjectID: ownerA.ProjectID(), ID: interrupted.ID}
	stage, err := a.Stage(ctx, interruptedKey, strings.NewReader("lost"), limits.MaxObjectBytes)
	if err != nil {
		t.Fatal("could not create interrupted upload stage")
	}
	if err := a.Commit(ctx, stage, interruptedKey); err != nil {
		t.Fatal("could not publish interrupted upload bytes")
	}
	// A fresh default client models the new process transport and credentials.
	restarted, err := New(ctx, a.cfg, nil)
	if err != nil {
		t.Fatal("could not construct the restarted S3 adapter")
	}
	restarted.now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	t.Cleanup(func() { _ = restarted.Close() })
	if _, err := restarted.Reconcile(ctx, nil); err != nil {
		t.Fatal("could not reconcile after restart")
	}
	restartedService := newService(restarted)
	recoveryScope, err := identity.NewStorageRecoveryScope(ownerA.ProjectID())
	if err != nil {
		t.Fatal("could not create upload recovery scope")
	}
	if err := restartedService.RecoverProjectUploads(ctx, recoveryScope); err != nil {
		t.Fatal("could not recover interrupted upload metadata")
	}
	if _, err := restarted.Open(ctx, interruptedKey); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("interrupted published bytes survived recovery: %v", err)
	}
	state, err := repo.GetUpload(ctx, ownerA, bucketRecovery.ID, interrupted.ID, time.Now())
	if err != nil || state.State != storage.UploadReleased {
		t.Fatalf("interrupted upload state = %+v, %v", state, err)
	}
	if _, err := restarted.Open(ctx, storage.BlobKey{ProjectID: ownerA.ProjectID(), ID: ready.BlobID}); err != nil {
		t.Fatal("restart recovery removed the completed object")
	}
	if _, err := restarted.Open(ctx, collisionKey); err != nil {
		t.Fatal("restart reconciliation removed the unrelated collision object")
	}
}

func s3AcceptanceScope(t *testing.T, project, principalID string) identity.ProjectScope {
	t.Helper()
	principal, err := identity.NewPrincipal(principalID, identity.PrincipalOperator)
	if err != nil {
		t.Fatal("could not create project test principal")
	}
	scope, err := identity.NewProjectScope(principal, project, "owner", []string{
		"bucket.create", "bucket.read", "object.create", "object.read", "object.delete",
	})
	if err != nil {
		t.Fatal("could not create project test scope")
	}
	return scope
}

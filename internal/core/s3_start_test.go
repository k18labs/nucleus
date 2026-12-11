package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/config/s3config"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/storage"
)

func TestS3ServeValidatesListenersBeforeOpeningDatabase(t *testing.T) {
	cfg := testConfig(t)
	cfg.Storage.Driver = config.StorageS3
	cfg.Storage.Path = ""
	cfg.Server.Listen = "invalid listener"
	app, err := Start(t.Context(), cfg, discardLogger())
	if app != nil {
		_ = app.Close()
		t.Fatal("startup returned an application with an invalid listener")
	}
	if err == nil || !strings.Contains(err.Error(), "invalid listener") {
		t.Fatalf("S3 startup returned %v", err)
	}
	if _, err := os.Stat(cfg.Database.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("listener validation touched the database: %v", err)
	}
}

func TestS3ServeStartsWithRustFS(t *testing.T) {
	config := testConfig(t)
	config = rustFSRuntimeConfig(t, config)
	exerciseS3RuntimeRestart(t, config)
}

func TestS3PostgresServeRestartsWithRustFS(t *testing.T) {
	config := postgresAppConfig(t, 4)
	config = rustFSRuntimeConfig(t, config)
	exerciseS3RuntimeRestart(t, config)
}

func rustFSRuntimeConfig(t *testing.T, cfg config.Config) config.Config {
	t.Helper()
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	access, secret := os.Getenv("S3_TEST_ACCESS_KEY"), os.Getenv("S3_TEST_SECRET_KEY")
	if endpoint == "" || access == "" || secret == "" {
		t.Skip("S3_TEST_ENDPOINT and disposable S3_TEST credentials are required")
	}
	t.Setenv("AWS_ACCESS_KEY_ID", access)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secret)
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") || net.ParseIP(parsed.Hostname()) == nil || !net.ParseIP(parsed.Hostname()).IsLoopback() {
		t.Fatal("S3_TEST_ENDPOINT must be a loopback HTTP origin")
	}
	objectClient := awss3.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(access, secret, ""),
	}, func(options *awss3.Options) {
		options.BaseEndpoint = aws.String(endpoint)
		options.UsePathStyle = true
	})
	bucket := "nucleus-core-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if _, err := objectClient.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal("could not create the disposable RustFS bucket")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if uploads, err := objectClient.ListMultipartUploads(cleanup, &awss3.ListMultipartUploadsInput{Bucket: aws.String(bucket)}); err == nil {
			for _, upload := range uploads.Uploads {
				_, _ = objectClient.AbortMultipartUpload(cleanup, &awss3.AbortMultipartUploadInput{Bucket: aws.String(bucket), Key: upload.Key, UploadId: upload.UploadId})
			}
		}
		if objects, err := objectClient.ListObjectsV2(cleanup, &awss3.ListObjectsV2Input{Bucket: aws.String(bucket)}); err == nil {
			for _, object := range objects.Contents {
				_, _ = objectClient.DeleteObject(cleanup, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: object.Key})
			}
		}
		_, _ = objectClient.DeleteBucket(cleanup, &awss3.DeleteBucketInput{Bucket: aws.String(bucket)})
	})
	cfg.Storage.Driver = config.StorageS3
	cfg.Storage.Path = ""
	cfg.Storage.S3 = &s3config.Config{
		Endpoint: endpoint, Region: "us-east-1", Bucket: bucket, Prefix: "nucleus/core-test/" + uuid.NewString(),
		PathStyle: true, AllowInsecureLoopback: true,
		PartSize: s3config.DefaultPartSize, Concurrency: s3config.DefaultConcurrency,
		RequestTimeout: s3config.DefaultRequestTimeout,
	}
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Server.GRPCListen = "127.0.0.1:0"
	return cfg
}

func exerciseS3RuntimeRestart(t *testing.T, cfg config.Config) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	app, err := Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal("S3 runtime failed to start against RustFS")
	}
	if !app.acceptingRequests() {
		_ = app.Close()
		t.Fatal("S3 runtime did not become ready")
	}
	if duplicate, err := Start(ctx, cfg, discardLogger()); err == nil || duplicate != nil {
		if duplicate != nil {
			_ = duplicate.Close()
		}
		_ = app.Close()
		t.Fatal("S3 runtime allowed a second process against the same database")
	}
	project, err := app.projects.Create(ctx, "S3 runtime", "s3-runtime")
	if err != nil {
		_ = app.Close()
		t.Fatal("could not create the S3 startup recovery project")
	}
	principal, err := identity.NewPrincipal("s3-runtime-owner", identity.PrincipalOperator)
	if err != nil {
		_ = app.Close()
		t.Fatal("could not create the S3 startup recovery principal")
	}
	scope, err := identity.NewProjectScope(principal, project.ID, "owner", []string{
		"bucket.create", "bucket.read", "object.create", "object.read", "object.delete",
	})
	if err != nil {
		_ = app.Close()
		t.Fatal("could not scope the S3 startup recovery principal")
	}
	bucketMetadata, err := app.storage.CreateBucket(ctx, scope, "runtime")
	if err != nil {
		_ = app.Close()
		t.Fatal("could not create S3 startup recovery bucket")
	}
	readyUpload, err := app.storage.CreateUpload(ctx, scope, bucketMetadata.ID, 5)
	if err != nil {
		_ = app.Close()
		t.Fatal("could not reserve ready S3 startup fixture")
	}
	readyBytes := []byte("ready")
	readyDigest := sha256.Sum256(readyBytes)
	readyObject, err := app.storage.CompleteUpload(ctx, scope, bucketMetadata.ID, readyUpload.ID, "ready.txt", &readyDigest, strings.NewReader(string(readyBytes)))
	if err != nil {
		_ = app.Close()
		t.Fatal("could not complete ready S3 startup fixture")
	}
	interrupted, err := app.storage.CreateUpload(ctx, scope, bucketMetadata.ID, 4)
	if err != nil {
		_ = app.Close()
		t.Fatal("could not reserve interrupted S3 startup fixture")
	}
	interruptedKey := storage.BlobKey{ProjectID: project.ID, ID: interrupted.ID}
	staged, err := app.blobs.Stage(ctx, interruptedKey, strings.NewReader("lost"), 4)
	if err != nil {
		_ = app.Close()
		t.Fatal("could not stage interrupted S3 startup fixture")
	}
	if err := app.blobs.Commit(ctx, staged, interruptedKey); err != nil {
		_ = app.Close()
		t.Fatal("could not publish interrupted S3 startup fixture")
	}
	if err := app.Close(); err != nil {
		t.Fatal("S3 runtime did not close cleanly")
	}
	app, err = Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal("S3 runtime did not restart after interrupted upload")
	}
	defer app.Close()
	if body, err := app.blobs.Open(ctx, interruptedKey); !errors.Is(err, storage.ErrNotFound) {
		if body != nil {
			_ = body.Close()
		}
		t.Fatalf("startup recovery retained interrupted S3 bytes: %v", err)
	}
	readyBody, err := app.blobs.Open(ctx, storage.BlobKey{ProjectID: project.ID, ID: readyObject.BlobID})
	if err != nil {
		t.Fatal("startup recovery removed completed S3 bytes")
	}
	bytes, readErr := io.ReadAll(readyBody)
	closeErr := readyBody.Close()
	if readErr != nil || closeErr != nil || string(bytes) != string(readyBytes) {
		t.Fatal("completed S3 bytes changed across startup recovery")
	}
	if readyObject.Size != int64(len(readyBytes)) || readyObject.Digest != readyDigest {
		t.Fatalf("ready S3 object metadata size=%d digest=%x; want size=%d digest=%x", readyObject.Size, readyObject.Digest, len(readyBytes), readyDigest)
	}
	servedObject, authorizedBody, err := app.storage.GetObject(ctx, scope, bucketMetadata.ID, readyObject.ID)
	if err != nil {
		t.Fatal("authorized object read failed after PostgreSQL/S3 restart:", err)
	}
	servedBytes, readErr := io.ReadAll(authorizedBody)
	closeErr = authorizedBody.Close()
	if readErr != nil || closeErr != nil || servedObject.ID != readyObject.ID || servedObject.Size != int64(len(readyBytes)) || servedObject.Digest != readyDigest || string(servedBytes) != string(readyBytes) {
		t.Fatalf("authorized object after PostgreSQL/S3 restart = %+v bytes=%q readErr=%v closeErr=%v", servedObject, servedBytes, readErr, closeErr)
	}
	var state string
	query := "SELECT state FROM uploads WHERE project_id=? AND bucket_id=? AND id=?"
	if cfg.Database.Driver == config.DatabasePostgres {
		query = "SELECT state FROM uploads WHERE project_id=$1 AND bucket_id=$2 AND id=$3"
	}
	if err := app.db.QueryRowContext(ctx, query, project.ID, bucketMetadata.ID, interrupted.ID).Scan(&state); err != nil || state != string(storage.UploadReleased) {
		t.Fatalf("interrupted S3 reservation state = %q, %v", state, err)
	}
}

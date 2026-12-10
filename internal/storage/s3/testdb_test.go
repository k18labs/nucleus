package s3

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"

	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/blobtest"
)

// TestRustFSFixtureHealth exercises the real fixture without needing the
// object adapter or S3 credentials.
func TestRustFSFixtureHealth(t *testing.T) {
	base := rustFSFixtureEndpoint(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("health").String(), nil)
	if err != nil {
		t.Fatal("could not build the RustFS health request")
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal("could not reach the configured RustFS fixture")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("RustFS health status = %d; want 200", response.StatusCode)
	}
}

func rustFSFixtureEndpoint(t *testing.T) *url.URL {
	t.Helper()
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_TEST_ENDPOINT is unset; start the RustFS integration fixture")
	}
	base, err := url.Parse(endpoint)
	if err != nil || base.Scheme != "http" || base.User != nil || base.RawQuery != "" ||
		base.Fragment != "" || (base.Path != "" && base.Path != "/") ||
		!net.ParseIP(base.Hostname()).IsLoopback() {
		t.Fatal("S3_TEST_ENDPOINT must be a loopback HTTP origin without credentials")
	}
	return base
}

type lostStageReply struct {
	S3API
	wrote bool
}

func (c *lostStageReply) PutObject(ctx context.Context, input *awss3.PutObjectInput, opts ...func(*awss3.Options)) (*awss3.PutObjectOutput, error) {
	out, err := c.S3API.PutObject(ctx, input, opts...)
	if err != nil {
		return out, err
	}
	c.wrote = true
	return nil, errors.New("simulated lost reply from the RustFS stage")
}

func newRustFSFixture(t *testing.T) (*Adapter, *awss3.Client) {
	t.Helper()
	endpoint := rustFSFixtureEndpoint(t)
	access, secret := os.Getenv("S3_TEST_ACCESS_KEY"), os.Getenv("S3_TEST_SECRET_KEY")
	if access == "" || secret == "" {
		t.Fatal("configured RustFS object tests require disposable S3_TEST_ACCESS_KEY and S3_TEST_SECRET_KEY")
	}
	isolateAWS(t)
	t.Setenv("AWS_ACCESS_KEY_ID", access)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secret)
	cfg := testConfig()
	cfg.Endpoint, cfg.PathStyle, cfg.AllowInsecureLoopback = endpoint.String(), true, true
	cfg.Region = "us-east-1"
	cfg.Bucket = "nucleus-test-" + uuid.NewString()
	a, err := New(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal("could not configure the RustFS object fixture")
	}
	t.Cleanup(func() { _ = a.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := a.client.(*awss3.Client)
	bucket := aws.String(cfg.Bucket)
	if _, err := client.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: bucket}); err != nil {
		t.Fatal("could not create the disposable RustFS bucket")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if uploads, err := client.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: bucket}); err == nil {
			for _, upload := range uploads.Uploads {
				_, _ = client.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: bucket, Key: upload.Key, UploadId: upload.UploadId})
			}
		}
		if objects, err := client.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: bucket}); err == nil {
			for _, object := range objects.Contents {
				_, _ = client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: bucket, Key: object.Key})
			}
		}
		if _, err := client.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: bucket}); err != nil {
			t.Error("could not clean up the disposable RustFS bucket")
		}
	})
	return a, client
}

func TestRustFSStageObjectsAndProjectPrefixes(t *testing.T) {
	a, client := newRustFSFixture(t)
	cfg := a.cfg
	bucket := aws.String(cfg.Bucket)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	id := uuid.NewString()
	for _, project := range []string{"project-a", "project-b"} {
		key := storage.BlobKey{ProjectID: project, ID: id}
		for _, body := range []string{"small " + project, strings.Repeat(project, int(cfg.PartSize)/len(project)+1)} {
			staged, err := a.Stage(ctx, key, strings.NewReader(body), int64(len(body)))
			if err != nil || staged == nil {
				t.Fatalf("could not stage object for %s", project)
			}
			if staged.Size() != int64(len(body)) || staged.Digest() != sha256.Sum256([]byte(body)) {
				t.Fatalf("staged size or digest differs for %s", project)
			}
		}
	}
	failedKey := storage.BlobKey{ProjectID: "project-a", ID: id}
	oversized := &generatedStageSource{remaining: cfg.PartSize + 2}
	if result, err := a.Stage(ctx, failedKey, oversized, cfg.PartSize+1); result != nil || !errors.Is(err, storage.ErrObjectTooLarge) {
		t.Fatal("RustFS multipart stage did not enforce the byte ceiling")
	}
	canceled, stop := context.WithCancel(ctx)
	defer stop()
	cancelSource := &generatedStageSource{remaining: 3 * cfg.PartSize}
	cancelAfterMultipartStart := readerFunc(func(p []byte) (int, error) {
		n, err := cancelSource.Read(p)
		if cancelSource.read.Load() > cfg.PartSize+1 {
			// The SDK has initiated multipart before it reads past the
			// threshold. Cancel while that upload still requires an abort.
			stop()
		}
		return n, err
	})
	if result, err := a.Stage(canceled, failedKey, cancelAfterMultipartStart, 3*cfg.PartSize); result != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("RustFS multipart stage did not return caller cancellation")
	}

	ambiguous := &lostStageReply{S3API: client}
	ambiguousAdapter, err := New(ctx, cfg, ambiguous)
	if err != nil {
		t.Fatal("could not configure the RustFS lost-reply fixture")
	}
	t.Cleanup(func() { _ = ambiguousAdapter.Close() })
	if result, err := ambiguousAdapter.Stage(ctx, failedKey, strings.NewReader("lost reply"), 10); !ambiguous.wrote ||
		result != nil || !errors.Is(err, errStageUpload) || errors.Is(err, errStageCleanup) {
		t.Fatal("RustFS lost-reply stage did not clean its own published object")
	}

	for _, project := range []string{"project-a", "project-b"} {
		prefix := cfg.Prefix + "/projects/" + project + "/staging/" + id + "/"
		objects, err := client.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: bucket, Prefix: aws.String(prefix)})
		if err != nil || len(objects.Contents) != 2 {
			t.Fatalf("expected two retained stages under the RustFS prefix for %s", project)
		}
		want := map[[sha256.Size]byte]bool{
			sha256.Sum256([]byte("small " + project)):                                        true,
			sha256.Sum256([]byte(strings.Repeat(project, int(cfg.PartSize)/len(project)+1))): true,
		}
		for _, object := range objects.Contents {
			reply, err := client.GetObject(ctx, &awss3.GetObjectInput{Bucket: bucket, Key: object.Key})
			if err != nil {
				t.Fatalf("could not read the RustFS stage for %s", project)
			}
			digest := sha256.New()
			_, readErr := io.Copy(digest, reply.Body)
			closeErr := reply.Body.Close()
			token := strings.TrimPrefix(aws.ToString(object.Key), prefix)
			hashed := [sha256.Size]byte(digest.Sum(nil))
			if readErr != nil || closeErr != nil || !want[hashed] || reply.Metadata["nucleus-stage-token"] != token {
				t.Fatalf("stored bytes or ownership metadata differs for %s", project)
			}
			delete(want, hashed)
		}
	}
	uploads, err := client.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: bucket})
	if err != nil || len(uploads.Uploads) != 0 {
		t.Fatal("failed stage left an incomplete RustFS multipart upload")
	}
}

func TestRustFSRequiresConditionalCopyDestination(t *testing.T) {
	a, client := newRustFSFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	bucket := aws.String(a.cfg.Bucket)
	prefix := a.cfg.Prefix + "/copy-check/"
	first, second, destination := prefix+"first", prefix+"second", prefix+"destination"
	for _, object := range []string{first, second} {
		if _, err := client.PutObject(ctx, &awss3.PutObjectInput{Bucket: bucket, Key: aws.String(object), Body: strings.NewReader(object)}); err != nil {
			t.Fatal("could not stage the conditional copy fixture")
		}
	}
	copyTo := func(source string) error {
		_, err := client.CopyObject(ctx, &awss3.CopyObjectInput{
			Bucket:      bucket,
			Key:         aws.String(destination),
			CopySource:  aws.String(a.cfg.Bucket + "/" + source),
			IfNoneMatch: aws.String("*"),
		}, stageSingleAttempt)
		return err
	}
	if err := copyTo(first); err != nil {
		t.Fatalf("conditional CopyObject to an absent destination failed with HTTP status %d", stageHTTPStatus(err))
	}
	if err := copyTo(second); !stageWriteConflict(err) {
		t.Errorf("RustFS must reject conditional CopyObject to an occupied destination; HTTP status %d", stageHTTPStatus(err))
	}
	obj, err := client.GetObject(ctx, &awss3.GetObjectInput{Bucket: bucket, Key: aws.String(destination)})
	if err != nil {
		t.Fatal("could not read the conditional copy destination")
	}
	defer obj.Body.Close()
	data, err := io.ReadAll(obj.Body)
	if err != nil || string(data) != first {
		t.Error("conditional CopyObject did not preserve the original destination")
	}
}

func TestRustFSReconcileRemovesOnlyStaleStagesAndMultipartUploads(t *testing.T) {
	a, client := newRustFSFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	bucket := aws.String(a.cfg.Bucket)
	liveKey := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
	staleKey := storage.BlobKey{ProjectID: "project-b", ID: uuid.NewString()}
	liveStage, err := a.Stage(ctx, liveKey, strings.NewReader("live stage"), 32)
	if err != nil {
		t.Fatal("could not create the live RustFS stage")
	}
	staleStage, err := a.Stage(ctx, staleKey, strings.NewReader("stale stage"), 32)
	if err != nil {
		t.Fatal("could not create the stale RustFS stage")
	}
	liveToken, ok := liveStage.(*stageToken)
	if !ok {
		t.Fatal("RustFS stage has an unexpected token type")
	}
	staleToken, ok := staleStage.(*stageToken)
	if !ok {
		t.Fatal("RustFS stage has an unexpected token type")
	}
	createMPU := func(key storage.BlobKey) string {
		attempt := uuid.NewString()
		objectKey := aws.String(a.cfg.Prefix + "/projects/" + key.ProjectID + "/staging/" + key.ID + "/" + attempt)
		created, err := client.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{Bucket: bucket, Key: objectKey})
		if err != nil || created == nil || aws.ToString(created.UploadId) == "" {
			t.Fatal("could not create the RustFS multipart reconciliation fixture")
		}
		return aws.ToString(created.UploadId)
	}
	liveMPU := createMPU(liveKey)
	staleMPU := createMPU(staleKey)
	// Move the adapter clock forward past both the configured reservation
	// lifetime and safety allowances, making only these fixture entries stale.
	a.now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	report, err := a.Reconcile(ctx, map[storage.UploadKey]struct{}{{ProjectID: liveKey.ProjectID, ID: liveKey.ID}: {}})
	if err != nil || report.Removed != 2 {
		t.Fatalf("RustFS Reconcile = %+v, %v; want the stale stage and MPU removed", report, err)
	}
	if _, err := client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: bucket, Key: aws.String(liveToken.objectKey)}); err != nil {
		t.Fatal("RustFS reconciliation removed the live stage")
	}
	if _, err := client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: bucket, Key: aws.String(staleToken.objectKey)}); !isNotFound(err) {
		t.Fatal("RustFS reconciliation retained the stale stage")
	}
	remaining, err := client.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: bucket, Prefix: aws.String(a.cfg.Prefix + "/projects/")})
	if err != nil || len(remaining.Uploads) != 1 || aws.ToString(remaining.Uploads[0].UploadId) != liveMPU {
		t.Fatal("RustFS reconciliation did not preserve exactly the live multipart upload")
	}
	if aws.ToString(remaining.Uploads[0].UploadId) == staleMPU {
		t.Fatal("RustFS reconciliation retained the stale multipart upload")
	}
}

func TestRustFSBlobStoreContract(t *testing.T) {
	base, client := newRustFSFixture(t)
	blobtest.Run(t, func(t *testing.T, namespace string) storage.BlobStore {
		cfg := base.cfg
		cfg.Prefix = base.cfg.Prefix + "/contract/" + namespace
		store, err := New(t.Context(), cfg, client)
		if err != nil {
			t.Fatal("could not open namespaced RustFS BlobStore")
		}
		// Make omitted fixture stages old enough to reconcile. Live snapshot
		// entries remain protected regardless of their object age.
		store.now = func() time.Time { return time.Now().Add(48 * time.Hour) }
		return store
	})
}

package s3

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/storage"
)

type reconcileS3 struct {
	S3API
	objects   func(context.Context, *awss3.ListObjectsV2Input) (*awss3.ListObjectsV2Output, error)
	multipart func(context.Context, *awss3.ListMultipartUploadsInput) (*awss3.ListMultipartUploadsOutput, error)
	remove    func(context.Context, *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error)
	abort     func(context.Context, *awss3.AbortMultipartUploadInput) (*awss3.AbortMultipartUploadOutput, error)
}

func (s reconcileS3) ListObjectsV2(ctx context.Context, input *awss3.ListObjectsV2Input, _ ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error) {
	return s.objects(ctx, input)
}

func (s reconcileS3) ListMultipartUploads(ctx context.Context, input *awss3.ListMultipartUploadsInput, _ ...func(*awss3.Options)) (*awss3.ListMultipartUploadsOutput, error) {
	return s.multipart(ctx, input)
}

func (s reconcileS3) DeleteObject(ctx context.Context, input *awss3.DeleteObjectInput, _ ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error) {
	return s.remove(ctx, input)
}

func (s reconcileS3) AbortMultipartUpload(ctx context.Context, input *awss3.AbortMultipartUploadInput, _ ...func(*awss3.Options)) (*awss3.AbortMultipartUploadOutput, error) {
	return s.abort(ctx, input)
}

func newReconcileTest(t *testing.T, client S3API) *Adapter {
	t.Helper()
	a, err := New(t.Context(), testConfig(), client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func objectStage(project, upload, attempt string, modified time.Time) types.Object {
	key := testConfig().Prefix + "/projects/" + project + "/staging/" + upload + "/" + attempt
	return types.Object{Key: aws.String(key), LastModified: aws.Time(modified)}
}

func multipartStage(project, upload, attempt, uploadID string, initiated time.Time) types.MultipartUpload {
	key := testConfig().Prefix + "/projects/" + project + "/staging/" + upload + "/" + attempt
	return types.MultipartUpload{Key: aws.String(key), UploadId: aws.String(uploadID), Initiated: aws.Time(initiated)}
}

func TestReconcilePagesAndPreservesLiveAndRecentStages(t *testing.T) {
	now := time.Now()
	aID, bID := uuid.NewString(), uuid.NewString()
	projectA, projectB := "project-a", "project-b"
	base := testConfig().Prefix + "/projects/"
	prefixA, prefixB := base+projectA+"/staging/", base+projectB+"/staging/"
	old := now.Add(-30 * time.Hour)
	recent := now.Add(-time.Minute)
	var deleted []string
	var rootPage, projectAPage int
	fake := reconcileS3{
		objects: func(_ context.Context, input *awss3.ListObjectsV2Input) (*awss3.ListObjectsV2Output, error) {
			switch {
			case aws.ToString(input.Delimiter) == "/":
				rootPage++
				if input.ContinuationToken == nil {
					return &awss3.ListObjectsV2Output{CommonPrefixes: []types.CommonPrefix{{Prefix: aws.String(base + projectA + "/")}}, IsTruncated: aws.Bool(true), NextContinuationToken: aws.String("root-2")}, nil
				}
				return &awss3.ListObjectsV2Output{CommonPrefixes: []types.CommonPrefix{{Prefix: aws.String(base + projectB + "/")}}}, nil
			case aws.ToString(input.Prefix) == prefixA:
				projectAPage++
				if input.ContinuationToken == nil {
					return &awss3.ListObjectsV2Output{Contents: []types.Object{
						objectStage(projectA, aID, uuid.NewString(), old),
						{Key: aws.String(prefixA + aID + "/not-a-uuid"), LastModified: aws.Time(old)},
						{Key: aws.String(prefixA + uuid.NewString() + "/" + uuid.NewString()), LastModified: aws.Time(recent)},
					}, IsTruncated: aws.Bool(true), NextContinuationToken: aws.String("project-a-2")}, nil
				}
				return &awss3.ListObjectsV2Output{Contents: []types.Object{{Key: aws.String(prefixA + uuid.NewString() + "/" + uuid.NewString()), LastModified: aws.Time(old)}}}, nil
			case aws.ToString(input.Prefix) == prefixB:
				return &awss3.ListObjectsV2Output{Contents: []types.Object{{Key: aws.String(prefixB + bID + "/" + uuid.NewString()), LastModified: aws.Time(old)}}}, nil
			default:
				t.Fatalf("unexpected object listing prefix %q", aws.ToString(input.Prefix))
				return nil, nil
			}
		},
		multipart: func(_ context.Context, input *awss3.ListMultipartUploadsInput) (*awss3.ListMultipartUploadsOutput, error) {
			if aws.ToString(input.Prefix) != base {
				t.Fatalf("multipart listing escaped install prefix: %q", aws.ToString(input.Prefix))
			}
			return &awss3.ListMultipartUploadsOutput{}, nil
		},
		remove: func(_ context.Context, input *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
			deleted = append(deleted, aws.ToString(input.Key))
			return nil, nil
		},
		abort: func(context.Context, *awss3.AbortMultipartUploadInput) (*awss3.AbortMultipartUploadOutput, error) {
			return nil, nil
		},
	}
	a := newReconcileTest(t, fake)
	a.now = func() time.Time { return now }
	live := map[storage.UploadKey]struct{}{{ProjectID: projectA, ID: aID}: {}}
	report, err := a.Reconcile(t.Context(), live)
	if err != nil || report.Removed != 2 || report.Preserved != 2 || rootPage != 2 || projectAPage != 2 || len(deleted) != 2 {
		t.Fatalf("Reconcile = %+v, %v, roots %d, A pages %d, deletes %d", report, err, rootPage, projectAPage, len(deleted))
	}
	if strings.Contains(strings.Join(deleted, "\n"), prefixA+aID+"/") {
		t.Fatal("Reconcile deleted a live upload stage")
	}
}

func TestReconcilePaginatesMultipartAndPreservesLiveUploads(t *testing.T) {
	now := time.Now()
	liveID, staleID := uuid.NewString(), uuid.NewString()
	base := testConfig().Prefix + "/projects/"
	var markers []string
	var aborted []*awss3.AbortMultipartUploadInput
	fake := reconcileS3{
		objects: func(_ context.Context, input *awss3.ListObjectsV2Input) (*awss3.ListObjectsV2Output, error) {
			if aws.ToString(input.Delimiter) != "/" {
				t.Fatal("unexpected object stage request")
			}
			return &awss3.ListObjectsV2Output{}, nil
		},
		multipart: func(_ context.Context, input *awss3.ListMultipartUploadsInput) (*awss3.ListMultipartUploadsOutput, error) {
			markers = append(markers, aws.ToString(input.KeyMarker)+"|"+aws.ToString(input.UploadIdMarker))
			if input.KeyMarker == nil {
				return &awss3.ListMultipartUploadsOutput{
					Uploads: []types.MultipartUpload{
						multipartStage("project-a", liveID, uuid.NewString(), "live-mpu", now.Add(-30*time.Hour)),
						multipartStage("project-b", staleID, uuid.NewString(), "stale-mpu", now.Add(-30*time.Hour)),
					}, IsTruncated: aws.Bool(true), NextKeyMarker: aws.String(base + "project-b/staging/" + staleID), NextUploadIdMarker: aws.String("stale-mpu"),
				}, nil
			}
			if aws.ToString(input.KeyMarker) != base+"project-b/staging/"+staleID || aws.ToString(input.UploadIdMarker) != "stale-mpu" {
				t.Fatal("multipart page did not advance both markers")
			}
			return &awss3.ListMultipartUploadsOutput{Uploads: []types.MultipartUpload{
				{Key: aws.String(base + "project-b/staging/" + uuid.NewString() + "/" + uuid.NewString()), UploadId: aws.String("missing-init-time")},
			}}, nil
		},
		remove: func(context.Context, *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) { return nil, nil },
		abort: func(_ context.Context, input *awss3.AbortMultipartUploadInput) (*awss3.AbortMultipartUploadOutput, error) {
			aborted = append(aborted, input)
			return nil, nil
		},
	}
	a := newReconcileTest(t, fake)
	a.now = func() time.Time { return now }
	report, err := a.Reconcile(t.Context(), map[storage.UploadKey]struct{}{{ProjectID: "project-a", ID: liveID}: {}})
	if err != nil || report.Removed != 1 || report.Preserved != 2 || len(aborted) != 1 || len(markers) != 2 {
		t.Fatalf("Reconcile = %+v, %v, aborts %d, pages %d", report, err, len(aborted), len(markers))
	}
	if aws.ToString(aborted[0].UploadId) != "stale-mpu" || !strings.Contains(aws.ToString(aborted[0].Key), staleID) {
		t.Fatal("Reconcile aborted the wrong multipart upload")
	}
}

func TestReconcileRejectsInvalidLiveSnapshotBeforeListing(t *testing.T) {
	var calls int
	fake := reconcileS3{
		objects: func(context.Context, *awss3.ListObjectsV2Input) (*awss3.ListObjectsV2Output, error) {
			calls++
			return &awss3.ListObjectsV2Output{}, nil
		},
		multipart: func(context.Context, *awss3.ListMultipartUploadsInput) (*awss3.ListMultipartUploadsOutput, error) {
			calls++
			return &awss3.ListMultipartUploadsOutput{}, nil
		},
	}
	a := newReconcileTest(t, fake)
	if _, err := a.Reconcile(t.Context(), map[storage.UploadKey]struct{}{{ProjectID: "../foreign", ID: uuid.NewString()}: {}}); !errors.Is(err, storage.ErrInvalid) || calls != 0 {
		t.Fatalf("invalid snapshot = %v after %d calls", err, calls)
	}
}

func TestReconcileStopsBetweenPagesOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls int
	fake := reconcileS3{
		objects: func(_ context.Context, input *awss3.ListObjectsV2Input) (*awss3.ListObjectsV2Output, error) {
			calls++
			if input.ContinuationToken != nil {
				t.Fatal("Reconcile continued after cancellation")
			}
			cancel()
			return &awss3.ListObjectsV2Output{IsTruncated: aws.Bool(true), NextContinuationToken: aws.String("page-2")}, nil
		},
		multipart: func(context.Context, *awss3.ListMultipartUploadsInput) (*awss3.ListMultipartUploadsOutput, error) {
			t.Fatal("Reconcile reached multipart listing after cancellation")
			return nil, nil
		},
	}
	a := newReconcileTest(t, fake)
	if _, err := a.Reconcile(ctx, nil); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled Reconcile = %v after %d calls", err, calls)
	}
}

func TestReconcileReportsPartialCleanupAndCanRetry(t *testing.T) {
	now := time.Now()
	key := testConfig().Prefix + "/projects/project-a/staging/" + uuid.NewString() + "/" + uuid.NewString()
	remaining := []types.Object{{Key: aws.String(key), LastModified: aws.Time(now.Add(-30 * time.Hour))}}
	fail := true
	fake := reconcileS3{
		objects: func(_ context.Context, input *awss3.ListObjectsV2Input) (*awss3.ListObjectsV2Output, error) {
			if aws.ToString(input.Delimiter) == "/" {
				return &awss3.ListObjectsV2Output{CommonPrefixes: []types.CommonPrefix{{Prefix: aws.String(testConfig().Prefix + "/projects/project-a/")}}}, nil
			}
			return &awss3.ListObjectsV2Output{Contents: append([]types.Object(nil), remaining...)}, nil
		},
		multipart: func(context.Context, *awss3.ListMultipartUploadsInput) (*awss3.ListMultipartUploadsOutput, error) {
			return &awss3.ListMultipartUploadsOutput{}, nil
		},
		remove: func(_ context.Context, input *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
			if fail {
				fail = false
				return nil, errors.New("private object-store diagnostic")
			}
			remaining = nil
			return nil, nil
		},
	}
	a := newReconcileTest(t, fake)
	a.now = func() time.Time { return now }
	first, err := a.Reconcile(t.Context(), nil)
	if !errors.Is(err, errS3Reconcile) || first.Removed != 0 || strings.Contains(err.Error(), "private") {
		t.Fatalf("first cleanup = %+v, %v", first, err)
	}
	second, err := a.Reconcile(t.Context(), nil)
	if err != nil || second.Removed != 1 {
		t.Fatalf("retry cleanup = %+v, %v", second, err)
	}
}

func TestReconcileQuiescentRemovesRecentAbandonedStages(t *testing.T) {
	now := time.Now()
	key := testConfig().Prefix + "/projects/project-a/staging/" + uuid.NewString() + "/" + uuid.NewString()
	remaining := []types.Object{{Key: aws.String(key), LastModified: aws.Time(now.Add(-time.Minute))}}
	fake := reconcileS3{
		objects: func(_ context.Context, input *awss3.ListObjectsV2Input) (*awss3.ListObjectsV2Output, error) {
			if aws.ToString(input.Delimiter) == "/" {
				return &awss3.ListObjectsV2Output{CommonPrefixes: []types.CommonPrefix{{Prefix: aws.String(testConfig().Prefix + "/projects/project-a/")}}}, nil
			}
			return &awss3.ListObjectsV2Output{Contents: append([]types.Object(nil), remaining...)}, nil
		},
		multipart: func(context.Context, *awss3.ListMultipartUploadsInput) (*awss3.ListMultipartUploadsOutput, error) {
			return &awss3.ListMultipartUploadsOutput{}, nil
		},
		remove: func(_ context.Context, input *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
			if aws.ToString(input.Key) != key {
				t.Fatalf("deleted unexpected stage %q", aws.ToString(input.Key))
			}
			remaining = nil
			return nil, nil
		},
	}
	a := newReconcileTest(t, fake)
	a.now = func() time.Time { return now }
	ordinary, err := a.Reconcile(t.Context(), nil)
	if err != nil || ordinary.Removed != 0 || ordinary.Preserved != 1 || len(remaining) != 1 {
		t.Fatalf("ordinary Reconcile = %+v, %v; remaining %d", ordinary, err, len(remaining))
	}
	quiescent, err := a.ReconcileQuiescent(t.Context())
	if err != nil || quiescent.Removed != 1 || len(remaining) != 0 {
		t.Fatalf("ReconcileQuiescent = %+v, %v; remaining %d", quiescent, err, len(remaining))
	}
}

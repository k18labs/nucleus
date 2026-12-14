package s3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"

	"github.com/k18labs/nucleus/internal/storage"
)

type blobS3 struct {
	S3API
	copy   func(context.Context, *awss3.CopyObjectInput) (*awss3.CopyObjectOutput, error)
	head   func(context.Context, *awss3.HeadObjectInput) (*awss3.HeadObjectOutput, error)
	remove func(context.Context, *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error)
	get    func(context.Context, *awss3.GetObjectInput) (*awss3.GetObjectOutput, error)
}

func (s blobS3) CopyObject(ctx context.Context, in *awss3.CopyObjectInput, _ ...func(*awss3.Options)) (*awss3.CopyObjectOutput, error) {
	return s.copy(ctx, in)
}

func (s blobS3) HeadObject(ctx context.Context, in *awss3.HeadObjectInput, _ ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error) {
	return s.head(ctx, in)
}

func (s blobS3) DeleteObject(ctx context.Context, in *awss3.DeleteObjectInput, _ ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error) {
	return s.remove(ctx, in)
}

func (s blobS3) GetObject(ctx context.Context, in *awss3.GetObjectInput, _ ...func(*awss3.Options)) (*awss3.GetObjectOutput, error) {
	return s.get(ctx, in)
}

func newBlobTest(t *testing.T, client S3API) *Adapter {
	t.Helper()
	a, err := New(t.Context(), testConfig(), client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func stageFixture(a *Adapter, project string) *stageToken {
	key := storage.BlobKey{ProjectID: project, ID: uuid.NewString()}
	attempt := uuid.NewString()
	return &stageToken{
		adapter: a, blob: key, attempt: attempt,
		objectKey: a.cfg.Prefix + "/projects/" + project + "/staging/" + key.ID + "/" + attempt,
	}
}

func TestCommitAmbiguousOwnershipAndConflict(t *testing.T) {
	const marker = "fixture-provider-private-error"
	for _, test := range []struct {
		name        string
		code        string
		head        string
		wantLookup  bool
		wantPublish bool
	}{
		{name: "412 precondition", code: "PreconditionFailed"},
		{name: "409 conditional conflict", code: "ConditionalRequestConflict"},
		{name: "lost reply after publication", head: "matching", wantLookup: true, wantPublish: true},
		{name: "previous copy same stage", head: "previous", wantLookup: true},
		{name: "foreign stage owner", head: "foreign", wantLookup: true},
		{name: "missing ownership metadata", wantLookup: true},
		{name: "missing blob", head: "absent", wantLookup: true},
		{name: "failed head", head: "failed", wantLookup: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := "project-a"
			key := storage.BlobKey{ProjectID: project, ID: uuid.NewString()}
			wantKey := testConfig().Prefix + "/projects/" + project + "/objects/" + key.ID
			var token *stageToken
			var publication string
			copies, heads := 0, 0
			fake := blobS3{
				copy: func(_ context.Context, in *awss3.CopyObjectInput) (*awss3.CopyObjectOutput, error) {
					copies++
					publication = in.Metadata["nucleus-commit-token"]
					if aws.ToString(in.Bucket) != testConfig().Bucket || aws.ToString(in.Key) != wantKey ||
						aws.ToString(in.CopySource) != testConfig().Bucket+"/"+token.objectKey ||
						aws.ToString(in.IfNoneMatch) != "*" || in.CopySourceIfNoneMatch != nil ||
						in.Metadata["nucleus-stage-token"] != token.attempt || publication == token.attempt {
						t.Fatal("Commit did not use a scoped conditional copy and independent ownership token")
					}
					if _, err := uuid.Parse(publication); err != nil {
						t.Fatal("Commit did not issue an opaque publication token")
					}
					if test.code != "" {
						return nil, &smithy.GenericAPIError{Code: test.code, Message: marker}
					}
					return nil, errors.New(marker)
				},
				head: func(ctx context.Context, in *awss3.HeadObjectInput) (*awss3.HeadObjectOutput, error) {
					heads++
					if aws.ToString(in.Bucket) != testConfig().Bucket || aws.ToString(in.Key) != wantKey || checkCleanupContext(ctx) != nil {
						t.Fatal("Commit verification did not use a bounded lookup of the exact destination")
					}
					switch test.head {
					case "matching":
						return &awss3.HeadObjectOutput{Metadata: map[string]string{"nucleus-stage-token": token.attempt, "nucleus-commit-token": publication}}, nil
					case "previous":
						return &awss3.HeadObjectOutput{Metadata: map[string]string{"nucleus-stage-token": token.attempt, "nucleus-commit-token": uuid.NewString()}}, nil
					case "foreign":
						return &awss3.HeadObjectOutput{Metadata: map[string]string{"nucleus-stage-token": uuid.NewString(), "nucleus-commit-token": publication}}, nil
					case "absent":
						return nil, &smithy.GenericAPIError{Code: "NotFound", Message: marker}
					case "failed":
						return nil, errors.New(marker)
					default:
						return &awss3.HeadObjectOutput{}, nil
					}
				},
			}
			a := newBlobTest(t, fake)
			token = stageFixture(a, project)
			err := a.Commit(t.Context(), token, key)
			var failure *storage.CommitError
			if !errors.As(err, &failure) || failure.Published != test.wantPublish ||
				strings.Contains(err.Error(), marker) || errors.Is(err, storage.ErrConflict) != (test.code != "") ||
				copies != 1 || (heads == 1) != test.wantLookup {
				t.Fatalf("commit error = %v, failure = %+v, copies = %d, HEADs = %d", err, failure, copies, heads)
			}
		})
	}
}

func TestCommitConsumesStageAfterSuccessfulCopy(t *testing.T) {
	deleted := 0
	fake := blobS3{
		copy: func(context.Context, *awss3.CopyObjectInput) (*awss3.CopyObjectOutput, error) {
			return &awss3.CopyObjectOutput{CopyObjectResult: &types.CopyObjectResult{ETag: aws.String("etag")}}, nil
		},
		remove: func(_ context.Context, input *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
			deleted++
			if aws.ToString(input.Bucket) != testConfig().Bucket || aws.ToString(input.Key) == "" {
				t.Fatal("Commit did not discard its own stage")
			}
			return nil, nil
		},
	}
	a := newBlobTest(t, fake)
	token := stageFixture(a, "project-a")
	key := storage.BlobKey{ProjectID: token.blob.ProjectID, ID: uuid.NewString()}
	if err := a.Commit(t.Context(), token, key); err != nil {
		t.Fatalf("Commit = %v", err)
	}
	if deleted != 1 || !token.discarded {
		t.Fatalf("Commit cleanup count = %d, stage discarded = %v", deleted, token.discarded)
	}
	if err := a.Discard(t.Context(), token); err != nil || deleted != 1 {
		t.Fatalf("repeated Discard = %v, delete count %d", err, deleted)
	}
}

func TestCommitReportsPublishedIfStageCleanupFails(t *testing.T) {
	const marker = "private-delete-marker"
	deletes := 0
	fake := blobS3{
		copy: func(context.Context, *awss3.CopyObjectInput) (*awss3.CopyObjectOutput, error) {
			return &awss3.CopyObjectOutput{CopyObjectResult: &types.CopyObjectResult{ETag: aws.String("etag")}}, nil
		},
		remove: func(context.Context, *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
			deletes++
			if deletes == 1 {
				return nil, errors.New(marker)
			}
			return nil, nil
		},
	}
	a := newBlobTest(t, fake)
	token := stageFixture(a, "project-a")
	key := storage.BlobKey{ProjectID: token.blob.ProjectID, ID: uuid.NewString()}
	err := a.Commit(t.Context(), token, key)
	var failure *storage.CommitError
	if !errors.As(err, &failure) || !failure.Published || strings.Contains(err.Error(), marker) || deletes != 1 {
		t.Fatalf("Commit cleanup failure = %v, failure = %+v, deletes %d", err, failure, deletes)
	}
	if err := a.Discard(t.Context(), token); err != nil || deletes != 2 {
		t.Fatalf("retry stage cleanup = %v, deletes %d", err, deletes)
	}
}

func TestCommitDoesNotRetryAmbiguousConditionalCopy(t *testing.T) {
	var copies, heads atomic.Int32
	var stageID, commitID atomic.Value
	const marker = "private-copy-error"
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			copies.Add(1)
			stageID.Store(r.Header.Get("X-Amz-Meta-Nucleus-Stage-Token"))
			commitID.Store(r.Header.Get("X-Amz-Meta-Nucleus-Commit-Token"))
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "<Error><Code>InternalError</Code><Message>"+marker+"</Message></Error>")
		case http.MethodHead:
			heads.Add(1)
			w.Header().Set("X-Amz-Meta-Nucleus-Stage-Token", stageID.Load().(string))
			w.Header().Set("X-Amz-Meta-Nucleus-Commit-Token", commitID.Load().(string))
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer endpoint.Close()
	a := localSDK(t, endpoint.URL)
	token := stageFixture(a, "project-a")
	key := storage.BlobKey{ProjectID: token.blob.ProjectID, ID: uuid.NewString()}
	err := a.Commit(t.Context(), token, key)
	var failure *storage.CommitError
	if !errors.As(err, &failure) || !failure.Published || strings.Contains(err.Error(), marker) || copies.Load() != 1 || heads.Load() != 1 {
		t.Fatalf("ambiguous Commit = %v, failure = %+v, copies %d, HEADs %d", err, failure, copies.Load(), heads.Load())
	}
}

func TestCommitRejectsEmptySuccessfulCopyResponse(t *testing.T) {
	var copies, heads atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			copies.Add(1)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			heads.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer endpoint.Close()
	a := localSDK(t, endpoint.URL)
	token := stageFixture(a, "project-a")
	key := storage.BlobKey{ProjectID: token.blob.ProjectID, ID: uuid.NewString()}
	err := a.Commit(t.Context(), token, key)
	var failure *storage.CommitError
	if !errors.As(err, &failure) || failure.Published || errors.Is(err, storage.ErrConflict) || copies.Load() != 1 || heads.Load() != 1 {
		t.Fatalf("empty CopyObject response = %v, failure = %+v, copies %d, HEADs %d", err, failure, copies.Load(), heads.Load())
	}
}

func TestCommitRejectsInvalidStageAndProject(t *testing.T) {
	a := newBlobTest(t, blobS3{})
	b := newBlobTest(t, blobS3{})
	key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
	for _, token := range []storage.StagedBlob{nil, (*stageToken)(nil), stageFixture(b, key.ProjectID), stageFixture(a, "project-b")} {
		var err *storage.CommitError
		if got := a.Commit(t.Context(), token, key); !errors.Is(got, storage.ErrInvalid) ||
			!errors.As(got, &err) || err.Published {
			t.Fatalf("invalid Commit = %v", got)
		}
	}
}

func TestOpenAndRemoveUseProjectScopedKeys(t *testing.T) {
	projectA, projectB := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}, storage.BlobKey{ProjectID: "project-b"}
	projectB.ID = projectA.ID
	wantA := testConfig().Prefix + "/projects/project-a/objects/" + projectA.ID
	wantB := testConfig().Prefix + "/projects/project-b/objects/" + projectA.ID
	var opened, removed []string
	fake := blobS3{
		get: func(_ context.Context, input *awss3.GetObjectInput) (*awss3.GetObjectOutput, error) {
			opened = append(opened, aws.ToString(input.Key))
			return &awss3.GetObjectOutput{Body: io.NopCloser(strings.NewReader("bytes"))}, nil
		},
		remove: func(_ context.Context, input *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
			removed = append(removed, aws.ToString(input.Key))
			return nil, nil
		},
	}
	a := newBlobTest(t, fake)
	for _, key := range []storage.BlobKey{projectA, projectB} {
		reader, err := a.Open(t.Context(), key)
		if err != nil {
			t.Fatal("could not open scoped object")
		}
		body, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil || string(body) != "bytes" {
			t.Fatalf("Open body = %q, %v", body, err)
		}
		if err := a.Remove(t.Context(), key); err != nil {
			t.Fatal("could not remove scoped object")
		}
	}
	if len(opened) != 2 || opened[0] != wantA || opened[1] != wantB || len(removed) != 2 || removed[0] != wantA || removed[1] != wantB {
		t.Fatal("Open or Remove crossed project prefixes")
	}
}

func TestOpenNotFoundAndRemoveIsIdempotent(t *testing.T) {
	missing := &smithy.GenericAPIError{Code: "NoSuchKey"}
	fake := blobS3{
		get: func(context.Context, *awss3.GetObjectInput) (*awss3.GetObjectOutput, error) { return nil, missing },
		remove: func(context.Context, *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
			return nil, missing
		},
	}
	a := newBlobTest(t, fake)
	key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
	if _, err := a.Open(t.Context(), key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Open missing object = %v", err)
	}
	if err := a.Remove(t.Context(), key); err != nil {
		t.Fatalf("Remove missing object = %v", err)
	}
}

func TestOpenAndRemoveRedactProviderDiagnostics(t *testing.T) {
	const marker = "private-provider-diagnostic"
	providerErr := errors.New(marker)
	fake := blobS3{
		get: func(context.Context, *awss3.GetObjectInput) (*awss3.GetObjectOutput, error) { return nil, providerErr },
		remove: func(context.Context, *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
			return nil, providerErr
		},
	}
	a := newBlobTest(t, fake)
	key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
	if _, err := a.Open(t.Context(), key); !errors.Is(err, storage.ErrUnavailable) || strings.Contains(err.Error(), marker) {
		t.Fatalf("Open provider failure = %v", err)
	}
	if err := a.Remove(t.Context(), key); err == nil || strings.Contains(err.Error(), marker) {
		t.Fatalf("Remove provider failure = %v", err)
	}
}

func TestDiscardIsTokenScopedAndIdempotent(t *testing.T) {
	var removed int
	fake := blobS3{remove: func(_ context.Context, input *awss3.DeleteObjectInput) (*awss3.DeleteObjectOutput, error) {
		removed++
		if aws.ToString(input.Key) == "" || aws.ToString(input.Bucket) != testConfig().Bucket {
			t.Fatal("Discard did not use a token-scoped stage key")
		}
		return nil, nil
	}}
	a := newBlobTest(t, fake)
	b := newBlobTest(t, fake)
	token := stageFixture(a, "project-a")
	if err := b.Discard(t.Context(), token); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("foreign Discard = %v", err)
	}
	if err := a.Discard(t.Context(), token); err != nil {
		t.Fatal("could not discard own stage")
	}
	if err := a.Discard(t.Context(), token); err != nil || removed != 1 {
		t.Fatalf("repeated Discard = %v, deletes %d", err, removed)
	}
}

func TestRustFSConcurrentConditionalCommit(t *testing.T) {
	a, _ := newRustFSFixture(t)
	first := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
	final := storage.BlobKey{ProjectID: first.ProjectID, ID: uuid.NewString()}
	bodies := []string{"first writer", "second writer"}
	tokens := make([]storage.StagedBlob, len(bodies))
	for i, body := range bodies {
		var err error
		tokens[i], err = a.Stage(t.Context(), first, strings.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatal("could not stage competing RustFS fixture")
		}
	}
	type copyResult struct {
		index int
		err   error
	}
	ready, start := make(chan struct{}, len(tokens)), make(chan struct{})
	results := make(chan copyResult, len(tokens))
	for i, token := range tokens {
		go func() {
			ready <- struct{}{}
			<-start
			results <- copyResult{i, a.Commit(t.Context(), token, final)}
		}()
	}
	for range tokens {
		<-ready
	}
	close(start)
	winner := -1
	for range tokens {
		result := <-results
		switch {
		case result.err == nil && winner == -1:
			winner = result.index
		case errors.Is(result.err, storage.ErrConflict):
			var failure *storage.CommitError
			if !errors.As(result.err, &failure) || failure.Published {
				t.Error("competing Commit claimed a colliding destination")
			}
		default:
			t.Errorf("expected exactly one successful RustFS Commit, got %v", result.err)
		}
	}
	if winner == -1 {
		t.Fatal("neither RustFS commit won")
	}
	if got := readBlob(t, a, final); got != bodies[winner] {
		t.Fatal("RustFS collision changed the winning bytes")
	}
	stages, err := a.client.ListObjectsV2(t.Context(), &awss3.ListObjectsV2Input{
		Bucket: aws.String(a.cfg.Bucket), Prefix: aws.String(a.cfg.Prefix + "/projects/" + first.ProjectID + "/staging/"),
	})
	loserStage := tokens[1-winner].(*stageToken)
	if err != nil || len(stages.Contents) != 1 || aws.ToString(stages.Contents[0].Key) != loserStage.objectKey {
		t.Fatal("successful Commit did not consume exactly its own staged object")
	}
	wrongProject := storage.BlobKey{ProjectID: "project-b", ID: final.ID}
	if _, err := a.Open(t.Context(), wrongProject); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("same object ID in another project returned %v", err)
	}
	if err := a.Remove(t.Context(), final); err != nil {
		t.Fatal("could not remove the committed RustFS object")
	}
	if err := a.Remove(t.Context(), final); err != nil {
		t.Fatal("repeated RustFS object removal was not idempotent")
	}
	for _, token := range tokens {
		if err := a.Discard(t.Context(), token); err != nil {
			t.Fatal("could not discard an isolated RustFS stage")
		}
	}
	objects, err := a.client.ListObjectsV2(t.Context(), &awss3.ListObjectsV2Input{
		Bucket: aws.String(a.cfg.Bucket), Prefix: aws.String(a.cfg.Prefix + "/projects/" + first.ProjectID + "/staging/"),
	})
	if err != nil || len(objects.Contents) != 0 {
		t.Fatal("committed and discarded RustFS attempts must release their stages")
	}
}

func readBlob(t *testing.T, a *Adapter, key storage.BlobKey) string {
	t.Helper()
	reader, err := a.Open(t.Context(), key)
	if err != nil {
		t.Fatal("could not open committed fixture blob")
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal("could not read committed fixture blob")
	}
	return string(body)
}

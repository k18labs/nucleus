package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"

	"github.com/k18labs/nucleus/internal/storage"
)

type stageS3 struct {
	S3API
	put      func(context.Context, *awss3.PutObjectInput) (*awss3.PutObjectOutput, error)
	part     func(context.Context, *awss3.UploadPartInput) (*awss3.UploadPartOutput, error)
	complete func(context.Context, *awss3.CompleteMultipartUploadInput) (*awss3.CompleteMultipartUploadOutput, error)
	head     func(*awss3.HeadObjectInput) (*awss3.HeadObjectOutput, error)
	created  *awss3.CreateMultipartUploadInput
	aborted  []*awss3.AbortMultipartUploadInput
	deleted  []*awss3.DeleteObjectInput
}

func (s *stageS3) HeadObject(ctx context.Context, input *awss3.HeadObjectInput, _ ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error) {
	if err := checkCleanupContext(ctx); err != nil {
		return nil, err
	}
	return s.head(input)
}

func (s *stageS3) PutObject(ctx context.Context, input *awss3.PutObjectInput, _ ...func(*awss3.Options)) (*awss3.PutObjectOutput, error) {
	return s.put(ctx, input)
}

func (s *stageS3) CreateMultipartUpload(_ context.Context, input *awss3.CreateMultipartUploadInput, _ ...func(*awss3.Options)) (*awss3.CreateMultipartUploadOutput, error) {
	s.created = input
	return &awss3.CreateMultipartUploadOutput{UploadId: aws.String("upload-fixture")}, nil
}

func (s *stageS3) UploadPart(ctx context.Context, input *awss3.UploadPartInput, _ ...func(*awss3.Options)) (*awss3.UploadPartOutput, error) {
	return s.part(ctx, input)
}

func (s *stageS3) CompleteMultipartUpload(ctx context.Context, input *awss3.CompleteMultipartUploadInput, _ ...func(*awss3.Options)) (*awss3.CompleteMultipartUploadOutput, error) {
	return s.complete(ctx, input)
}

func (s *stageS3) AbortMultipartUpload(ctx context.Context, input *awss3.AbortMultipartUploadInput, _ ...func(*awss3.Options)) (*awss3.AbortMultipartUploadOutput, error) {
	if err := checkCleanupContext(ctx); err != nil {
		return nil, err
	}
	s.aborted = append(s.aborted, input)
	return &awss3.AbortMultipartUploadOutput{}, nil
}

func (s *stageS3) DeleteObject(ctx context.Context, input *awss3.DeleteObjectInput, _ ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error) {
	if err := checkCleanupContext(ctx); err != nil {
		return nil, err
	}
	s.deleted = append(s.deleted, input)
	return &awss3.DeleteObjectOutput{}, nil
}

func checkCleanupContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("missing cleanup deadline")
	}
	return nil
}

func newStageTest(t *testing.T, cfg Config, fake *stageS3) *Adapter {
	t.Helper()
	a, err := New(t.Context(), cfg, fake)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestStageMeasuresAndEnforcesByteLimits(t *testing.T) {
	errRead := errors.New("fixture source failure")
	tests := []struct {
		name  string
		body  string
		max   int64
		chunk int
		end   error
		want  error
	}{
		{name: "empty object with zero limit"},
		{name: "exact limit with short reads", body: "four", max: 4, chunk: 1},
		{name: "bytes and EOF in the same read", body: "four", max: 4, end: io.EOF},
		{name: "short body within the ceiling", body: "two", max: 8, chunk: 2},
		{name: "one byte over the call limit", body: "four", max: 3, want: storage.ErrObjectTooLarge},
		{name: "one byte over the configured limit", body: "123456789", max: 10, want: storage.ErrObjectTooLarge},
		{name: "source error with data", body: "some", max: 4, end: errRead, want: errRead},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var sent []byte
			puts := 0
			fake := &stageS3{put: func(_ context.Context, input *awss3.PutObjectInput) (*awss3.PutObjectOutput, error) {
				puts++
				var err error
				sent, err = io.ReadAll(input.Body)
				return &awss3.PutObjectOutput{}, err
			}}
			cfg := testConfig()
			cfg.MaxObjectBytes = 8
			a := newStageTest(t, cfg, fake)
			body := test.body
			src := readerFunc(func(p []byte) (int, error) {
				if body == "" {
					return 0, io.EOF
				}
				if test.chunk > 0 && len(p) > test.chunk {
					p = p[:test.chunk]
				}
				n := copy(p, body)
				body = body[n:]
				if body == "" {
					return n, test.end
				}
				return n, nil
			})
			result, err := a.Stage(t.Context(), storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}, src, test.max)
			if test.want != nil {
				if result != nil || !errors.Is(err, test.want) || puts != 0 || len(fake.deleted) != 0 {
					t.Fatalf("stage = %v, %v; PUTs = %d, deletes = %d", result, err, puts, len(fake.deleted))
				}
				return
			}
			if err != nil || result == nil {
				t.Fatalf("stage = %v, %v", result, err)
			}
			if result.Size() != int64(len(test.body)) || result.Digest() != sha256.Sum256([]byte(test.body)) || string(sent) != test.body {
				t.Fatalf("stage size = %d, digest = %x, sent = %q", result.Size(), result.Digest(), sent)
			}
		})
	}
}

func TestStageRejectsNoProgressAndCancellationBeforeRemoteWrites(t *testing.T) {
	a := newStageTest(t, testConfig(), &stageS3{})
	key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := readerFunc(func([]byte) (int, error) {
		cancel()
		return 0, nil
	})
	if got, err := a.Stage(ctx, key, src, 8); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stage = %v, %v", got, err)
	}
	stalled := readerFunc(func([]byte) (int, error) { return 0, nil })
	if got, err := a.Stage(t.Context(), key, stalled, 8); got != nil || !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("stalled stage = %v, %v", got, err)
	}
}

func TestStageScopesStagingOwnershipAndCleansAmbiguousPut(t *testing.T) {
	const privateMarker = "private-provider-error-marker"
	id := uuid.NewString()
	var puts []*awss3.PutObjectInput
	fake := &stageS3{put: func(_ context.Context, input *awss3.PutObjectInput) (*awss3.PutObjectOutput, error) {
		puts = append(puts, input)
		switch len(puts) {
		case 2:
			return nil, errors.New(privateMarker)
		case 3:
			return nil, &smithy.GenericAPIError{Code: "PreconditionFailed", Message: privateMarker}
		default:
			return &awss3.PutObjectOutput{}, nil
		}
	}}
	fake.head = func(input *awss3.HeadObjectInput) (*awss3.HeadObjectOutput, error) {
		if len(puts) != 2 || aws.ToString(input.Key) != aws.ToString(puts[1].Key) {
			t.Fatal("staging HEAD did not target the ambiguous attempt")
		}
		return &awss3.HeadObjectOutput{Metadata: puts[1].Metadata}, nil
	}
	cfg := testConfig()
	a := newStageTest(t, cfg, fake)
	for i, project := range []string{"project-a", "project-b", "project-a"} {
		staged, err := a.Stage(t.Context(), storage.BlobKey{ProjectID: project, ID: id}, strings.NewReader("sample"), 12)
		switch i {
		case 0:
			if err != nil || staged == nil {
				t.Fatalf("first stage = %v, %v", staged, err)
			}
		case 1:
			if err == nil || staged != nil || strings.Contains(err.Error(), privateMarker) {
				t.Fatalf("ambiguous stage = %v, %v", staged, err)
			}
		case 2:
			if !errors.Is(err, storage.ErrConflict) || staged != nil || strings.Contains(err.Error(), privateMarker) {
				t.Fatalf("conflicting stage = %v, %v", staged, err)
			}
		}
		input := puts[i]
		prefix := cfg.Prefix + "/projects/" + project + "/staging/" + id + "/"
		token := strings.TrimPrefix(aws.ToString(input.Key), prefix)
		if _, err := uuid.Parse(token); err != nil || aws.ToString(input.Bucket) != cfg.Bucket ||
			aws.ToString(input.IfNoneMatch) != "*" || input.Metadata["nucleus-stage-token"] != token {
			t.Fatalf("unexpected stage target %q and ownership metadata", aws.ToString(input.Key))
		}
	}
	if *puts[0].Key == *puts[2].Key {
		t.Fatal("two attempts for one scoped upload used the same physical key")
	}
	if len(fake.deleted) != 1 || *fake.deleted[0].Key != *puts[1].Key || *fake.deleted[0].Bucket != cfg.Bucket {
		t.Fatalf("expected deletion of only the ambiguous attempt, got %d deletes", len(fake.deleted))
	}
}

func TestStageAbortsUnpublishedMultipart(t *testing.T) {
	for _, test := range []struct {
		name string
		want error
	}{
		{name: "client cancellation", want: context.Canceled},
		{name: "failed upload part", want: errStageUpload},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.MaxObjectBytes = 8 * cfg.PartSize
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fake := &stageS3{part: func(ctx context.Context, _ *awss3.UploadPartInput) (*awss3.UploadPartOutput, error) {
				if test.want == context.Canceled {
					cancel()
					return nil, ctx.Err()
				}
				return nil, errors.New("private part error")
			}}
			a := newStageTest(t, cfg, fake)
			src := &generatedStageSource{remaining: cfg.MaxObjectBytes}
			result, err := a.Stage(ctx, storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}, src, cfg.MaxObjectBytes)
			if result != nil || err != test.want || src.read.Load() >= cfg.MaxObjectBytes {
				t.Fatalf("failed stage = %v, %v, after %d bytes", result, err, src.read.Load())
			}
			if fake.created == nil || len(fake.aborted) != 1 || len(fake.deleted) != 0 ||
				*fake.aborted[0].Key != *fake.created.Key || *fake.aborted[0].UploadId != "upload-fixture" {
				t.Fatalf("expected bounded abort with no published object to delete, got %d aborts and %d deletes", len(fake.aborted), len(fake.deleted))
			}
		})
	}
}

func TestStageDoesNotRetryAmbiguousConditionalPut(t *testing.T) {
	var putCount, deleteCount atomic.Int32
	var owner atomic.Value
	const marker = "private-retry-marker"
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			owner.Store(r.Header.Get("X-Amz-Meta-Nucleus-Stage-Token"))
			if putCount.Add(1) == 1 {
				// Model a stored object with an ambiguous response. A second
				// conditional PUT would report a collision with our own object.
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "<Error><Code>InternalError</Code><Message>"+marker+"</Message></Error>")
			} else {
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
			}
		case http.MethodHead:
			w.Header().Set("X-Amz-Meta-Nucleus-Stage-Token", owner.Load().(string))
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			deleteCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer endpoint.Close()
	a := localSDK(t, endpoint.URL)
	key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
	staged, err := a.Stage(t.Context(), key, strings.NewReader("data"), 4)
	if staged != nil || !errors.Is(err, errStageUpload) || strings.Contains(err.Error(), marker) ||
		putCount.Load() != 1 || deleteCount.Load() != 1 {
		t.Fatalf("ambiguous PUT = %v, %v, with %d PUTs and %d deletes", staged, err, putCount.Load(), deleteCount.Load())
	}
}

func TestStagePreservesObjectOnConditionalFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		code int
		xml  string
	}{
		{"bodyless precondition failure", http.StatusPreconditionFailed, ""},
		{"conditional request conflict", http.StatusConflict, "<Error><Code>ConditionalRequestConflict</Code></Error>"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var writes, checks atomic.Int32
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					writes.Add(1)
					w.WriteHeader(test.code)
					_, _ = io.WriteString(w, test.xml)
					return
				}
				checks.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer endpoint.Close()
			a := localSDK(t, endpoint.URL)
			key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
			result, err := a.Stage(t.Context(), key, strings.NewReader("data"), 4)
			if result != nil || !errors.Is(err, storage.ErrConflict) || writes.Load() != 1 || checks.Load() != 0 {
				t.Fatalf("conditional PUT = %v, %v, with %d PUTs and %d cleanup requests", result, err, writes.Load(), checks.Load())
			}
		})
	}
}

func TestStageRequiresOwnershipForAmbiguousPublicationCleanup(t *testing.T) {
	for _, test := range []struct {
		name            string
		headStatus      int
		meta            string
		wantCleanupFail bool
	}{
		{name: "absent", headStatus: http.StatusNotFound},
		{name: "missing owner", headStatus: http.StatusOK, wantCleanupFail: true},
		{name: "different owner", headStatus: http.StatusOK, meta: "foreign-token", wantCleanupFail: true},
		{name: "head denied", headStatus: http.StatusForbidden, wantCleanupFail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var heads, deletes atomic.Int32
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPut:
					w.WriteHeader(http.StatusInternalServerError)
				case http.MethodHead:
					heads.Add(1)
					if test.meta != "" {
						w.Header().Set("X-Amz-Meta-Nucleus-Stage-Token", test.meta)
					}
					w.WriteHeader(test.headStatus)
				case http.MethodDelete:
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer endpoint.Close()
			a := localSDK(t, endpoint.URL)
			key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
			result, err := a.Stage(t.Context(), key, strings.NewReader("data"), 4)
			if result != nil || !errors.Is(err, errStageUpload) || errors.Is(err, errStageCleanup) != test.wantCleanupFail ||
				heads.Load() != 1 || deletes.Load() != 0 {
				t.Fatalf("ambiguous PUT with HEAD %d = %v, %v, with %d HEADs and %d deletes",
					test.headStatus, result, err, heads.Load(), deletes.Load())
			}
		})
	}
}

func TestStageRejectsIncompleteMultipartInitiationResponse(t *testing.T) {
	for _, test := range []struct {
		name string
		xml  string
	}{
		{"absent upload ID", "<InitiateMultipartUploadResult/>"},
		{"empty upload ID", "<InitiateMultipartUploadResult><UploadId></UploadId></InitiateMultipartUploadResult>"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
					w.Header().Set("Content-Type", "application/xml")
					_, _ = io.WriteString(w, test.xml)
					return
				}
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer endpoint.Close()
			a := localSDK(t, endpoint.URL)
			key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
			size := a.cfg.PartSize + 1
			result, err := a.Stage(t.Context(), key, &generatedStageSource{remaining: size}, size)
			if result != nil || err != errStageUpload || requests.Load() != 1 {
				t.Fatalf("incomplete initiation = %v, %v, after %d requests; want fixed error and only initiation request", result, err, requests.Load())
			}
		})
	}
}

type nilMultipartResult struct{ S3API }

func (nilMultipartResult) CreateMultipartUpload(context.Context, *awss3.CreateMultipartUploadInput, ...func(*awss3.Options)) (*awss3.CreateMultipartUploadOutput, error) {
	return nil, nil
}

func TestStagingTransferRejectsNilMultipartResult(t *testing.T) {
	client := &stagingTransfer{S3API: nilMultipartResult{}}
	if out, err := client.CreateMultipartUpload(t.Context(), &awss3.CreateMultipartUploadInput{}); out != nil || err != errStageUpload {
		t.Fatalf("create result = %v, %v; want fixed staging error", out, err)
	}
}

func TestStageRedactsMultipartCompletionErrorAndChecksOwnership(t *testing.T) {
	const marker = "private-completion-failure"
	var logs bytes.Buffer
	logger := log.Default()
	output := logger.Writer()
	logger.SetOutput(&logs)
	t.Cleanup(func() { logger.SetOutput(output) })

	for _, test := range []struct {
		name        string
		useOwnToken bool
		otherToken  string
		wantDeletes int
	}{
		{name: "owned stage", useOwnToken: true, wantDeletes: 1},
		{name: "different owner", otherToken: "foreign-token"},
		{name: "missing owner"},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs.Reset()
			cfg := testConfig()
			fake := &stageS3{
				part: func(context.Context, *awss3.UploadPartInput) (*awss3.UploadPartOutput, error) {
					return &awss3.UploadPartOutput{ETag: aws.String("part-etag")}, nil
				},
				complete: func(context.Context, *awss3.CompleteMultipartUploadInput) (*awss3.CompleteMultipartUploadOutput, error) {
					return nil, errors.New(marker)
				},
			}
			headCalls := 0
			fake.head = func(input *awss3.HeadObjectInput) (*awss3.HeadObjectOutput, error) {
				headCalls++
				if aws.ToString(input.Key) != aws.ToString(fake.created.Key) {
					t.Fatal("staging HEAD did not target the ambiguous multipart completion")
				}
				out := &awss3.HeadObjectOutput{}
				switch {
				case test.useOwnToken:
					out.Metadata = fake.created.Metadata
				case test.otherToken != "":
					out.Metadata = map[string]string{stageTokenMetadata: test.otherToken}
				}
				return out, nil
			}
			a := newStageTest(t, cfg, fake)
			size := cfg.PartSize + 1
			key := storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}
			result, err := a.Stage(t.Context(), key, &generatedStageSource{remaining: size}, size)
			if result != nil || !errors.Is(err, errStageUpload) || strings.Contains(err.Error(), marker) ||
				errors.Is(err, errStageCleanup) == test.useOwnToken ||
				!strings.Contains(logs.String(), errStageUpload.Error()) || strings.Contains(logs.String(), marker) ||
				headCalls != 1 || len(fake.aborted) != 1 || len(fake.deleted) != test.wantDeletes {
				t.Fatalf("multipart completion = %v, %v, with %d HEADs, %d aborts and %d deletes; safe log = %t",
					result, err, headCalls, len(fake.aborted), len(fake.deleted), !strings.Contains(logs.String(), marker))
			}
		})
	}
}

type generatedStageSource struct {
	remaining int64
	read      atomic.Int64
}

func (s *generatedStageSource) Read(p []byte) (int, error) {
	if s.remaining == 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), s.remaining))
	clear(p[:n])
	s.remaining -= int64(n)
	s.read.Add(int64(n))
	return n, nil
}

func TestStageBoundsMultipartReadAheadAtConfiguredLimits(t *testing.T) {
	for _, test := range []struct {
		name string
		size int64
	}{{"default", 64 << 20}, {"maximum", 1 << 30}} {
		t.Run(test.name, func(t *testing.T) {
			if testing.Short() && test.size == 1<<30 {
				t.Skip("large streaming fixture")
			}
			cfg := testConfig()
			cfg.MaxObjectBytes = test.size
			src := &generatedStageSource{remaining: test.size}
			var sent atomic.Int64
			var active atomic.Int32
			var largestBacklog int64 // Updated only by the source reader.
			source := readerFunc(func(p []byte) (int, error) {
				alreadySent := sent.Load()
				n, err := src.Read(p)
				largestBacklog = max(largestBacklog, src.read.Load()-alreadySent)
				return n, err
			})
			fake := &stageS3{
				part: func(ctx context.Context, input *awss3.UploadPartInput) (*awss3.UploadPartOutput, error) {
					if active.Add(1) != 1 {
						panic("concurrent UploadPart with concurrency one")
					}
					defer active.Add(-1)
					if sent.Load() == 0 {
						// Withhold the first send until the producer fills its bounded read-ahead.
						timer := time.NewTimer(3 * time.Second)
						defer timer.Stop()
						check := time.NewTicker(time.Millisecond)
						defer check.Stop()
						for src.read.Load() < 2*cfg.PartSize {
							select {
							case <-ctx.Done():
								return nil, ctx.Err()
							case <-timer.C:
								return nil, errors.New("did not fill the second part")
							case <-check.C:
							}
						}
					}
					n, err := io.Copy(io.Discard, input.Body)
					if n != cfg.PartSize || err != nil {
						return nil, errors.New("incorrect part length")
					}
					sent.Add(n)
					return &awss3.UploadPartOutput{ETag: aws.String("part-etag")}, nil
				},
				complete: func(_ context.Context, input *awss3.CompleteMultipartUploadInput) (*awss3.CompleteMultipartUploadOutput, error) {
					if sent.Load() != test.size || int64(len(input.MultipartUpload.Parts)) != test.size/cfg.PartSize || aws.ToString(input.IfNoneMatch) != "*" {
						t.Fatalf("unexpected completion after %d transferred bytes", sent.Load())
					}
					return &awss3.CompleteMultipartUploadOutput{}, nil
				},
			}
			a := newStageTest(t, cfg, fake)
			result, err := a.Stage(t.Context(), storage.BlobKey{ProjectID: "project-a", ID: uuid.NewString()}, source, test.size)
			if err != nil || result == nil || result.Size() != test.size {
				t.Fatalf("stage = %v, %v; want %d bytes", result, err, test.size)
			}
			if largestBacklog < 2*cfg.PartSize || largestBacklog > 3*cfg.PartSize+1 {
				t.Fatalf("untransferred read-ahead = %d bytes with a %d-byte part size", largestBacklog, cfg.PartSize)
			}
			hasher := sha256.New()
			if _, err := io.Copy(hasher, &generatedStageSource{remaining: test.size}); err != nil {
				t.Fatal(err)
			}
			digest := result.Digest()
			if !bytes.Equal(digest[:], hasher.Sum(nil)) {
				t.Fatal("multipart upload digest differs from the source")
			}
		})
	}
}

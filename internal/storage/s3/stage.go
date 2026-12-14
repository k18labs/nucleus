package s3

import (
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"net/http"
	"os"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"

	"github.com/k18labs/nucleus/internal/storage"
)

const stageTokenMetadata = "nucleus-stage-token"

var (
	errStageUpload  = errors.New("S3 staging upload failed")
	errStageAbort   = errors.New("S3 staging multipart abort failed")
	errStageCleanup = errors.New("S3 staging object cleanup failed")
)

type stageToken struct {
	mu        sync.Mutex
	adapter   *Adapter
	blob      storage.BlobKey
	objectKey string
	attempt   string
	size      int64
	digest    [sha256.Size]byte
	commitID  string
	commitRun bool
	discarded bool
}

func (t *stageToken) Size() int64               { return t.size }
func (t *stageToken) Digest() [sha256.Size]byte { return t.digest }

// Stage measures the upload while writing to a private project-scoped staging
// object. Each attempt has a unique key so cleanup cannot target a retry.
func (a *Adapter) Stage(ctx context.Context, key storage.BlobKey, src io.Reader, maxBytes int64) (storage.StagedBlob, error) {
	if !key.Valid() || src == nil || maxBytes < 0 || ctx == nil {
		return nil, storage.ErrInvalid
	}
	if a.shutdown.Err() != nil {
		return nil, os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, release := requestContext(ctx, a.shutdown)
	defer release()

	attempt := uuid.NewString()
	token := &stageToken{
		adapter:   a,
		blob:      key,
		attempt:   attempt,
		objectKey: a.cfg.Prefix + "/projects/" + key.ProjectID + "/staging/" + key.ID + "/" + attempt,
	}
	source := &stageReader{ctx: ctx, source: src, digest: sha256.New(), limit: min(maxBytes, a.cfg.MaxObjectBytes)}
	client := &stagingTransfer{S3API: a.client}
	uploader := transfermanager.New(client, func(options *transfermanager.Options) {
		options.PartSizeBytes = a.cfg.PartSize
		options.MultipartUploadThreshold = a.cfg.PartSize + 1
		options.Concurrency = a.cfg.Concurrency
		options.FailTimeout = a.cfg.RequestTimeout
	})
	_, uploadErr := uploader.UploadObject(ctx, &transfermanager.UploadObjectInput{
		Bucket:      aws.String(a.cfg.Bucket),
		Key:         aws.String(token.objectKey),
		Body:        source,
		IfNoneMatch: aws.String("*"),
		Metadata:    map[string]string{stageTokenMetadata: token.attempt},
	})

	err := stageUploadError(ctx, source, uploadErr)
	if err == nil {
		token.size = source.size
		source.digest.Sum(token.digest[:0])
		return token, nil
	}
	if client.abortFailed {
		err = errors.Join(err, errStageAbort)
	}
	if client.publishAttempted && !stageWriteConflict(uploadErr) {
		err = errors.Join(err, a.cleanupStagedObject(ctx, token))
	}
	return nil, err
}

func (a *Adapter) cleanupStagedObject(ctx context.Context, token *stageToken) error {
	// A provider may publish an object and lose the reply. Confirm who
	// published this key before deletion, even after caller cancellation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cfg.RequestTimeout)
	defer cancel()
	bucket, key := aws.String(a.cfg.Bucket), aws.String(token.objectKey)
	head, err := a.client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: bucket, Key: key})
	if status := stageHTTPStatus(err); status == http.StatusNotFound {
		return nil
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "NoSuchKey") {
		return nil
	}
	if err != nil || head == nil || head.Metadata[stageTokenMetadata] != token.attempt {
		return errStageCleanup
	}
	if _, err := a.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: bucket, Key: key}); err != nil {
		return errStageCleanup
	}
	return nil
}

func stageUploadError(ctx context.Context, source *stageReader, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if source.err != nil {
		return source.err
	}
	return safeStageError(err)
}

func stageHTTPStatus(err error) int {
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) {
		return response.HTTPStatusCode()
	}
	return 0
}

func stageWriteConflict(err error) bool {
	if errors.Is(err, storage.ErrConflict) {
		return true
	}
	if status := stageHTTPStatus(err); status == http.StatusConflict || status == http.StatusPreconditionFailed {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && (apiErr.ErrorCode() == "PreconditionFailed" || apiErr.ErrorCode() == "ConditionalRequestConflict")
}

func safeStageError(err error) error {
	switch {
	case err == nil:
		return nil
	case stageWriteConflict(err):
		return storage.ErrConflict
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, os.ErrClosed):
		return os.ErrClosed
	default:
		return errStageUpload
	}
}

// The SDK aborts multipart uploads with its own bounded context. Track calls
// that could have published a complete object and report a failed abort.
type stagingTransfer struct {
	S3API
	publishAttempted bool
	abortFailed      bool
}

func (c *stagingTransfer) PutObject(ctx context.Context, in *awss3.PutObjectInput, opts ...func(*awss3.Options)) (*awss3.PutObjectOutput, error) {
	c.publishAttempted = true
	return c.S3API.PutObject(ctx, in, append(opts, stageSingleAttempt)...)
}

func (c *stagingTransfer) CreateMultipartUpload(ctx context.Context, in *awss3.CreateMultipartUploadInput, opts ...func(*awss3.Options)) (*awss3.CreateMultipartUploadOutput, error) {
	out, err := c.S3API.CreateMultipartUpload(ctx, in, append(opts, stageSingleAttempt)...)
	if err == nil && (out == nil || aws.ToString(out.UploadId) == "") {
		// The transfer manager assumes a successful initiation has an ID.
		return nil, errStageUpload
	}
	return out, err
}

func (c *stagingTransfer) CompleteMultipartUpload(ctx context.Context, in *awss3.CompleteMultipartUploadInput, opts ...func(*awss3.Options)) (*awss3.CompleteMultipartUploadOutput, error) {
	c.publishAttempted = true
	out, err := c.S3API.CompleteMultipartUpload(ctx, in, append(opts, stageSingleAttempt)...)
	// The pinned transfer manager logs completion errors with the standard
	// logger. Strip provider response text before handing it an error.
	return out, safeStageError(err)
}

func (c *stagingTransfer) AbortMultipartUpload(ctx context.Context, in *awss3.AbortMultipartUploadInput, opts ...func(*awss3.Options)) (*awss3.AbortMultipartUploadOutput, error) {
	out, err := c.S3API.AbortMultipartUpload(ctx, in, opts...)
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchUpload" {
		return out, nil
	}
	if err != nil {
		c.abortFailed = true
		return nil, errStageAbort
	}
	return out, nil
}

func stageSingleAttempt(options *awss3.Options) {
	// A retried conditional write can collide with its own lost success.
	// Retrying multipart initiation can leave a second untracked upload ID.
	options.Retryer = aws.NopRetryer{}
}

// stageReader probes at most one byte past the limit. Its hash sees only the
// original source reads, even when the SDK retries a buffered part.
type stageReader struct {
	ctx        context.Context
	source     io.Reader
	digest     hash.Hash
	limit      int64
	size       int64
	emptyReads int
	eof        bool
	err        error
}

func (r *stageReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.err != nil {
		return 0, r.err
	}
	if r.eof {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}

	remaining := r.limit - r.size
	if remaining < int64(len(p)) {
		p = p[:remaining+1]
	}
	n, err := r.source.Read(p)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	switch {
	case n < 0 || n > len(p):
		r.err = errors.New("upload reader returned an invalid byte count")
	case int64(n) > remaining:
		r.err = storage.ErrObjectTooLarge
	case err != nil && err != io.EOF:
		r.err = err
	}
	if r.err != nil {
		return 0, r.err
	}
	if n > 0 {
		r.size += int64(n)
		r.digest.Write(p[:n])
		r.emptyReads = 0
	} else if err == nil {
		r.emptyReads++
		if r.emptyReads == 100 {
			r.err = io.ErrNoProgress
			return 0, r.err
		}
	}
	r.eof = err == io.EOF
	return n, err
}

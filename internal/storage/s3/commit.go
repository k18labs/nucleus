package s3

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/storage"
)

const commitTokenMetadata = "nucleus-commit-token"

var errS3Commit = errors.New("S3 object publication failed")

// Commit publishes a staged object to its immutable, project-scoped key. A
// stage token may authorize at most one publication attempt.
func (a *Adapter) Commit(ctx context.Context, staged storage.StagedBlob, key storage.BlobKey) error {
	token, ok := staged.(*stageToken)
	if !ok || token == nil || !key.Valid() || token.adapter != a || key.ProjectID != token.blob.ProjectID || ctx == nil {
		return &storage.CommitError{Err: storage.ErrInvalid}
	}
	token.mu.Lock()
	defer token.mu.Unlock()
	if token.commitRun || token.discarded {
		return &storage.CommitError{Err: storage.ErrInvalid}
	}
	if a.shutdown.Err() != nil {
		return &storage.CommitError{Err: os.ErrClosed}
	}
	if err := ctx.Err(); err != nil {
		return &storage.CommitError{Err: err}
	}
	token.commitRun = true
	token.commitID = uuid.NewString()
	destination := a.objectKey(key)
	copyInput := &awss3.CopyObjectInput{
		Bucket:            aws.String(a.cfg.Bucket),
		Key:               aws.String(destination),
		CopySource:        aws.String(a.cfg.Bucket + "/" + token.objectKey),
		IfNoneMatch:       aws.String("*"),
		MetadataDirective: types.MetadataDirectiveReplace,
		Metadata: map[string]string{
			stageTokenMetadata:  token.attempt,
			commitTokenMetadata: token.commitID,
		},
	}
	output, copyErr := a.client.CopyObject(ctx, copyInput, stageSingleAttempt)
	if copyErr == nil && output != nil && output.CopyObjectResult != nil && aws.ToString(output.CopyObjectResult.ETag) != "" {
		if err := a.discardTokenLocked(ctx, token); err != nil {
			return &storage.CommitError{Published: true, Err: safeCommitError(err)}
		}
		return nil
	}
	if copyErr == nil {
		copyErr = errS3Commit
	}
	if stageWriteConflict(copyErr) {
		return &storage.CommitError{Err: storage.ErrConflict}
	}
	published := a.ownsCommittedObject(ctx, destination, token.attempt, token.commitID)
	return &storage.CommitError{Published: published, Err: safeCommitError(copyErr)}
}

func (a *Adapter) objectKey(key storage.BlobKey) string {
	return a.cfg.Prefix + "/projects/" + key.ProjectID + "/objects/" + key.ID
}

func (a *Adapter) ownsCommittedObject(ctx context.Context, objectKey, stageID, commitID string) bool {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cfg.RequestTimeout)
	defer cancel()
	cleanupCtx, release := requestContext(cleanupCtx, a.shutdown)
	defer release()
	output, err := a.client.HeadObject(cleanupCtx, &awss3.HeadObjectInput{
		Bucket: aws.String(a.cfg.Bucket), Key: aws.String(objectKey),
	})
	if err != nil || output == nil {
		return false
	}
	return output.Metadata[stageTokenMetadata] == stageID && output.Metadata[commitTokenMetadata] == commitID
}

func safeCommitError(err error) error {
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
		return errS3Commit
	}
}

// Discard deletes only the token-scoped staging key issued by this adapter.
// It is idempotent and may run after either successful or failed Commit.
func (a *Adapter) Discard(ctx context.Context, staged storage.StagedBlob) error {
	token, ok := staged.(*stageToken)
	if !ok || token == nil || token.adapter != a || ctx == nil {
		return storage.ErrInvalid
	}
	token.mu.Lock()
	defer token.mu.Unlock()
	if token.discarded {
		return nil
	}
	return a.discardTokenLocked(ctx, token)
}

// discardTokenLocked is called only while holding token.mu, so Commit cannot
// race publication against stage removal.
func (a *Adapter) discardTokenLocked(ctx context.Context, token *stageToken) error {
	if a.shutdown.Err() != nil {
		return os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := a.client.DeleteObject(ctx, &awss3.DeleteObjectInput{
		Bucket: aws.String(a.cfg.Bucket), Key: aws.String(token.objectKey),
	})
	if isNotFound(err) {
		token.discarded = true
		return nil
	}
	if err != nil {
		return errStageDiscard
	}
	token.discarded = true
	return nil
}

var errStageDiscard = errors.New("S3 staged object discard failed")

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if stageHTTPStatus(err) == http.StatusNotFound {
		return true
	}
	var apiErr interface{ ErrorCode() string }
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "NoSuchKey" || apiErr.ErrorCode() == "NotFound"
	}
	return false
}

package s3

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/k18labs/nucleus/internal/storage"
)

var errS3Remove = errors.New("S3 object removal failed")

// Open returns the committed bytes for an already authorized project-scoped key.
func (a *Adapter) Open(ctx context.Context, key storage.BlobKey) (io.ReadCloser, error) {
	if !key.Valid() || ctx == nil {
		return nil, storage.ErrInvalid
	}
	if a.shutdown.Err() != nil {
		return nil, os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output, err := a.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(a.cfg.Bucket),
		Key:    aws.String(a.objectKey(key)),
	})
	if isNotFound(err) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, safeBlobReadError(err)
	}
	if output == nil || output.Body == nil {
		return nil, storage.ErrUnavailable
	}
	return output.Body, nil
}

func safeBlobReadError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, os.ErrClosed):
		return os.ErrClosed
	default:
		return storage.ErrUnavailable
	}
}

// Remove idempotently removes committed bytes within the configured project prefix.
func (a *Adapter) Remove(ctx context.Context, key storage.BlobKey) error {
	if !key.Valid() || ctx == nil {
		return storage.ErrInvalid
	}
	if a.shutdown.Err() != nil {
		return os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := a.client.DeleteObject(ctx, &awss3.DeleteObjectInput{
		Bucket: aws.String(a.cfg.Bucket),
		Key:    aws.String(a.objectKey(key)),
	})
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return errS3Remove
	}
	return nil
}

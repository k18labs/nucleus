package s3

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/storage"
)

const (
	reconcilePageSize       = 1000
	reconcileClockAllowance = 5 * time.Minute
)

var errS3Reconcile = errors.New("S3 staging reconciliation failed")

// Reconcile removes old staging objects and multipart uploads that are absent
// from a complete live-upload snapshot for this installation prefix. Recent
// entries are retained for the full reservation lifetime plus request and
// clock-skew allowances, which protects stages created after a snapshot.
func (a *Adapter) Reconcile(ctx context.Context, live map[storage.UploadKey]struct{}) (report storage.RecoveryReport, err error) {
	cutoff := a.now().Add(-a.cfg.UploadReservationTTL - a.cfg.RequestTimeout - reconcileClockAllowance)
	return a.reconcile(ctx, live, cutoff)
}

// ReconcileQuiescent removes every dated staging object and multipart upload
// absent from the empty live set. Call only under exclusive database lifecycle
// ownership after startup has released all interrupted reservations.
func (a *Adapter) ReconcileQuiescent(ctx context.Context) (storage.RecoveryReport, error) {
	return a.reconcile(ctx, nil, time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC))
}

func (a *Adapter) reconcile(ctx context.Context, live map[storage.UploadKey]struct{}, cutoff time.Time) (report storage.RecoveryReport, err error) {
	if ctx == nil {
		return report, storage.ErrInvalid
	}
	for upload := range live {
		if !validProjectID(upload.ProjectID) || !canonicalUUID(upload.ID) {
			return report, storage.ErrInvalid
		}
	}
	if a.shutdown.Err() != nil {
		return report, os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	ctx, release := requestContext(ctx, a.shutdown)
	defer release()
	if err := a.reconcileStagedObjects(ctx, live, cutoff, &report); err != nil {
		return report, safeReconcileError(err)
	}
	if err := a.reconcileMultipartUploads(ctx, live, cutoff, &report); err != nil {
		return report, safeReconcileError(err)
	}
	return report, nil
}

func (a *Adapter) reconcileStagedObjects(ctx context.Context, live map[storage.UploadKey]struct{}, cutoff time.Time, report *storage.RecoveryReport) error {
	projectsPrefix := a.cfg.Prefix + "/projects/"
	continuation := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		input := &awss3.ListObjectsV2Input{
			Bucket: aws.String(a.cfg.Bucket), Prefix: aws.String(projectsPrefix),
			Delimiter: aws.String("/"), MaxKeys: aws.Int32(reconcilePageSize),
		}
		if continuation != "" {
			input.ContinuationToken = aws.String(continuation)
		}
		page, err := a.client.ListObjectsV2(ctx, input)
		if err != nil {
			return err
		}
		if page == nil {
			return errS3Reconcile
		}
		for _, common := range page.CommonPrefixes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if common.Prefix == nil {
				continue
			}
			project, ok := parseProjectPrefix(projectsPrefix, *common.Prefix)
			if !ok {
				continue
			}
			if err := a.reconcileProjectStages(ctx, project, live, cutoff, report); err != nil {
				return err
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		next := aws.ToString(page.NextContinuationToken)
		if next == "" || next == continuation {
			return errS3Reconcile
		}
		continuation = next
	}
}

func (a *Adapter) reconcileProjectStages(ctx context.Context, project string, live map[storage.UploadKey]struct{}, cutoff time.Time, report *storage.RecoveryReport) error {
	projectPrefix := a.cfg.Prefix + "/projects/" + project + "/staging/"
	continuation := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		input := &awss3.ListObjectsV2Input{
			Bucket: aws.String(a.cfg.Bucket), Prefix: aws.String(projectPrefix),
			MaxKeys: aws.Int32(reconcilePageSize),
		}
		if continuation != "" {
			input.ContinuationToken = aws.String(continuation)
		}
		page, err := a.client.ListObjectsV2(ctx, input)
		if err != nil {
			return err
		}
		if page == nil {
			return errS3Reconcile
		}
		for _, object := range page.Contents {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := aws.ToString(object.Key)
			uploadID, ok := parseStageObjectKey(projectPrefix, key)
			if !ok {
				continue
			}
			if _, active := live[storage.UploadKey{ProjectID: project, ID: uploadID}]; active || object.LastModified == nil || !object.LastModified.Before(cutoff) {
				report.Preserved++
				continue
			}
			_, err := a.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(a.cfg.Bucket), Key: object.Key})
			if isNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			report.Removed++
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		next := aws.ToString(page.NextContinuationToken)
		if next == "" || next == continuation {
			return errS3Reconcile
		}
		continuation = next
	}
}

func (a *Adapter) reconcileMultipartUploads(ctx context.Context, live map[storage.UploadKey]struct{}, cutoff time.Time, report *storage.RecoveryReport) error {
	prefix := a.cfg.Prefix + "/projects/"
	keyMarker, uploadMarker := "", ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		input := &awss3.ListMultipartUploadsInput{
			Bucket: aws.String(a.cfg.Bucket), Prefix: aws.String(prefix), MaxUploads: aws.Int32(reconcilePageSize),
		}
		if keyMarker != "" {
			input.KeyMarker = aws.String(keyMarker)
		}
		if uploadMarker != "" {
			input.UploadIdMarker = aws.String(uploadMarker)
		}
		page, err := a.client.ListMultipartUploads(ctx, input)
		if err != nil {
			return err
		}
		if page == nil {
			return errS3Reconcile
		}
		for _, upload := range page.Uploads {
			if err := ctx.Err(); err != nil {
				return err
			}
			project, uploadID, ok := parseStageUploadKey(prefix, aws.ToString(upload.Key))
			if !ok {
				continue
			}
			if _, active := live[storage.UploadKey{ProjectID: project, ID: uploadID}]; active || upload.Initiated == nil || !upload.Initiated.Before(cutoff) {
				report.Preserved++
				continue
			}
			if upload.UploadId == nil || aws.ToString(upload.UploadId) == "" {
				return errS3Reconcile
			}
			_, err := a.client.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{
				Bucket: aws.String(a.cfg.Bucket), Key: upload.Key, UploadId: upload.UploadId,
			})
			if isNotFound(err) || isNoSuchUpload(err) {
				continue
			}
			if err != nil {
				return err
			}
			report.Removed++
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		nextKey, nextUpload := aws.ToString(page.NextKeyMarker), aws.ToString(page.NextUploadIdMarker)
		if (nextKey == "" && nextUpload == "") || (nextKey == keyMarker && nextUpload == uploadMarker) {
			return errS3Reconcile
		}
		keyMarker, uploadMarker = nextKey, nextUpload
	}
}

func parseProjectPrefix(base, prefix string) (string, bool) {
	if !strings.HasPrefix(prefix, base) || !strings.HasSuffix(prefix, "/") {
		return "", false
	}
	project := strings.TrimSuffix(strings.TrimPrefix(prefix, base), "/")
	if !validProjectID(project) {
		return "", false
	}
	return project, true
}

func parseStageObjectKey(projectPrefix, key string) (string, bool) {
	if !strings.HasPrefix(key, projectPrefix) {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(key, projectPrefix), "/")
	if len(parts) != 2 || !canonicalUUID(parts[0]) || !canonicalUUID(parts[1]) {
		return "", false
	}
	return parts[0], true
}

func parseStageUploadKey(projectsPrefix, key string) (string, string, bool) {
	if !strings.HasPrefix(key, projectsPrefix) {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(key, projectsPrefix), "/")
	if len(parts) != 4 || !validProjectID(parts[0]) || parts[1] != "staging" || !canonicalUUID(parts[2]) || !canonicalUUID(parts[3]) {
		return "", "", false
	}
	return parts[0], parts[2], true
}

func validProjectID(project string) bool {
	if len(project) < 1 || len(project) > 64 {
		return false
	}
	for _, c := range project {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func canonicalUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func safeReconcileError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, os.ErrClosed):
		return os.ErrClosed
	default:
		return errS3Reconcile
	}
}

func isNoSuchUpload(err error) bool {
	var apiErr interface{ ErrorCode() string }
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchUpload"
}

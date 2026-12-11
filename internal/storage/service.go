package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/policy"
)

type AuditWriter interface {
	AppendProject(context.Context, identity.ProjectScope, audit.Metadata) (audit.Event, error)
}

type streamKey struct{ project, bucket, upload string }

type Service struct {
	repo     Repository
	blobs    BlobStore
	policies policy.Repository
	audit    AuditWriter
	limits   Limits
	origin   string
	key      [32]byte
	now      func() time.Time

	// Counts active streams even when a reservation expires during a blocked read.
	mu      sync.Mutex
	live    map[streamKey]struct{}
	streams map[string]int
}

func NewService(repo Repository, blobs BlobStore, policies policy.Repository, auditWriter AuditWriter, limits Limits, publicURL string) (*Service, error) {
	if repo == nil || blobs == nil || policies == nil || auditWriter == nil || limits.MaxObjectBytes <= 0 || limits.BucketQuotaBytes <= 0 || limits.ProjectQuotaBytes <= 0 || limits.ReservationTTL <= 0 || limits.MaxConcurrentUploads <= 0 {
		return nil, ErrInvalid
	}
	origin, err := (config.ServerConfig{PublicURL: publicURL}).PublicOrigin()
	if err != nil {
		return nil, err
	}
	s := &Service{repo: repo, blobs: blobs, policies: policies, audit: auditWriter, limits: limits, origin: origin, now: time.Now, live: make(map[streamKey]struct{}), streams: make(map[string]int)}
	if _, err := rand.Read(s.key[:]); err != nil {
		return nil, err
	}
	return s, nil
}

// MaximumObjectBytes returns the configured hard ceiling for one upload.
func (s *Service) MaximumObjectBytes() int64 { return s.limits.MaxObjectBytes }

func metadata(ctx context.Context, action, kind string) (audit.Metadata, error) {
	id, err := audit.RequestID(ctx)
	return audit.Metadata{Action: action, TargetType: kind, Outcome: "success", RequestID: id}, err
}

func (s *Service) rules(ctx context.Context, scope identity.ProjectScope, kind, action, bucket string) ([]policy.Rule, error) {
	if !scope.Valid() || !scope.HasPermission(action) {
		return nil, ErrDenied
	}
	rules, err := s.policies.ListRules(ctx, scope, kind, action, bucket)
	if errors.Is(err, policy.ErrInvalidRules) {
		return nil, ErrDenied
	}
	return rules, err
}

func decision(scope identity.ProjectScope, kind, action, target string, rules []policy.Rule) (bool, error) {
	ok, err := policy.Authorize(policy.Request{Scope: scope, ResourceType: kind, Action: action, ResourceID: target, Wildcard: target == ""}, rules)
	if err != nil {
		return false, ErrDenied
	}
	return ok, nil
}

func (s *Service) authorize(ctx context.Context, scope identity.ProjectScope, kind, action, bucket string) error {
	if kind == "object" && bucket == "" {
		return ErrInvalid
	}
	rules, err := s.rules(ctx, scope, kind, action, bucket)
	if err != nil {
		return err
	}
	ok, err := decision(scope, kind, action, bucket, rules)
	if err != nil || !ok {
		return ErrDenied
	}
	return nil
}

func (s *Service) CreateBucket(ctx context.Context, scope identity.ProjectScope, name string) (Bucket, error) {
	if err := s.authorize(ctx, scope, "bucket", "bucket.create", ""); err != nil {
		return Bucket{}, err
	}
	m, err := metadata(ctx, "bucket.create", "bucket")
	if err != nil {
		return Bucket{}, err
	}
	return s.repo.CreateBucket(ctx, scope, name, s.now(), m)
}

func (s *Service) ListBucketsPage(ctx context.Context, scope identity.ProjectScope, after string, limit int) ([]Bucket, string, bool, error) {
	rules, err := s.rules(ctx, scope, "bucket", "bucket.read", "")
	if err != nil {
		return nil, "", false, err
	}
	if err := checkListLimit(limit); err != nil {
		return nil, "", false, err
	}
	wildcard, err := decision(scope, "bucket", "bucket.read", "", rules)
	if err != nil {
		return nil, "", false, err
	}
	seen := make(map[string]bool)
	var exceptions []string
	for _, rule := range rules {
		id := rule.ResourceID
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ok, err := decision(scope, "bucket", "bucket.read", id, rules)
		if err != nil {
			return nil, "", false, err
		}
		if ok != wildcard {
			exceptions = append(exceptions, id)
		}
	}
	items, err := s.repo.ListVisibleBuckets(ctx, scope, after, limit+1, exceptions, wildcard)
	if err != nil {
		return nil, "", false, err
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	if len(items) > 0 {
		after = items[len(items)-1].ID
	}
	return items, after, more, nil
}

func (s *Service) CreateUpload(ctx context.Context, scope identity.ProjectScope, bucket string, size int64) (Upload, error) {
	if err := s.authorize(ctx, scope, "object", "object.create", bucket); err != nil {
		return Upload{}, err
	}
	m, err := metadata(ctx, "upload.reserve", "upload")
	if err != nil {
		return Upload{}, err
	}
	return s.repo.ReserveUpload(ctx, scope, bucket, size, m)
}

func (s *Service) startStream(key streamKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.live[key]; ok {
		return ErrConflict
	}
	if s.streams[key.project] >= s.limits.MaxConcurrentUploads {
		return ErrConcurrentUploads
	}
	s.live[key] = struct{}{}
	s.streams[key.project]++
	return nil
}

func (s *Service) endStream(key streamKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, key)
	s.streams[key.project]--
	if s.streams[key.project] == 0 {
		delete(s.streams, key.project)
	}
}

func (s *Service) CompleteUpload(ctx context.Context, scope identity.ProjectScope, bucket, id, key string, digest *[32]byte, src io.Reader) (_ Object, err error) {
	if err := s.authorize(ctx, scope, "object", "object.create", bucket); err != nil {
		return Object{}, err
	}
	// Claim the scoped stream before reading reservation state. A competing
	// completion must not reuse a reserved snapshot after the winner finishes.
	keyID := streamKey{scope.ProjectID(), bucket, id}
	blob := BlobKey{ProjectID: scope.ProjectID(), ID: id}
	if err := s.startStream(keyID); err != nil {
		return Object{}, err
	}
	defer s.endStream(keyID)
	u, err := s.repo.GetUpload(ctx, scope, bucket, id, s.now())
	if err != nil {
		return Object{}, err
	}
	switch u.State {
	case UploadExpired:
		return Object{}, ErrUploadExpired
	case UploadReserved:
	default:
		return Object{}, ErrConflict
	}
	var discardStage StagedBlob
	m, err := metadata(ctx, "object.create", "object")
	if err != nil {
		return Object{}, err
	}
	removePublished := false
	releaseReservation := true
	defer func() {
		if err == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if discardStage != nil {
			err = errors.Join(err, s.blobs.Discard(cleanup, discardStage))
		}
		if removePublished {
			if removeErr := s.blobs.Remove(cleanup, blob); removeErr != nil {
				err = errors.Join(err, removeErr)
				return
			}
		}
		if !releaseReservation {
			return
		}
		release := m
		release.Action = "upload.release"
		release.TargetType = "upload"
		_, releaseErr := s.repo.ReleaseUpload(cleanup, scope, bucket, id, s.now(), release)
		err = errors.Join(err, releaseErr)
	}()
	if src == nil || !validText(key, 1024) {
		return Object{}, ErrInvalid
	}
	streamCtx, cancel := context.WithDeadline(ctx, u.ExpiresAt)
	defer cancel()
	staged, err := s.blobs.Stage(streamCtx, blob, src, min(u.ExpectedSize, s.limits.MaxObjectBytes))
	if err != nil {
		return Object{}, err
	}
	discardStage = staged
	if staged.Size() != u.ExpectedSize {
		return Object{}, ErrSizeMismatch
	}
	if digest != nil && staged.Digest() != *digest {
		return Object{}, ErrDigestMismatch
	}
	// Sample the version before authorizing again. A concurrent policy writer
	// after this check will make the metadata transaction fail its version test.
	b, err := s.repo.GetBucket(streamCtx, scope, bucket)
	if err != nil {
		return Object{}, err
	}
	if err = s.authorize(streamCtx, scope, "object", "object.create", bucket); err != nil {
		return Object{}, err
	}
	if err = s.blobs.Commit(streamCtx, staged, blob); err != nil {
		var failure *CommitError
		removePublished = !errors.Is(err, ErrConflict) && errors.As(err, &failure) && failure.Published
		return Object{}, err
	}
	discardStage = nil
	o, err := s.repo.CompleteUpload(streamCtx, scope, bucket, id, ObjectCompletion{PolicyVersion: b.PolicyVersion, ObjectKey: key, BlobID: id, Size: staged.Size(), Digest: staged.Digest(), ContentType: "application/octet-stream"}, m)
	if err == nil {
		return o, nil
	}
	// A lost acknowledgement can follow a durable metadata and audit commit.
	// Only compensate after reading the persisted result on a fresh context.
	releaseReservation = false
	resolve, cancelResolve := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelResolve()
	state, stateErr := s.repo.GetUpload(resolve, scope, bucket, id, s.now())
	if stateErr != nil {
		return Object{}, errors.Join(err, stateErr)
	}
	switch state.State {
	case UploadCompleted:
		committed, lookupErr := s.repo.GetObjectByBlobID(resolve, scope, bucket, id)
		if lookupErr != nil {
			return Object{}, errors.Join(err, lookupErr)
		}
		return committed, nil
	case UploadReserved, UploadExpired, UploadReleased:
		removePublished = true
		releaseReservation = true
	}
	return Object{}, err
}

func (s *Service) ListObjectsPage(ctx context.Context, scope identity.ProjectScope, bucket, after string, limit int) ([]Object, string, bool, error) {
	if err := s.authorize(ctx, scope, "object", "object.read", bucket); err != nil {
		return nil, "", false, err
	}
	if err := checkListLimit(limit); err != nil {
		return nil, "", false, err
	}
	items, err := s.repo.ListObjects(ctx, scope, bucket, after, limit)
	if err != nil {
		return nil, "", false, err
	}
	if len(items) > 0 {
		after = items[len(items)-1].ID
	}
	if len(items) < limit {
		return items, after, false, nil
	}
	next, err := s.repo.ListObjects(ctx, scope, bucket, after, 1)
	if err != nil {
		return nil, "", false, err
	}
	return items, after, len(next) > 0, nil
}

func (s *Service) object(ctx context.Context, scope identity.ProjectScope, action, bucket, id string) (Object, error) {
	if err := s.authorize(ctx, scope, "object", action, bucket); err != nil {
		return Object{}, err
	}
	o, err := s.repo.GetObject(ctx, scope, bucket, id)
	if err != nil {
		return Object{}, err
	}
	if o.Status != ObjectReady {
		return Object{}, ErrNotFound
	}
	return o, nil
}

func (s *Service) GetObject(ctx context.Context, scope identity.ProjectScope, bucket, id string) (Object, io.ReadCloser, error) {
	o, err := s.object(ctx, scope, "object.read", bucket, id)
	if err != nil {
		return Object{}, nil, err
	}
	body, err := s.blobs.Open(ctx, BlobKey{ProjectID: scope.ProjectID(), ID: o.BlobID})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			err = ErrUnavailable
		}
		return Object{}, nil, err
	}
	if err = s.auditRead(ctx, scope, o.ID, "object.read"); err != nil {
		return Object{}, nil, errors.Join(err, body.Close())
	}
	return o, body, nil
}

func (s *Service) auditRead(ctx context.Context, scope identity.ProjectScope, id, action string) error {
	m, err := metadata(ctx, action, "object")
	if err != nil {
		return err
	}
	m.TargetID = id
	_, err = s.audit.AppendProject(ctx, scope, m)
	return err
}

func (s *Service) DeleteObject(ctx context.Context, scope identity.ProjectScope, bucket, id string) error {
	if _, err := s.object(ctx, scope, "object.delete", bucket, id); err != nil {
		return err
	}
	m, err := metadata(ctx, "object.delete", "object")
	if err != nil {
		return err
	}
	deleted, err := s.repo.DeleteObject(ctx, scope, bucket, id, m)
	if err != nil {
		return err
	}
	if err := s.blobs.Remove(ctx, BlobKey{ProjectID: scope.ProjectID(), ID: deleted.BlobID}); err != nil {
		return fmt.Errorf("remove deleted object bytes: %w", err)
	}
	if err := s.repo.CompleteDeleteRecovery(ctx, scope, deleted.BlobID); err != nil {
		return fmt.Errorf("complete deleted object recovery: %w", err)
	}
	return nil
}

package grpc

import (
	"context"
	"io"
	"net/url"
	"time"

	"github.com/google/uuid"
	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/storage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func bucketProto(b storage.Bucket) *v1.Bucket {
	return &v1.Bucket{Id: b.ID, ProjectId: b.ProjectID, Name: b.Name, QuotaBytes: b.QuotaBytes, PolicyVersion: b.PolicyVersion, CreatedAt: timestamppb.New(b.CreatedAt)}
}

func objectProto(o storage.Object) *v1.Object {
	return &v1.Object{Id: o.ID, ProjectId: o.ProjectID, BucketId: o.BucketID, ObjectKey: o.ObjectKey, Size: o.Size, Sha256: o.Digest[:], ContentType: "application/octet-stream", CreatedAt: timestamppb.New(o.CreatedAt)}
}

func (s *service) ListBuckets(ctx context.Context, r *v1.ListBucketsRequest) (*v1.ListBucketsResponse, error) {
	call := state(ctx)
	path := "/v1/projects/" + url.PathEscape(call.scope.ProjectID()) + "/buckets"
	p, err := s.cursors.Page(call.scope, path, r.Limit, r.Cursor, nil)
	if err != nil {
		return nil, err
	}
	items, after, more, err := s.files.ListBucketsPage(ctx, call.scope, p.ID, p.Query.Limit)
	if err != nil {
		return nil, err
	}
	next, err := s.cursors.Next(p, time.Now().UTC(), after, more)
	if err != nil {
		return nil, err
	}
	out := &v1.ListBucketsResponse{NextCursor: next}
	for _, b := range items {
		out.Items = append(out.Items, bucketProto(b))
	}
	return out, nil
}

func (s *service) CreateBucket(ctx context.Context, r *v1.CreateBucketRequest) (*v1.Bucket, error) {
	b, err := s.files.CreateBucket(ctx, state(ctx).scope, r.Name)
	if err != nil {
		return nil, err
	}
	return bucketProto(b), nil
}

func (s *service) CreateUpload(ctx context.Context, r *v1.CreateUploadRequest) (*v1.UploadReservation, error) {
	u, err := s.files.CreateUpload(ctx, state(ctx).scope, r.BucketId, r.ExpectedSize)
	if err != nil {
		return nil, err
	}
	return &v1.UploadReservation{Id: u.ID, BucketId: u.BucketID, ExpectedSize: u.ExpectedSize, ExpiresAt: timestamppb.New(u.ExpiresAt)}, nil
}

func (s *service) ListObjects(ctx context.Context, r *v1.ListObjectsRequest) (*v1.ListObjectsResponse, error) {
	call := state(ctx)
	path := "/v1/projects/" + url.PathEscape(call.scope.ProjectID()) + "/buckets/" + url.PathEscape(r.BucketId) + "/objects"
	p, err := s.cursors.Page(call.scope, path, r.Limit, r.Cursor, nil)
	if err != nil {
		return nil, err
	}
	items, after, more, err := s.files.ListObjectsPage(ctx, call.scope, r.BucketId, p.ID, p.Query.Limit)
	if err != nil {
		return nil, err
	}
	next, err := s.cursors.Next(p, time.Now().UTC(), after, more)
	if err != nil {
		return nil, err
	}
	out := &v1.ListObjectsResponse{NextCursor: next}
	for _, o := range items {
		out.Items = append(out.Items, objectProto(o))
	}
	return out, nil
}

func (s *service) DeleteObject(ctx context.Context, r *v1.DeleteObjectRequest) (*emptypb.Empty, error) {
	if r.BucketId == "" || r.ObjectId == "" {
		return nil, database.ErrInvalid
	}
	if err := s.files.DeleteObject(ctx, state(ctx).scope, r.BucketId, r.ObjectId); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

func (s *service) CreateDownloadURL(ctx context.Context, r *v1.GetObjectRequest) (*v1.DownloadURL, error) {
	if r.BucketId == "" || r.ObjectId == "" {
		return nil, database.ErrInvalid
	}
	u, err := s.files.CreateDownloadURL(ctx, state(ctx).scope, r.BucketId, r.ObjectId)
	if err != nil {
		return nil, err
	}
	return &v1.DownloadURL{Url: u}, nil
}

func bucketPolicyProto(set admin.BucketPolicySet) *v1.BucketPolicySet {
	out := &v1.BucketPolicySet{Version: set.Version}
	for _, rule := range set.Rules {
		out.Rules = append(out.Rules, &v1.BucketPolicyRule{Action: rule.Action, Effect: string(rule.Effect), ExpressionJson: rule.Expression})
	}
	return out
}

func (s *service) ListBucketPolicies(ctx context.Context, r *v1.BucketPolicyRequest) (*v1.BucketPolicySet, error) {
	set, err := s.admin.ListBucketPolicies(ctx, state(ctx).scope, r.BucketId)
	if err != nil {
		return nil, err
	}
	return bucketPolicyProto(set), nil
}

func (s *service) ReplaceBucketPolicies(ctx context.Context, r *v1.ReplaceBucketPoliciesRequest) (*v1.BucketPolicySet, error) {
	if r.ExpectedVersion == nil || r.BucketId == "" {
		return nil, database.ErrInvalid
	}
	rules := make([]admin.BucketPolicyRule, 0, len(r.Rules))
	for _, rule := range r.Rules {
		if rule == nil {
			return nil, database.ErrInvalid
		}
		rules = append(rules, admin.BucketPolicyRule{Action: rule.Action, Effect: policy.Effect(rule.Effect), Expression: rule.ExpressionJson})
	}
	call := state(ctx)
	set, err := s.admin.ReplaceBucketPolicies(ctx, call.principal, call.scope, r.BucketId, *r.ExpectedVersion, rules)
	if err != nil {
		return nil, err
	}
	return bucketPolicyProto(set), nil
}

func (s *service) streamProject(ctx context.Context, project string) (context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, gateway.HandlerTimeout)
	principal, token, err := s.streamPrincipal(ctx)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	scope, err := s.auth.ResolveProjectScope(ctx, principal, project)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return s.streamContext(ctx, cancel, principal, token, scope)
}

func (s *service) streamPrincipal(ctx context.Context) (auth.AuthenticatedPrincipal, string, error) {
	if len(metadata.ValueFromIncomingContext(ctx, "cookie")) != 0 {
		return auth.AuthenticatedPrincipal{}, "", auth.ErrInvalidCredentials
	}
	token, ok := gateway.Authorization(metadata.ValueFromIncomingContext(ctx, "authorization"), "Bearer")
	if !ok {
		return auth.AuthenticatedPrincipal{}, "", auth.ErrInvalidCredentials
	}
	principal, err := s.auth.ValidateAccess(ctx, token)
	if err != nil {
		return auth.AuthenticatedPrincipal{}, "", err
	}
	return principal, token, nil
}

func (s *service) streamContext(ctx context.Context, cancel context.CancelFunc, principal auth.AuthenticatedPrincipal, token string, scope identity.ProjectScope) (context.Context, context.CancelFunc, error) {
	id, err := audit.RequestID(ctx)
	if err != nil {
		id = uuid.NewString()
		if setErr := grpc.SetHeader(ctx, metadata.Pairs("x-request-id", id)); setErr != nil {
			cancel()
			return nil, nil, setErr
		}
	}
	call := state(ctx)
	call.principal, call.scope, call.token = principal, scope, token
	return context.WithValue(audit.WithRequestID(ctx, id), callKey{}, call), cancel, nil
}

func (s *service) CompleteUpload(stream grpc.ClientStreamingServer[v1.CompleteUploadFrame, v1.Object]) error {
	ctx, cancel := context.WithTimeout(stream.Context(), gateway.HandlerTimeout)
	defer cancel()
	principal, token, err := s.streamPrincipal(ctx)
	if err != nil {
		return safeError(err)
	}
	first, err := recvUploadFrame(ctx, stream)
	if err != nil {
		return safeError(err)
	}
	start := first.GetStart()
	if start == nil || start.ProjectId == "" || start.BucketId == "" || start.UploadId == "" {
		return safeError(database.ErrInvalid)
	}
	scope, err := s.auth.ResolveProjectScope(ctx, principal, start.ProjectId)
	if err != nil {
		return safeError(err)
	}
	ctx, cancel, err = s.streamContext(ctx, cancel, principal, token, scope)
	if err != nil {
		return safeError(err)
	}
	digest, err := grpcDigest(start.ExpectedSha256)
	if err != nil {
		return safeError(err)
	}
	reader := &grpcUploadReader{ctx: ctx, stream: stream}
	obj, err := s.files.CompleteUpload(ctx, state(ctx).scope, start.BucketId, start.UploadId, start.ObjectKey, digest, reader)
	if err != nil {
		return safeError(err)
	}
	return safeError(stream.SendAndClose(objectProto(obj)))
}

func grpcDigest(raw []byte) (*[32]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) != 32 {
		return nil, database.ErrInvalid
	}
	var digest [32]byte
	copy(digest[:], raw)
	return &digest, nil
}

type grpcUploadReader struct {
	ctx      context.Context
	stream   grpc.ClientStreamingServer[v1.CompleteUploadFrame, v1.Object]
	data     []byte
	position int
	done     bool
	err      error
}

func (r *grpcUploadReader) Read(dst []byte) (int, error) {
	for r.position == len(r.data) {
		if r.done {
			if r.err != nil {
				return 0, r.err
			}
			return 0, io.EOF
		}
		frame, err := recvUploadFrame(r.ctx, r.stream)
		if err != nil {
			r.done = true
			if err == io.EOF {
				return 0, io.EOF
			}
			r.err = err
			return 0, err
		}
		chunk := frame.GetChunk()
		if chunk == nil || len(chunk.Data) == 0 {
			r.done = true
			r.err = database.ErrInvalid
			return 0, r.err
		}
		r.data, r.position = chunk.Data, 0
	}
	n := copy(dst, r.data[r.position:])
	r.position += n
	return n, nil
}

type uploadFrameResult struct {
	frame *v1.CompleteUploadFrame
	err   error
}

func recvUploadFrame(ctx context.Context, stream grpc.ClientStreamingServer[v1.CompleteUploadFrame, v1.Object]) (*v1.CompleteUploadFrame, error) {
	result := make(chan uploadFrameResult, 1)
	go func() {
		frame, err := stream.Recv()
		result <- uploadFrameResult{frame: frame, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case got := <-result:
		return got.frame, got.err
	}
}

func (s *service) GetObject(r *v1.GetObjectRequest, stream grpc.ServerStreamingServer[v1.GetObjectFrame]) error {
	if r.ProjectId == "" || r.BucketId == "" || r.ObjectId == "" {
		return safeError(database.ErrInvalid)
	}
	ctx, cancel, err := s.streamProject(stream.Context(), r.ProjectId)
	if err != nil {
		return safeError(err)
	}
	defer cancel()
	obj, body, err := s.files.GetObject(ctx, state(ctx).scope, r.BucketId, r.ObjectId)
	if err != nil {
		return safeError(err)
	}
	defer body.Close()
	if err = sendObjectFrame(ctx, stream, &v1.GetObjectFrame{Frame: &v1.GetObjectFrame_Metadata{Metadata: &v1.GetObjectMetadata{Object: objectProto(obj)}}}); err != nil {
		return safeError(err)
	}
	buf := make([]byte, 32*1024)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			if sendErr := sendObjectFrame(ctx, stream, &v1.GetObjectFrame{Frame: &v1.GetObjectFrame_Chunk{Chunk: &v1.GetObjectChunk{Data: append([]byte(nil), buf[:n]...)}}}); sendErr != nil {
				return safeError(sendErr)
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return nil
			}
			return safeError(readErr)
		}
		if err = ctx.Err(); err != nil {
			return safeError(err)
		}
	}
}

func sendObjectFrame(ctx context.Context, stream grpc.ServerStreamingServer[v1.GetObjectFrame], frame *v1.GetObjectFrame) error {
	result := make(chan error, 1)
	go func() { result <- stream.Send(frame) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-result:
		return err
	}
}

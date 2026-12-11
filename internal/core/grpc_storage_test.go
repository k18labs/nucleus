package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

func TestGRPCStorageAuthorizationAndStreamingParity(t *testing.T) {
	f := newRESTFixture(t)
	enableStorageForREST(f)
	f.login()
	conn := grpcClient(t, f)
	client := v1.NewStorageServiceClient(conn)
	adminClient := v1.NewAdminServiceClient(conn)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	project := "alpha"
	if _, err := client.ListBuckets(ctx, &v1.ListBucketsRequest{ProjectId: project}); err == nil {
		t.Fatal("unauthenticated gRPC storage request succeeded")
	} else {
		requireCode(t, err, codes.Unauthenticated)
	}
	unauthorizedUpload, err := client.CompleteUpload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthorizedUpload.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Start{Start: &v1.CompleteUploadStart{ProjectId: project, BucketId: "not-a-real-bucket", UploadId: "not-a-real-upload"}}})
	if _, err = unauthorizedUpload.CloseAndRecv(); err == nil {
		t.Fatal("unauthenticated streaming upload succeeded")
	} else {
		requireCode(t, err, codes.Unauthenticated)
	}
	authorized := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+f.token)
	bucket, err := client.CreateBucket(authorized, &v1.CreateBucketRequest{ProjectId: project, Name: "grpc-files"})
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.ListBuckets(authorized, &v1.ListBucketsRequest{ProjectId: project})
	if err != nil || len(page.Items) != 1 || page.Items[0].Id != bucket.Id {
		t.Fatalf("bucket page: %+v, %v", page, err)
	}
	if _, err := client.ListObjects(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+f.token), &v1.ListObjectsRequest{ProjectId: "beta", BucketId: bucket.Id}); err == nil {
		t.Fatal("cross-project storage request succeeded")
	} else {
		requireCode(t, err, codes.NotFound)
	}

	payload := []byte(strings.Repeat("g", 2048))
	reservation, err := client.CreateUpload(authorized, &v1.CreateUploadRequest{ProjectId: project, BucketId: bucket.Id, ExpectedSize: int64(len(payload))})
	if err != nil {
		t.Fatal(err)
	}
	upload, err := client.CompleteUpload(authorized)
	if err != nil {
		t.Fatal(err)
	}
	if err = upload.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Start{Start: &v1.CompleteUploadStart{ProjectId: project, BucketId: bucket.Id, UploadId: reservation.Id, ObjectKey: "../../html"}}}); err != nil {
		t.Fatal(err)
	}
	for offset := 0; offset < len(payload); offset += 512 {
		end := min(offset+512, len(payload))
		if err = upload.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Chunk{Chunk: &v1.CompleteUploadChunk{Data: payload[offset:end]}}}); err != nil {
			t.Fatal(err)
		}
	}
	created, err := upload.CloseAndRecv()
	if err != nil {
		t.Fatal(err)
	}
	if created.ContentType != "application/octet-stream" || created.ObjectKey != "../../html" || !bytes.Equal(created.Sha256, sha256Bytes(payload)) {
		t.Fatalf("object metadata: %+v", created)
	}

	stream, err := client.GetObject(authorized, &v1.GetObjectRequest{ProjectId: project, BucketId: bucket.Id, ObjectId: created.Id})
	if err != nil {
		t.Fatal(err)
	}
	first, err := stream.Recv()
	if err != nil || first.GetMetadata() == nil || first.GetMetadata().Object.Id != created.Id {
		t.Fatalf("first download frame: %+v, %v", first, err)
	}
	responseHeaders, err := stream.Header()
	if err != nil || len(responseHeaders.Get("x-request-id")) != 1 || responseHeaders.Get("x-request-id")[0] == "" {
		t.Fatalf("download request ID header: %v, %v", responseHeaders, err)
	}
	var body bytes.Buffer
	for {
		frame, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			t.Fatal(recvErr)
		}
		if frame.GetChunk() == nil {
			t.Fatalf("expected chunk frame, got %+v", frame)
		}
		body.Write(frame.GetChunk().Data)
	}
	if !bytes.Equal(body.Bytes(), payload) {
		t.Fatalf("download %d bytes, expected %d", body.Len(), len(payload))
	}
	_, err = client.CreateDownloadURL(authorized, &v1.GetObjectRequest{ProjectId: project, BucketId: bucket.Id, ObjectId: created.Id})
	if err != nil {
		t.Fatal(err)
	}
	streamHeader, err := upload.Header()
	if err != nil || len(streamHeader.Get("x-request-id")) != 1 || streamHeader.Get("x-request-id")[0] == "" {
		t.Fatalf("upload request ID header: %v, %v", streamHeader, err)
	}

	stageDir := filepath.Join(f.storagePath, "staging")
	if entries, err := os.ReadDir(stageDir); err != nil || len(entries) != 0 {
		t.Fatalf("staging before cancellation test = %v, %v; want empty", entries, err)
	}
	cancelReservation, err := client.CreateUpload(authorized, &v1.CreateUploadRequest{ProjectId: project, BucketId: bucket.Id, ExpectedSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancelUpload := context.WithCancel(authorized)
	cancelled, err := client.CompleteUpload(cancelCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err = cancelled.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Start{Start: &v1.CompleteUploadStart{ProjectId: project, BucketId: bucket.Id, UploadId: cancelReservation.Id}}}); err != nil {
		t.Fatal(err)
	}
	if err = cancelled.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Chunk{Chunk: &v1.CompleteUploadChunk{Data: []byte("abc")}}}); err != nil {
		t.Fatal(err)
	}
	stageDeadline := time.Now().Add(2 * time.Second)
	for {
		entries, err := os.ReadDir(stageDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 1 {
			break
		}
		if time.Now().After(stageDeadline) {
			t.Fatal("upload stream never reached local staging")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelUpload()
	if _, err = cancelled.CloseAndRecv(); err == nil {
		t.Fatal("cancelled upload returned success")
	} else {
		requireCode(t, err, codes.Canceled)
	}
	var state string
	cleanupDeadline := time.Now().Add(2 * time.Second)
	for {
		if err = f.app.db.QueryRow("SELECT state FROM uploads WHERE id=?", cancelReservation.Id).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "released" || time.Now().After(cleanupDeadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if state != "released" {
		t.Fatalf("cancelled reservation state %s, %v", state, err)
	}
	if entries, err := os.ReadDir(stageDir); err != nil || len(entries) != 0 {
		t.Fatalf("staging after cancellation = %v, %v; want empty", entries, err)
	}
	var incompleteObjects int
	if err = f.app.db.QueryRow("SELECT count(*) FROM objects WHERE id=?", cancelReservation.Id).Scan(&incompleteObjects); err != nil || incompleteObjects != 0 {
		t.Fatalf("cancelled object metadata: %d, %v", incompleteObjects, err)
	}
	for _, tc := range []struct {
		name     string
		size     int64
		data     []byte
		digest   []byte
		wantCode codes.Code
	}{
		{name: "digest", size: 3, data: []byte("abc"), digest: make([]byte, 32), wantCode: codes.InvalidArgument},
		{name: "size", size: 4, data: []byte("abc"), wantCode: codes.InvalidArgument},
	} {
		t.Run("bad-"+tc.name, func(t *testing.T) {
			badReservation, createErr := client.CreateUpload(authorized, &v1.CreateUploadRequest{ProjectId: project, BucketId: bucket.Id, ExpectedSize: tc.size})
			if createErr != nil {
				t.Fatal(createErr)
			}
			bad, streamErr := client.CompleteUpload(authorized)
			if streamErr != nil {
				t.Fatal(streamErr)
			}
			start := &v1.CompleteUploadStart{ProjectId: project, BucketId: bucket.Id, UploadId: badReservation.Id, ExpectedSha256: tc.digest}
			if sendErr := bad.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Start{Start: start}}); sendErr != nil {
				t.Fatal(sendErr)
			}
			if sendErr := bad.Send(&v1.CompleteUploadFrame{Frame: &v1.CompleteUploadFrame_Chunk{Chunk: &v1.CompleteUploadChunk{Data: tc.data}}}); sendErr != nil {
				t.Fatal(sendErr)
			}
			if _, recvErr := bad.CloseAndRecv(); recvErr == nil {
				t.Fatal("invalid upload returned success")
			} else {
				requireCode(t, recvErr, tc.wantCode)
			}
			if err := f.app.db.QueryRow("SELECT state FROM uploads WHERE id=?", badReservation.Id).Scan(&state); err != nil || state != "released" {
				t.Fatalf("failed upload reservation: %s, %v", state, err)
			}
		})
	}
	if _, err = client.DeleteObject(authorized, &v1.DeleteObjectRequest{ProjectId: project, BucketId: bucket.Id, ObjectId: created.Id}); err != nil {
		t.Fatal(err)
	}
	policySet, err := adminClient.ListBucketPolicies(authorized, &v1.BucketPolicyRequest{ProjectId: project, BucketId: bucket.Id})
	if err != nil || policySet.Version != bucket.PolicyVersion || len(policySet.Rules) == 0 {
		t.Fatalf("bucket policies: %+v, %v", policySet, err)
	}
	policyRequest := &v1.ReplaceBucketPoliciesRequest{ProjectId: project, BucketId: bucket.Id, ExpectedVersion: &policySet.Version}
	f.exec("UPDATE sessions SET password_verified_at=NULL WHERE project_id='alpha' AND principal_id='reader' AND revoked_at IS NULL")
	if _, err = adminClient.ReplaceBucketPolicies(authorized, policyRequest); err == nil {
		t.Fatal("policy replacement succeeded without step-up")
	} else {
		requireCode(t, err, codes.PermissionDenied)
	}
	login := v1.NewAuthServiceClient(conn)
	if _, err = login.StepUp(grpcProof(authorized), &v1.ProjectRequest{ProjectId: project}); err != nil {
		t.Fatal(err)
	}
	updated, err := adminClient.ReplaceBucketPolicies(authorized, policyRequest)
	if err != nil || updated.Version != policySet.Version+1 || len(updated.Rules) != 0 {
		t.Fatalf("updated bucket policies: %+v, %v", updated, err)
	}
}

func sha256Bytes(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

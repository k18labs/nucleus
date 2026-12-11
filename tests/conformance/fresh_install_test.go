package conformance_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"
	"time"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// The fresh-install runner supplies identifiers from the record created by the SDK.
func TestFreshInstallGRPC(t *testing.T) {
	addr := os.Getenv("NUCLEUS_FRESH_GRPC")
	if addr == "" {
		t.Skip("run npm run test:fresh")
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	project := os.Getenv("NUCLEUS_FRESH_PROJECT")
	auth := v1.NewAuthServiceClient(conn)
	basic := base64.StdEncoding.EncodeToString([]byte("app@example.test:" + os.Getenv("NUCLEUS_FRESH_PASSWORD")))
	credentials, err := auth.Login(metadata.AppendToOutgoingContext(ctx, "authorization", "Basic "+basic), &v1.ProjectRequest{ProjectId: project})
	if err != nil {
		t.Fatal(err)
	}
	signed := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+credentials.AccessToken)
	want := os.Getenv("NUCLEUS_FRESH_RECORD")
	row, err := v1.NewDatabaseServiceClient(conn).GetRecord(signed, &v1.GetRecordRequest{ProjectId: project, CollectionId: os.Getenv("NUCLEUS_FRESH_COLLECTION"), RecordId: want})
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Count int `json:"count"`
	}
	if row.Id != want || row.ProjectId != project || row.Version != 1 || json.Unmarshal(row.DataJson, &data) != nil || data.Count != 42 {
		t.Fatal("gRPC record did not match the record written by the SDK and read over REST")
	}
	if _, err := auth.Logout(signed, &v1.ProjectRequest{ProjectId: project}); err != nil {
		t.Fatal(err)
	}
}

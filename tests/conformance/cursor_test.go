package conformance_test

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

func TestEmptyPageConcealsDeniedScanPosition(t *testing.T) {
	f := startFixture(t)
	f.login()
	f.grant()
	root := "/v1/projects/alpha/collections"
	col := f.call("POST", root, `{"name":"notes","schema":{"fields":{}}}`, nil, 201, "")["id"].(string)
	// Only the last row is authorized. The first 1,000 candidates exhaust the scan budget.
	f.exec(`UPDATE policies SET resource_id='visible' WHERE project_id='alpha' AND action='record.read'`)
	const boundaryID = "private-boundary-record"
	const boundaryTime = "2026-10-31T09:13:15.123456789Z"
	f.exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<999)
		INSERT INTO records(project_id,collection_id,id,data_json,version,created_at,updated_at)
		SELECT 'alpha',?,printf('denied-%04d',i),'{}',1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z' FROM seq`, col)
	f.exec(`INSERT INTO records(project_id,collection_id,id,data_json,version,created_at,updated_at) VALUES
		('alpha',?,?,'{}',1,?,?),('alpha',?,'visible','{}',1,?,?)`, col, boundaryID, boundaryTime, boundaryTime, col, boundaryTime, boundaryTime)

	page := f.call("GET", root+"/"+col+"/records?limit=1", "", nil, 200, "")
	token, ok := page["next_cursor"].(string)
	if len(page["items"].([]any)) != 0 || !ok || token == "" {
		t.Fatal("expected an empty page with a continuation")
	}
	for _, part := range strings.Split(token, ".") {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(part)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(boundaryID)) || bytes.Contains(raw, []byte(boundaryTime)) {
			t.Fatal("continuation disclosed denied record metadata")
		}
	}

	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+f.token)
	req := &v1.ListRecordsRequest{ProjectId: "alpha", CollectionId: col, Limit: proto.Int64(1), Cursor: &token}
	next, err := v1.NewDatabaseServiceClient(f.conn).ListRecords(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Items) != 1 || next.Items[0].Id != "visible" || next.NextCursor != nil {
		t.Fatal("continuation did not return the remaining authorized record")
	}
}

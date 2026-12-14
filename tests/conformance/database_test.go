package conformance_test

import (
	"net/url"
	"strconv"
	"testing"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type databaseCall struct {
	method, path, body string
	version            int64
	rpc                string
	req                proto.Message
	success            int
}

func sessionCalls(project string) []databaseCall {
	req := &v1.ProjectRequest{ProjectId: project}
	return []databaseCall{
		{"GET", "/auth/me", "", 0, v1.AuthService_GetMe_FullMethodName, req, 200},
		{"POST", "/auth/logout", "", 0, v1.AuthService_Logout_FullMethodName, req, 204},
	}
}

func databaseCalls(project, collection, record string, version int64) []databaseCall {
	records := "/collections/" + url.PathEscape(collection) + "/records"
	row := records + "/" + url.PathEscape(record)
	return []databaseCall{
		{"GET", "/collections", "", 0, v1.DatabaseService_ListCollections_FullMethodName, &v1.ListCollectionsRequest{ProjectId: project}, 200},
		{"POST", "/collections", `{"name":"another","schema":{"fields":{}}}`, 0, v1.DatabaseService_CreateCollection_FullMethodName, &v1.CreateCollectionRequest{ProjectId: project, Name: "another", SchemaJson: []byte(`{"fields":{}}`)}, 201},
		{"GET", records, "", 0, v1.DatabaseService_ListRecords_FullMethodName, &v1.ListRecordsRequest{ProjectId: project, CollectionId: collection}, 200},
		{"POST", records, `{"data":{}}`, 0, v1.DatabaseService_CreateRecord_FullMethodName, &v1.CreateRecordRequest{ProjectId: project, CollectionId: collection, DataJson: []byte("{}")}, 201},
		{"GET", row, "", 0, v1.DatabaseService_GetRecord_FullMethodName, &v1.GetRecordRequest{ProjectId: project, CollectionId: collection, RecordId: record}, 200},
		{"PATCH", row, `{"data":{}}`, version, v1.DatabaseService_UpdateRecord_FullMethodName, &v1.UpdateRecordRequest{ProjectId: project, CollectionId: collection, RecordId: record, DataJson: []byte("{}"), ExpectedVersion: proto.Int64(version)}, 200},
		{"DELETE", row, "", version + 1, v1.DatabaseService_DeleteRecord_FullMethodName, &v1.DeleteRecordRequest{ProjectId: project, CollectionId: collection, RecordId: record, ExpectedVersion: proto.Int64(version + 1)}, 204},
	}
}

// Both transports exercise the same seven operations against identical policy
// and membership transitions. REST paths and RPC requests select the same IDs.
func TestDatabaseTransportAuthorizationParity(t *testing.T) {
	for _, transport := range []string{"REST", "gRPC"} {
		t.Run(transport, func(t *testing.T) {
			f := startFixture(t)
			conn := f.conn
			for _, project := range []string{"alpha", "beta"} {
				f.exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES(?,?,'notes','{"fields":{}}',1,'2026-01-01T00:00:00.000000000Z')`, project, project+"-notes")
				f.exec(`INSERT INTO records(project_id,collection_id,id,data_json,version,created_at,updated_at) VALUES(?,?,?,'{}',1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z')`, project, project+"-notes", project+"-row")
			}
			check := func(project string, calls []databaseCall, httpStatus int, code string, rpcCode codes.Code) {
				t.Helper()
				for _, c := range calls {
					if transport == "REST" {
						headers := map[string]string{}
						if c.version != 0 {
							headers["If-Match"] = strconv.Quote(strconv.FormatInt(c.version, 10))
						}
						want := httpStatus
						if want == 0 {
							want = c.success
						}
						f.call(c.method, "/v1/projects/"+project+c.path, c.body, headers, want, code)
						continue
					}
					ctx := t.Context()
					if f.token != "" {
						ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+f.token)
					}
					var header metadata.MD
					// Discard the success payload, preserving unknown response fields.
					err := conn.Invoke(ctx, c.rpc, c.req, &emptypb.Empty{}, grpc.Header(&header))
					if status.Code(err) != rpcCode || len(header.Get("x-request-id")) != 1 {
						t.Fatalf("%s returned %v, request IDs %v, want %s", c.rpc, err, header.Get("x-request-id"), rpcCode)
					}
				}
			}
			own := databaseCalls("alpha", "alpha-notes", "alpha-row", 1)
			check("alpha", sessionCalls("alpha"), 401, "UNAUTHENTICATED", codes.Unauthenticated)
			check("alpha", own, 401, "UNAUTHENTICATED", codes.Unauthenticated)
			f.login()
			check("beta", sessionCalls("beta"), 404, "NOT_FOUND", codes.NotFound)
			check("beta", databaseCalls("beta", "beta-notes", "beta-row", 1), 404, "NOT_FOUND", codes.NotFound)
			check("alpha", own, 403, "PERMISSION_DENIED", codes.PermissionDenied)
			f.grant()
			foreign := databaseCalls("alpha", "beta-notes", "beta-row", 1)
			check("alpha", foreign[2:], 404, "NOT_FOUND", codes.NotFound)
			// Directory membership alone grants no record permissions.
			f.exec(`UPDATE roles SET permissions_json='[]' WHERE project_id='alpha'`)
			check("alpha", own, 403, "PERMISSION_DENIED", codes.PermissionDenied)
			f.exec(`UPDATE roles SET permissions_json='["collection.create","collection.read","record.read","record.write","record.delete"]' WHERE project_id='alpha'`)
			invalid := own[3]
			invalid.body = `{"data":{"undeclared":1}}`
			invalid.req = &v1.CreateRecordRequest{ProjectId: "alpha", CollectionId: "alpha-notes", DataJson: []byte(`{"undeclared":1}`)}
			check("alpha", []databaseCall{invalid}, 400, "INVALID_ARGUMENT", codes.InvalidArgument)
			check("alpha", own[:6], 0, "", codes.OK)
			check("alpha", own[5:6], 412, "ABORTED", codes.Aborted)
			check("alpha", own[6:], 0, "", codes.OK)
			check("alpha", own[4:5], 404, "NOT_FOUND", codes.NotFound)
			f.exec(`DELETE FROM memberships WHERE project_id='alpha'`)
			// Losing membership removes project authority immediately. Ending the
			// caller's own session still requires only the correctly bound token.
			me, logout := sessionCalls("alpha")[:1], sessionCalls("alpha")[1:]
			check("alpha", me, 404, "NOT_FOUND", codes.NotFound)
			check("alpha", own, 404, "NOT_FOUND", codes.NotFound)
			for _, state := range []string{"last role removed", "signed in without a role"} {
				if state == "signed in without a role" {
					f.login()
				}
				check("beta", sessionCalls("beta")[1:], 404, "NOT_FOUND", codes.NotFound)
				check("alpha", logout, 0, "", codes.OK)
				check("alpha", logout, 401, "UNAUTHENTICATED", codes.Unauthenticated)
			}
		})
	}
}

package conformance_test

import (
	"strconv"
	"strings"
	"testing"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// One client reads or updates the same warm row over loopback. Each measured
// operation includes authentication, policy, SQLite, transport and client decoding.
func BenchmarkRecord(b *testing.B) {
	for _, transport := range []string{"REST", "gRPC"} {
		b.Run(transport, func(b *testing.B) {
			f := startFixture(b)
			f.login()
			f.grant()
			root := "/v1/projects/alpha/collections"
			col := f.call("POST", root, `{"name":"notes","schema":{"fields":{"text":{"type":"string"}}}}`, nil, 201, "")["id"].(string)
			data := `{"text":"` + strings.Repeat("x", 1024) + `"}`
			body := `{"data":` + data + `}`
			rows := root + "/" + col + "/records"
			id := f.call("POST", rows, body, nil, 201, "")["id"].(string)
			path := rows + "/" + id
			ctx := metadata.AppendToOutgoingContext(b.Context(), "authorization", "Bearer "+f.token)
			client := v1.NewDatabaseServiceClient(f.conn)
			read := &v1.GetRecordRequest{ProjectId: "alpha", CollectionId: col, RecordId: id}
			update := &v1.UpdateRecordRequest{ProjectId: "alpha", CollectionId: col, RecordId: id, DataJson: []byte(data), ExpectedVersion: proto.Int64(1)}
			b.Run("read", func(b *testing.B) {
				fixture := *f
				fixture.t = b
				run := func() {
					if transport == "REST" {
						fixture.call("GET", path, "", nil, 200, "")
						return
					}
					if _, err := client.GetRecord(ctx, read); err != nil {
						b.Fatal(err)
					}
				}
				run()
				for b.Loop() {
					run()
				}
			})
			b.Run("update", func(b *testing.B) {
				fixture := *f
				fixture.t = b
				run := func() {
					if transport == "REST" {
						match := strconv.Quote(strconv.FormatInt(update.GetExpectedVersion(), 10))
						result := fixture.call("PATCH", path, body, map[string]string{"If-Match": match}, 200, "")
						*update.ExpectedVersion = int64(result["version"].(float64))
						return
					}
					row, err := client.UpdateRecord(ctx, update)
					if err != nil {
						b.Fatal(err)
					}
					*update.ExpectedVersion = row.Version
				}
				run()
				for b.Loop() {
					run()
				}
			})
		})
	}
}

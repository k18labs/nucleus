package nucleus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListRecordsEncodesFilterAndPagination(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/project-1/collections/collection-1/records" || r.Method != http.MethodGet {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Query().Get("limit") != "12" || r.URL.Query().Get("cursor") != "cursor value" {
			t.Fatalf("query = %s", r.URL.RawQuery)
		}
		filter, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("filter"))
		if err != nil || string(filter) != `{"op":"eq","field":"record.enabled","value":{"kind":"boolean","boolean":true}}` {
			t.Fatalf("filter = %s, %v", filter, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"id":"record-1","project_id":"project-1","collection_id":"collection-1","data":{"count":9223372036854775807,"price":1234.5600},"version":1,"created_at":"2026-12-11T12:00:00Z","updated_at":"2026-12-11T12:00:00Z"}],"next_cursor":null}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.ListRecords(context.Background(), "token", "collection-1", RecordListOptions{Limit: 12, Cursor: "cursor value", Filter: json.RawMessage(`{"op":"eq","field":"record.enabled","value":{"kind":"boolean","boolean":true}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "record-1" || string(page.Items[0].Data["count"]) != "9223372036854775807" || string(page.Items[0].Data["price"]) != "1234.5600" {
		t.Fatalf("record page failed lossless decode: %+v count=%s price=%s", page, page.Items[0].Data["count"], page.Items[0].Data["price"])
	}
}

func TestCreateUpdateDeleteRecordVersionContracts(t *testing.T) {
	methods := []string{http.MethodPost, http.MethodPatch, http.MethodDelete}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls > 3 {
			t.Fatalf("unexpected mutation retry %d", calls)
		}
		if r.Method != methods[calls-1] {
			t.Fatalf("method %d = %s", calls, r.Method)
		}
		if r.Header.Get("Authorization") != "Bearer explicit-token" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		switch r.Method {
		case http.MethodPost:
			if r.URL.Path != "/v1/projects/project-1/collections/c1/records" {
				t.Fatalf("create path = %q", r.URL.Path)
			}
			body, _ := io.ReadAll(r.Body)
			if string(body) != `{"data":{"title":"hello"}}` {
				t.Fatalf("create body = %s", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"r1","project_id":"project-1","collection_id":"c1","data":{"title":"hello"},"version":1,"created_at":"2026-12-11T12:00:00Z","updated_at":"2026-12-11T12:00:00Z"}`))
		case http.MethodPatch:
			if r.URL.Path != "/v1/projects/project-1/collections/c1/records/r1" || r.Header.Get("If-Match") != `"9223372036854775807"` {
				t.Fatalf("update path/header = %q %q", r.URL.Path, r.Header.Get("If-Match"))
			}
			body, _ := io.ReadAll(r.Body)
			if string(body) != `{"data":{"title":"updated"}}` {
				t.Fatalf("update body = %s", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"r1","project_id":"project-1","collection_id":"c1","data":{"title":"updated"},"version":9223372036854775807,"created_at":"2026-12-11T12:00:00Z","updated_at":"2026-12-11T12:00:00Z"}`))
		case http.MethodDelete:
			if r.URL.Path != "/v1/projects/project-1/collections/c1/records/r1" || r.Header.Get("If-Match") != `"2"` {
				t.Fatalf("delete path/header = %q %q", r.URL.Path, r.Header.Get("If-Match"))
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	created, err := client.CreateRecord(context.Background(), "explicit-token", "c1", map[string]json.RawMessage{"title": json.RawMessage(`"hello"`)})
	if err != nil || created.Version != 1 {
		t.Fatalf("CreateRecord() = %+v, %v", created, err)
	}
	updated, err := client.UpdateRecord(context.Background(), "explicit-token", "c1", "r1", 9223372036854775807, map[string]json.RawMessage{"title": json.RawMessage(`"updated"`)})
	if err != nil || updated.Version != 9223372036854775807 {
		t.Fatalf("UpdateRecord() = %+v, %v", updated, err)
	}
	if err := client.DeleteRecord(context.Background(), "explicit-token", "c1", "r1", 2); err != nil {
		t.Fatal(err)
	}
}

func TestRecordVersionValidationAndFilterBounds(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.UpdateRecord(context.Background(), "token", "c1", "r1", int64(0), nil); err == nil {
		t.Fatal("zero version accepted")
	}
	if _, err := client.UpdateRecord(context.Background(), "token", "c1", "r1", int64(-1), nil); err == nil {
		t.Fatal("negative version accepted")
	}
	if _, err := client.ListRecords(context.Background(), "token", "c1", RecordListOptions{Limit: 1, Filter: json.RawMessage(strings.Repeat(" ", 16385))}); err == nil {
		t.Fatal("oversized filter accepted")
	}
	if _, err := client.GetRecord(context.Background(), "token", "../c1", "r1"); err == nil {
		t.Fatal("unsafe collection path accepted")
	}
	if calls != 0 {
		t.Fatalf("invalid calls sent %d requests", calls)
	}
}

package nucleus

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListCollectionsPropagatesPaginationAndBearer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/projects/project-1/collections" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Query().Get("limit") != "17" || r.URL.Query().Get("cursor") != "next token" {
			t.Fatalf("query = %s", r.URL.RawQuery)
		}
		if r.Header.Get("Authorization") != "Bearer access-1" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"id":"collection-1","project_id":"project-1","name":"notes","schema":{},"schema_version":1,"created_at":"2026-12-11T12:00:00Z","updated_at":"2026-12-11T12:00:00Z"}],"next_cursor":null}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.ListCollections(context.Background(), "access-1", 17, "next token")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "collection-1" || page.NextCursor != nil {
		t.Fatalf("page = %+v", page)
	}
}

func TestListCollectionsRejectsInvalidLimitWithoutRequest(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListCollections(context.Background(), "token", 201, "")
	if err == nil {
		t.Fatal("limit 201 was accepted")
	}
	if calls != 0 {
		t.Fatalf("invalid limit sent %d requests", calls)
	}
}

func TestAPIErrorDoesNotIncludeResponseBody(t *testing.T) {
	const bearer = "sensitive-bearer-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", "request-123")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("secret-token-in-body " + bearer))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListCollections(context.Background(), bearer, 50, "")
	var apiError *APIError
	if !errors.As(err, &apiError) || strings.Contains(err.Error(), "secret-token-in-body") || strings.Contains(err.Error(), bearer) || !strings.Contains(err.Error(), "request-123") {
		t.Fatalf("error = %v", err)
	}
}

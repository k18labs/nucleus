package nucleus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListBucketsAndObjectsUseCursorContract(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 && r.URL.Path != "/v1/projects/project-1/buckets" {
			t.Fatalf("bucket path = %s", r.URL.Path)
		}
		if calls == 2 && r.URL.Path != "/v1/projects/project-1/buckets/b1/objects" {
			t.Fatalf("object path = %s", r.URL.Path)
		}
		if r.URL.Query().Get("limit") != "25" || r.URL.Query().Get("cursor") != "next" {
			t.Fatalf("query = %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			_, _ = w.Write([]byte(`{"items":[{"id":"b1","project_id":"project-1","name":"files","quota_bytes":5000,"policy_version":1,"created_at":"2026-12-11T12:00:00Z"}],"next_cursor":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"o1","project_id":"project-1","bucket_id":"b1","object_key":"résumé.txt","size":4,"digest":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","content_type":"application/octet-stream","created_at":"2026-12-11T12:00:00Z"}],"next_cursor":null}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	buckets, err := client.ListBuckets(context.Background(), "token", 25, "next")
	if err != nil || len(buckets.Items) != 1 || buckets.Items[0].ID != "b1" || buckets.Items[0].QuotaBytes != 5000 {
		t.Fatalf("buckets = %+v, %v", buckets, err)
	}
	objects, err := client.ListObjects(context.Background(), "token", "b1", 25, "next")
	if err != nil || len(objects.Items) != 1 || objects.Items[0].ObjectKey != "résumé.txt" || objects.Items[0].Size != 4 {
		t.Fatalf("objects = %+v, %v", objects, err)
	}
}

func TestCreateBucketUsesJSONAndBearer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/projects/project-1/buckets" || r.Header.Get("Authorization") != "Bearer token" {
			t.Fatalf("request = %s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] != "uploads" {
			t.Fatalf("body=%v err=%v", body, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"b1","project_id":"project-1","name":"uploads","quota_bytes":5000,"policy_version":1,"created_at":"2026-12-11T12:00:00Z"}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := client.CreateBucket(context.Background(), "token", "uploads")
	if err != nil || bucket.ID != "b1" {
		t.Fatalf("CreateBucket=%+v err=%v", bucket, err)
	}
}

func TestUploadStreamsExactBytesAndRFC8187Metadata(t *testing.T) {
	payload := []byte("object bytes")
	digest := sha256.Sum256(payload)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/projects/project-1/buckets/b1/uploads" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-Upload-Size") != "12" || r.Header.Get("X-Content-SHA256") != hex.EncodeToString(digest[:]) {
			t.Fatalf("size/digest = %q %q", r.Header.Get("X-Upload-Size"), r.Header.Get("X-Content-SHA256"))
		}
		if got := r.Header.Get("X-Object-Key"); !strings.HasPrefix(got, "UTF-8''") || !strings.Contains(got, "%20") {
			t.Fatalf("object key header = %q", got)
		}
		got, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("uploaded %q, %v", got, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"o1","project_id":"project-1","bucket_id":"b1","object_key":"résumé file.txt","size":12,"digest":"` + hex.EncodeToString(digest[:]) + `","content_type":"application/octet-stream","created_at":"2026-12-11T12:00:00Z"}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	object, err := client.UploadObject(context.Background(), "token", "b1", bytes.NewReader(payload), int64(len(payload)), UploadOptions{ObjectKey: "résumé file.txt", SHA256: hex.EncodeToString(digest[:])})
	if err != nil || object.ID != "o1" || object.Size != int64(len(payload)) {
		t.Fatalf("UploadObject = %+v, %v", object, err)
	}
}

func TestUploadRejectsSizeAndDigestWithoutRequest(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.UploadObject(context.Background(), "token", "b1", strings.NewReader("x"), -1, UploadOptions{}); err == nil {
		t.Fatal("negative upload size accepted")
	}
	if _, err := client.UploadObject(context.Background(), "token", "b1", strings.NewReader("x"), 1, UploadOptions{SHA256: "not-a-digest"}); err == nil {
		t.Fatal("invalid digest accepted")
	}
	if _, err := client.UploadObject(context.Background(), "token", "b1", strings.NewReader("x"), 64<<20+1, UploadOptions{}); err == nil {
		t.Fatal("over-limit upload accepted")
	}
	if _, err := client.ListObjects(context.Background(), "token", "../b1", 10, ""); err == nil {
		t.Fatal("unsafe bucket ID accepted")
	}
	if calls != 0 {
		t.Fatalf("invalid uploads sent %d requests", calls)
	}
}

func TestUploadRejectsDeclaredSizeMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"o1"}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.UploadObject(context.Background(), "token", "b1", strings.NewReader("short"), 10, UploadOptions{}); err == nil {
		t.Fatal("short upload source accepted")
	}
	if _, err := client.UploadObject(context.Background(), "token", "b1", strings.NewReader("longer"), 3, UploadOptions{}); err == nil {
		t.Fatal("long upload source accepted")
	}
}

func TestDownloadStreamsAndPreservesSafeHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/projects/project-1/buckets/b1/objects/o1" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="object"`)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("streamed bytes"))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	download, err := client.DownloadObject(context.Background(), "token", "b1", "o1")
	if err != nil {
		t.Fatal(err)
	}
	defer download.Body.Close()
	body, err := io.ReadAll(download.Body)
	if err != nil || string(body) != "streamed bytes" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	if download.ContentType != "application/octet-stream" || download.ContentDisposition != `attachment; filename="object"` || download.ContentLength != 14 || download.ContentOptions != "nosniff" {
		t.Fatalf("download metadata=%+v", download)
	}
}

func TestCreateDownloadURLAndDeleteObject(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/projects/project-1/buckets/b1/objects/o1/download-url" {
				t.Fatalf("URL request=%s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"url":"https://nucleus.example/signed"}`))
			return
		}
		if r.Method != http.MethodDelete || r.URL.Path != "/v1/projects/project-1/buckets/b1/objects/o1" {
			t.Fatalf("delete request=%s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	capability, err := client.CreateDownloadURL(context.Background(), "token", "b1", "o1")
	if err != nil || capability.URL != "https://nucleus.example/signed" {
		t.Fatalf("URL=%+v err=%v", capability, err)
	}
	if err := client.DeleteObject(context.Background(), "token", "b1", "o1"); err != nil {
		t.Fatal(err)
	}
}

func TestBucketPoliciesReadAndReplaceWithExpectedVersion(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/projects/project-1/buckets/b1/policies" || r.Header.Get("Authorization") != "Bearer token" {
			t.Fatalf("request=%s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"version":7,"rules":[{"action":"object.read","effect":"allow","expression":{"op":"true"}}]}`))
			return
		}
		if r.Method != http.MethodPut {
			t.Fatalf("method=%s", r.Method)
		}
		var input struct {
			ExpectedVersion int64              `json:"expected_version"`
			Rules           []BucketPolicyRule `json:"rules"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Fatal(err)
		}
		if input.ExpectedVersion != 7 || len(input.Rules) != 1 || input.Rules[0].Action != "object.delete" {
			t.Fatalf("body=%+v", input)
		}
		_, _ = w.Write([]byte(`{"version":8,"rules":[{"action":"object.delete","effect":"deny","expression":{"op":"true"}}]}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	set, err := client.ListBucketPolicies(context.Background(), "token", "b1")
	if err != nil || set.Version != 7 || len(set.Rules) != 1 || set.Rules[0].Action != "object.read" {
		t.Fatalf("ListBucketPolicies() = %+v, %v", set, err)
	}
	updated, err := client.ReplaceBucketPolicies(context.Background(), "token", "b1", 7, []BucketPolicyRule{{Action: "object.delete", Effect: "deny", Expression: json.RawMessage(`{"op":"true"}`)}})
	if err != nil || updated.Version != 8 || calls != 2 {
		t.Fatalf("ReplaceBucketPolicies() = %+v, calls=%d, %v", updated, calls, err)
	}
}

func TestReplaceBucketPoliciesRejectsInvalidExpectedVersionWithoutRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("invalid policy version sent a request")
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int64{0, -1} {
		if _, err := client.ReplaceBucketPolicies(context.Background(), "token", "b1", version, nil); err == nil {
			t.Fatalf("accepted expected version %d", version)
		}
	}
}

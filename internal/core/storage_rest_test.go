package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/storage"
)

type readCounter struct{ reads int }

func (r *readCounter) Read([]byte) (int, error) { r.reads++; return 0, io.EOF }
func (*readCounter) Close() error               { return nil }

type failAfterBytes struct{ sent bool }

func (r *failAfterBytes) Read(p []byte) (int, error) {
	if r.sent {
		return 0, errors.New("client disconnected")
	}
	r.sent = true
	return copy(p, []byte("abc")), nil
}
func (*failAfterBytes) Close() error { return nil }

func TestRESTStorageAuthenticatesBeforeReadingUploadBody(t *testing.T) {
	f := newRESTFixture(t)
	body := &readCounter{}
	req := httptest.NewRequest("POST", projectPath+"/buckets/not-a-real-id/uploads", body)
	req.ContentLength = -1
	req.Header.Set("X-Upload-Size", "100")
	w := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(w, req)
	if w.Code != 401 || body.reads != 0 {
		t.Fatalf("unauthenticated upload status %d consumed body %d times", w.Code, body.reads)
	}
}

func enableStorageForREST(f *restFixture) {
	f.t.Helper()
	permissions := ` ["collection.create","collection.read","record.read","record.write","record.delete","bucket.create","bucket.read","object.create","object.read","object.delete","policy.manage"] `
	f.exec("UPDATE roles SET permissions_json=? WHERE project_id='alpha' AND id='editor'", permissions)
}

func TestRESTStorageStreamsPrivateBytesAndIgnoresUntrustedHeaders(t *testing.T) {
	f := newRESTFixture(t)
	enableStorageForREST(f)
	f.login()
	bucketResult := f.call("POST", projectPath+"/buckets", `{"name":"uploads"}`, nil, 201, "")
	bucketID := bucketResult["id"].(string)
	listing := f.call("GET", projectPath+"/buckets", "", nil, 200, "")
	if len(listing["items"].([]any)) != 1 {
		t.Fatalf("bucket page: %v", listing)
	}

	payload := strings.Repeat("x", 2048) // Larger than request_bytes; streamed uploads use the object limit.
	req := httptest.NewRequest("POST", projectPath+"/buckets/"+bucketID+"/uploads", strings.NewReader(payload))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "text/html")
	req.Header.Set("X-Upload-Size", "2048")
	req.Header.Set("X-Object-Key", "../../page.html")
	w := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatalf("upload status %d: %s", w.Code, w.Body.String())
	}
	var uploaded map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	if uploaded["object_key"] != "../../page.html" || uploaded["content_type"] != "application/octet-stream" {
		t.Fatalf("unsafe object metadata: %v", uploaded)
	}
	objectID := uploaded["id"].(string)
	objects := f.call("GET", projectPath+"/buckets/"+bucketID+"/objects", "", nil, 200, "")
	if len(objects["items"].([]any)) != 1 {
		t.Fatalf("object page: %v", objects)
	}

	download := f.request("GET", projectPath+"/buckets/"+bucketID+"/objects/"+objectID, "", nil)
	if download.Code != 200 || download.Body.String() != payload {
		t.Fatalf("download status %d body size %d", download.Code, download.Body.Len())
	}
	if download.Header().Get("Content-Type") != "application/octet-stream" || download.Header().Get("X-Content-Type-Options") != "nosniff" || download.Header().Get("Content-Disposition") != `attachment; filename="object"` {
		t.Fatalf("unsafe download headers: %v", download.Header())
	}

	issued := f.call("POST", projectPath+"/buckets/"+bucketID+"/objects/"+objectID+"/download-url", "", nil, 201, "")
	issuedURL := issued["url"].(string)
	ticketStart := strings.Index(issuedURL, "/v1/")
	if ticketStart < 0 {
		t.Fatalf("invalid issued URL: %q", issuedURL)
	}
	ticketPath := issuedURL[ticketStart:]
	signed := httptest.NewRequest("GET", ticketPath, nil)
	signedResponse := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(signedResponse, signed)
	if signedResponse.Code != 200 || signedResponse.Body.String() != payload {
		t.Fatalf("signed download status %d", signedResponse.Code)
	}
	signed.Header.Set("Authorization", "Bearer "+f.token)
	signedResponse = httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(signedResponse, signed)
	if signedResponse.Code != 401 {
		t.Fatalf("signed ticket accepted another credential: %d", signedResponse.Code)
	}
	policyPath := projectPath + "/buckets/" + bucketID + "/policies"
	policies := f.call("GET", policyPath, "", nil, 200, "")
	version := int64(policies["version"].(float64))
	f.exec("UPDATE sessions SET password_verified_at=NULL WHERE project_id='alpha' AND principal_id='reader' AND revoked_at IS NULL")
	withoutProof := fmt.Sprintf(`{"expected_version":%d,"rules":[]}`, version)
	f.call("PUT", policyPath, withoutProof, nil, 403, "STEP_UP_REQUIRED")
	f.call("POST", projectPath+"/auth/step-up", `{"password":"a long test password"}`, nil, 204, "")
	f.call("PUT", policyPath, withoutProof, nil, 200, "")
	f.call("PUT", policyPath, withoutProof, nil, 409, "ABORTED")
	f.call("GET", "/v1/projects/beta/buckets/"+bucketID+"/objects/"+objectID, "", nil, 404, "NOT_FOUND")
}

func TestRESTStorageRejectsLengthMismatchAndDigestMismatch(t *testing.T) {
	f := newRESTFixture(t)
	enableStorageForREST(f)
	f.login()
	bucket := f.call("POST", projectPath+"/buckets", `{"name":"uploads"}`, nil, 201, "")
	bucketID := bucket["id"].(string)
	request := httptest.NewRequest("POST", projectPath+"/buckets/"+bucketID+"/uploads", strings.NewReader("abc"))
	request.Header.Set("Authorization", "Bearer "+f.token)
	request.Header.Set("X-Upload-Size", "2")
	response := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(response, request)
	if response.Code != 400 {
		t.Fatalf("content length mismatch status %d", response.Code)
	}
	f.call("POST", projectPath+"/buckets/"+bucketID+"/uploads", "abc", map[string]string{"X-Upload-Size": "3", "X-Content-SHA256": strings.Repeat("0", 64)}, 400, "INVALID_ARGUMENT")
}

func TestRESTStorageDecodesRFC8187UnicodeDisplayKey(t *testing.T) {
	f := newRESTFixture(t)
	enableStorageForREST(f)
	f.login()
	bucket := f.call("POST", projectPath+"/buckets", `{"name":"uploads"}`, nil, 201, "")
	bucketID := bucket["id"].(string)
	request := httptest.NewRequest("POST", projectPath+"/buckets/"+bucketID+"/uploads", strings.NewReader("x"))
	request.Header.Set("Authorization", "Bearer "+f.token)
	request.Header.Set("X-Upload-Size", "1")
	request.Header.Set("X-Object-Key", "UTF-8''r%C3%A9sum%C3%A9%2F%F0%9F%98%80%2520")
	response := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(response, request)
	if response.Code != 201 {
		t.Fatalf("upload status %d: %s", response.Code, response.Body.String())
	}
	var uploaded struct {
		ObjectKey string `json:"object_key"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	if uploaded.ObjectKey != "résumé/😀%20" {
		t.Fatalf("display key round trip = %q", uploaded.ObjectKey)
	}
}

func TestRESTStorageCompletedBytesSurviveRestartAndOrphanIsRecovered(t *testing.T) {
	f := newRESTFixture(t)
	enableStorageForREST(f)
	f.login()
	bucket := f.call("POST", projectPath+"/buckets", `{"name":"restart"}`, nil, 201, "")
	bucketID := bucket["id"].(string)
	payload := []byte("persisted object bytes")
	upload := httptest.NewRequest("POST", projectPath+"/buckets/"+bucketID+"/uploads", strings.NewReader(string(payload)))
	upload.Header.Set("Authorization", "Bearer "+f.token)
	upload.Header.Set("X-Upload-Size", fmt.Sprint(len(payload)))
	uploadResponse := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(uploadResponse, upload)
	if uploadResponse.Code != 201 {
		t.Fatalf("upload status %d: %s", uploadResponse.Code, uploadResponse.Body.String())
	}
	var uploaded map[string]any
	if err := json.Unmarshal(uploadResponse.Body.Bytes(), &uploaded); err != nil {
		t.Fatal(err)
	}
	objectID := uploaded["id"].(string)
	expectedDigest := sha256.Sum256(payload)
	if uploaded["sha256"] != hex.EncodeToString(expectedDigest[:]) {
		t.Fatalf("upload digest %v", uploaded["sha256"])
	}

	principal, err := identity.NewPrincipal("reader", identity.PrincipalUser)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewProjectScope(principal, "alpha", "editor", []string{"bucket.create", "bucket.read", "object.create", "object.read"})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := f.app.storage.CreateUpload(t.Context(), scope, bucketID, 4)
	if err != nil {
		t.Fatal(err)
	}
	pendingKey := storage.BlobKey{ProjectID: scope.ProjectID(), ID: pending.ID}
	orphan, err := f.app.blobs.Stage(t.Context(), pendingKey, strings.NewReader("lost"), 4)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.app.blobs.Commit(t.Context(), orphan, pendingKey); err != nil {
		t.Fatal(err)
	}
	interrupted, err := f.app.storage.CreateUpload(t.Context(), scope, bucketID, 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.app.blobs.Stage(t.Context(), storage.BlobKey{ProjectID: scope.ProjectID(), ID: interrupted.ID}, strings.NewReader("part"), 4); err != nil {
		t.Fatal(err)
	}

	if err = f.app.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Start(t.Context(), f.cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	f.app = restarted

	response := f.request("GET", projectPath+"/buckets/"+bucketID+"/objects/"+objectID, "", nil)
	if response.Code != 200 || response.Body.String() != string(payload) {
		t.Fatalf("download after restart status=%d body=%q", response.Code, response.Body.String())
	}
	actualDigest := sha256.Sum256(response.Body.Bytes())
	if hex.EncodeToString(actualDigest[:]) != uploaded["sha256"] {
		t.Fatalf("persisted bytes do not match metadata digest: %x vs %v", actualDigest, uploaded["sha256"])
	}
	if body, err := f.app.blobs.Open(t.Context(), pendingKey); !errors.Is(err, storage.ErrNotFound) {
		if body != nil {
			body.Close()
		}
		t.Fatalf("uncommitted published bytes survived restart: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(f.storagePath, "staging"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("staging entries after restart: %v, %v", entries, err)
	}
}

func TestRESTStorageDisconnectReleasesReservation(t *testing.T) {
	f := newRESTFixture(t)
	enableStorageForREST(f)
	f.login()
	bucket := f.call("POST", projectPath+"/buckets", `{"name":"uploads"}`, nil, 201, "")
	bucketID := bucket["id"].(string)
	req := httptest.NewRequest("POST", projectPath+"/buckets/"+bucketID+"/uploads", &failAfterBytes{})
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("X-Upload-Size", "10")
	w := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(w, req)
	if w.Code != 503 {
		t.Fatalf("disconnect status %d: %s", w.Code, w.Body.String())
	}
	var state string
	if err := f.app.db.QueryRow("SELECT state FROM uploads WHERE bucket_id=? ORDER BY created_at DESC LIMIT 1", bucketID).Scan(&state); err != nil || state != "released" {
		t.Fatalf("reservation after disconnect: %s, %v", state, err)
	}
	var objects int
	if err := f.app.db.QueryRow("SELECT count(*) FROM objects WHERE bucket_id=?", bucketID).Scan(&objects); err != nil || objects != 0 {
		t.Fatalf("published metadata after disconnect: %d, %v", objects, err)
	}
}

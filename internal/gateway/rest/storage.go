package rest

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/storage"
)

func (h *Handler) storageRoutes() {
	if h.files == nil || h.admin == nil {
		return
	}
	h.route("GET", base+"/buckets", true, h.listBuckets)
	h.route("POST", base+"/buckets", true, h.createBucket)
	h.route("POST", base+"/buckets/{bucket_id}/uploads", true, h.uploadObject)
	h.route("GET", base+"/buckets/{bucket_id}/objects", true, h.listObjects)
	object := base + "/buckets/{bucket_id}/objects/{object_id}"
	h.route("GET", object, true, h.downloadObject)
	h.route("DELETE", object, true, h.deleteObject)
	h.route("POST", object+"/download-url", true, h.createDownloadURL)
	h.route("GET", base+"/storage/signed/{token}", false, h.downloadSignedObject)
	policies := base + "/buckets/{bucket_id}/policies"
	h.route("GET", policies, true, h.listBucketPolicies)
	h.route("PUT", policies, true, h.replaceBucketPolicies)
}

func (h *Handler) listBuckets(w http.ResponseWriter, r request) error {
	p, err := h.page(r, false)
	if err != nil {
		return err
	}
	items, after, more, err := h.files.ListBucketsPage(r.Context(), r.scope, p.ID, p.Query.Limit)
	if err != nil {
		return err
	}
	return h.sendPage(w, p, bucketItems(items), time.Now().UTC(), after, more)
}

func (h *Handler) createBucket(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "name")
	if err != nil {
		return err
	}
	var name string
	if json.Unmarshal(fields["name"], &name) != nil {
		return database.ErrInvalid
	}
	b, err := h.files.CreateBucket(r.Context(), r.scope, name)
	if err != nil {
		return err
	}
	respond(w, http.StatusCreated, bucketJSON(b))
	return nil
}

func oneHeader(h http.Header, name string, required bool) (string, error) {
	values := h.Values(name)
	if len(values) == 0 && !required {
		return "", nil
	}
	if len(values) != 1 || values[0] == "" || strings.ContainsAny(values[0], "\r\n") {
		return "", database.ErrInvalid
	}
	return values[0], nil
}

func decodeObjectKey(raw string) (string, error) {
	const prefix = "UTF-8''"
	if !strings.HasPrefix(raw, prefix) {
		return raw, nil // legacy ASCII header form
	}
	encoded := raw[len(prefix):]
	if len(encoded) > 3*1024 {
		return "", database.ErrInvalid
	}
	for i := 0; i < len(encoded); {
		b := encoded[i]
		if b == '%' {
			if i+2 >= len(encoded) {
				return "", database.ErrInvalid
			}
			if _, err := hex.DecodeString(encoded[i+1 : i+3]); err != nil {
				return "", database.ErrInvalid
			}
			i += 3
			continue
		}
		if b >= 0x80 || !rfc8187AttrChar(b) {
			return "", database.ErrInvalid
		}
		i++
	}
	decoded, err := url.PathUnescape(encoded)
	if err != nil || !utf8.ValidString(decoded) || len(decoded) > 1024 {
		return "", database.ErrInvalid
	}
	return decoded, nil
}

func rfc8187AttrChar(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') ||
		strings.ContainsRune("!#$&+-.^_`|~", rune(b))
}

func (h *Handler) uploadObject(w http.ResponseWriter, r request) error {
	rawSize, err := oneHeader(r.Header, "X-Upload-Size", true)
	if err != nil {
		return err
	}
	for _, ch := range rawSize {
		if ch < '0' || ch > '9' {
			return database.ErrInvalid
		}
	}
	size, err := strconv.ParseInt(rawSize, 10, 64)
	if err != nil || size < 0 {
		return database.ErrInvalid
	}
	if size > h.files.MaximumObjectBytes() {
		return storage.ErrObjectTooLarge
	}
	if r.ContentLength >= 0 && r.ContentLength != size {
		return database.ErrInvalid
	}
	var digest *[32]byte
	if raw, headerErr := oneHeader(r.Header, "X-Content-SHA256", false); headerErr != nil {
		return headerErr
	} else if raw != "" {
		if len(raw) != 64 || strings.ToLower(raw) != raw {
			return database.ErrInvalid
		}
		decoded, decodeErr := hex.DecodeString(raw)
		if decodeErr != nil || len(decoded) != 32 {
			return database.ErrInvalid
		}
		var sum [32]byte
		copy(sum[:], decoded)
		digest = &sum
	}
	objectKey, err := oneHeader(r.Header, "X-Object-Key", false)
	if err != nil {
		return err
	}
	objectKey, err = decodeObjectKey(objectKey)
	if err != nil {
		return err
	}
	if len(objectKey) > 1024 {
		return database.ErrInvalid
	}
	bucket := r.PathValue("bucket_id")
	reservation, err := h.files.CreateUpload(r.Context(), r.scope, bucket, size)
	if err != nil {
		return err
	}
	obj, err := h.files.CompleteUpload(r.Context(), r.scope, bucket, reservation.ID, objectKey, digest, r.Body)
	if err != nil {
		return err
	}
	respond(w, http.StatusCreated, objectJSON(obj))
	return nil
}

func (h *Handler) listObjects(w http.ResponseWriter, r request) error {
	p, err := h.page(r, false)
	if err != nil {
		return err
	}
	items, after, more, err := h.files.ListObjectsPage(r.Context(), r.scope, r.PathValue("bucket_id"), p.ID, p.Query.Limit)
	if err != nil {
		return err
	}
	return h.sendPage(w, p, objectItems(items), time.Now().UTC(), after, more)
}

func downloadHeaders(w http.ResponseWriter, o storage.Object) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="object"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(o.Size, 10))
}

func (h *Handler) streamObject(w http.ResponseWriter, r request, get func() (storage.Object, io.ReadCloser, error)) error {
	o, body, err := get()
	if err != nil {
		return err
	}
	defer body.Close()
	downloadHeaders(w, o)
	w.WriteHeader(http.StatusOK)
	// The response is committed once streaming begins; a later read failure
	// must not append a JSON error envelope to the partial object bytes.
	_, _ = io.Copy(w, body)
	return nil
}

func (h *Handler) downloadObject(w http.ResponseWriter, r request) error {
	return h.streamObject(w, r, func() (storage.Object, io.ReadCloser, error) {
		return h.files.GetObject(r.Context(), r.scope, r.PathValue("bucket_id"), r.PathValue("object_id"))
	})
}

func (h *Handler) downloadSignedObject(w http.ResponseWriter, r request) error {
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 || r.URL.RawQuery != "" || len(r.Header.Values("Authorization")) != 0 || len(r.Cookies()) != 0 {
		return auth.ErrInvalidCredentials
	}
	return h.streamObject(w, r, func() (storage.Object, io.ReadCloser, error) {
		return h.files.GetSignedObject(r.Context(), r.PathValue("project_id"), r.PathValue("token"))
	})
}

func (h *Handler) deleteObject(w http.ResponseWriter, r request) error {
	if err := h.files.DeleteObject(r.Context(), r.scope, r.PathValue("bucket_id"), r.PathValue("object_id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) createDownloadURL(w http.ResponseWriter, r request) error {
	u, err := h.files.CreateDownloadURL(r.Context(), r.scope, r.PathValue("bucket_id"), r.PathValue("object_id"))
	if err != nil {
		return err
	}
	respond(w, http.StatusCreated, map[string]string{"url": u})
	return nil
}

func (h *Handler) listBucketPolicies(w http.ResponseWriter, r request) error {
	set, err := h.admin.ListBucketPolicies(r.Context(), r.scope, r.PathValue("bucket_id"))
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, set)
	return nil
}

func (h *Handler) replaceBucketPolicies(w http.ResponseWriter, r request) error {
	if err := h.auth.RequireRecentPassword(r.Context(), r.principal); err != nil {
		return err
	}
	var input struct {
		ExpectedVersion *int64                   `json:"expected_version"`
		Rules           []admin.BucketPolicyRule `json:"rules"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(r.body)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || input.ExpectedVersion == nil || input.Rules == nil {
		return database.ErrInvalid
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return database.ErrInvalid
	}
	set, err := h.admin.ReplaceBucketPolicies(r.Context(), r.principal, r.scope, r.PathValue("bucket_id"), *input.ExpectedVersion, input.Rules)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, set)
	return nil
}

func bucketJSON(b storage.Bucket) map[string]any {
	return map[string]any{"id": b.ID, "project_id": b.ProjectID, "name": b.Name, "quota_bytes": b.QuotaBytes, "policy_version": b.PolicyVersion, "created_at": b.CreatedAt.UTC()}
}

func objectJSON(o storage.Object) map[string]any {
	return map[string]any{"id": o.ID, "project_id": o.ProjectID, "bucket_id": o.BucketID, "object_key": o.ObjectKey, "size": o.Size, "sha256": hex.EncodeToString(o.Digest[:]), "content_type": "application/octet-stream", "created_at": o.CreatedAt.UTC()}
}

func objectItems(objects []storage.Object) []map[string]any {
	items := make([]map[string]any, 0, len(objects))
	for _, o := range objects {
		items = append(items, objectJSON(o))
	}
	return items
}

func bucketItems(buckets []storage.Bucket) []map[string]any {
	items := make([]map[string]any, 0, len(buckets))
	for _, b := range buckets {
		items = append(items, bucketJSON(b))
	}
	return items
}

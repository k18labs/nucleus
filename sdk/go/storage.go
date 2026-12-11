package nucleus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Bucket, Object, and their pages are generated from the REST contract.

// UploadOptions supplies display metadata and an optional expected SHA-256.
type UploadOptions struct {
	ObjectKey string
	SHA256    string
}

// BucketPolicyRule is one bucket-scoped object authorization rule. Expression
// uses raw JSON so policy ASTs remain lossless and extensible.
// Download contains response metadata and a body that the caller must close.
type Download struct {
	Body               io.ReadCloser
	ContentType        string
	ContentDisposition string
	ContentLength      int64
	ContentOptions     string
}

// DownloadURL is a short-lived signed download capability. Treat its URL as a
// bearer credential and do not log or share it.
func storagePageQuery(limit int, cursor string) (string, error) {
	if limit < 0 || limit > 200 {
		return "", errors.New("nucleus: storage page limit must be between 1 and 200")
	}
	if limit == 0 {
		limit = 50
	}
	query := url.Values{}
	query.Set("limit", strconv.Itoa(limit))
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	return "?" + query.Encode(), nil
}

// ListBuckets lists authorized bucket metadata.
func (c *Client) ListBuckets(ctx context.Context, accessToken string, limit int, cursor string) (BucketPage, error) {
	query, err := storagePageQuery(limit, cursor)
	if err != nil {
		return BucketPage{}, err
	}
	var page BucketPage
	err = c.do(ctx, http.MethodGet, "/buckets"+query, accessToken, nil, &page)
	return page, err
}

// Buckets iterates authorized bucket metadata page by page.
func (c *Client) Buckets(ctx context.Context, accessToken string, limit int) *PageIterator[Bucket] {
	return cursorPageIterator(ctx, func(ctx context.Context, cursor string) ([]Bucket, *string, error) {
		page, err := c.ListBuckets(ctx, accessToken, limit, cursor)
		return page.Items, page.NextCursor, err
	})
}

// CreateBucket creates a project-scoped storage bucket.
func (c *Client) CreateBucket(ctx context.Context, accessToken, name string) (Bucket, error) {
	if strings.TrimSpace(name) == "" || len(name) > 128 {
		return Bucket{}, errors.New("nucleus: bucket name must be 1 through 128 bytes")
	}
	var bucket Bucket
	err := c.do(ctx, http.MethodPost, "/buckets", accessToken, struct {
		Name string `json:"name"`
	}{name}, &bucket)
	return bucket, err
}

// ListObjects lists authorized object metadata in a bucket.
func (c *Client) ListObjects(ctx context.Context, accessToken, bucketID string, limit int, cursor string) (ObjectPage, error) {
	if err := validateSegment(bucketID, "bucket ID"); err != nil {
		return ObjectPage{}, err
	}
	query, err := storagePageQuery(limit, cursor)
	if err != nil {
		return ObjectPage{}, err
	}
	var page ObjectPage
	err = c.do(ctx, http.MethodGet, "/buckets/"+url.PathEscape(bucketID)+"/objects"+query, accessToken, nil, &page)
	return page, err
}

// Objects iterates authorized object metadata in a bucket.
func (c *Client) Objects(ctx context.Context, accessToken, bucketID string, limit int) *PageIterator[Object] {
	return cursorPageIterator(ctx, func(ctx context.Context, cursor string) ([]Object, *string, error) {
		page, err := c.ListObjects(ctx, accessToken, bucketID, limit, cursor)
		return page.Items, page.NextCursor, err
	})
}

// UploadObject streams exactly size bytes. The caller retains ownership of
// reader. Uploads are single-attempt mutations and are never retried.
func (c *Client) UploadObject(ctx context.Context, accessToken, bucketID string, reader io.Reader, size int64, options UploadOptions) (Object, error) {
	if err := validateSegment(bucketID, "bucket ID"); err != nil {
		return Object{}, err
	}
	if reader == nil || size < 0 {
		return Object{}, errors.New("nucleus: upload requires a reader and non-negative size")
	}
	if size > c.maxUploadBytes {
		return Object{}, errors.New("nucleus: upload exceeds configured client maximum")
	}
	if options.SHA256 != "" && !validSHA256(options.SHA256) {
		return Object{}, errors.New("nucleus: SHA256 must be 64 lowercase hexadecimal characters")
	}
	keyHeader, err := encodeObjectKey(options.ObjectKey)
	if err != nil {
		return Object{}, err
	}
	headers := map[string]string{
		"Content-Type":   "application/octet-stream",
		"Content-Length": strconv.FormatInt(size, 10),
		"X-Upload-Size":  strconv.FormatInt(size, 10),
	}
	if options.SHA256 != "" {
		headers["X-Content-SHA256"] = options.SHA256
	}
	if keyHeader != "" {
		headers["X-Object-Key"] = keyHeader
	}
	exact := &exactReader{reader: reader, remaining: size}
	var object Object
	path := "/buckets/" + url.PathEscape(bucketID) + "/uploads"
	err = c.doStream(ctx, http.MethodPost, path, accessToken, headers, exact, &object, size)
	if err == nil {
		if exact.remaining != 0 {
			return Object{}, io.ErrUnexpectedEOF
		}
		var probe [1]byte
		n, probeErr := reader.Read(probe[:])
		if n != 0 || probeErr == nil {
			return Object{}, errors.New("nucleus: upload source exceeds declared size")
		}
		if probeErr != io.EOF {
			return Object{}, fmt.Errorf("nucleus: verify upload length: %w", probeErr)
		}
	}
	return object, err
}

// DownloadObject opens an authorized streaming download. The caller must close
// the returned Body.
func (c *Client) DownloadObject(ctx context.Context, accessToken, bucketID, objectID string) (Download, error) {
	if err := validateSegment(bucketID, "bucket ID"); err != nil {
		return Download{}, err
	}
	if err := validateSegment(objectID, "object ID"); err != nil {
		return Download{}, err
	}
	path := "/buckets/" + url.PathEscape(bucketID) + "/objects/" + url.PathEscape(objectID)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(path), nil)
	if err != nil {
		return Download{}, fmt.Errorf("nucleus: create download request: %w", err)
	}
	if accessToken == "" || strings.ContainsAny(accessToken, "\r\n") {
		return Download{}, errors.New("nucleus: valid bearer token is required")
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	response, err := c.http.Do(request)
	if err != nil {
		return Download{}, fmt.Errorf("nucleus: download request failed: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		return Download{}, &APIError{StatusCode: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
	}
	return Download{Body: response.Body, ContentType: response.Header.Get("Content-Type"), ContentDisposition: response.Header.Get("Content-Disposition"), ContentLength: response.ContentLength, ContentOptions: response.Header.Get("X-Content-Type-Options")}, nil
}

// DeleteObject removes one authorized object. Mutations are not retried.
func (c *Client) DeleteObject(ctx context.Context, accessToken, bucketID, objectID string) error {
	if err := validateSegment(bucketID, "bucket ID"); err != nil {
		return err
	}
	if err := validateSegment(objectID, "object ID"); err != nil {
		return err
	}
	path := "/buckets/" + url.PathEscape(bucketID) + "/objects/" + url.PathEscape(objectID)
	return c.do(ctx, http.MethodDelete, path, accessToken, nil, nil)
}

// CreateDownloadURL creates a short-lived signed URL. Treat the result as a
// bearer secret.
func (c *Client) CreateDownloadURL(ctx context.Context, accessToken, bucketID, objectID string) (DownloadURL, error) {
	if err := validateSegment(bucketID, "bucket ID"); err != nil {
		return DownloadURL{}, err
	}
	if err := validateSegment(objectID, "object ID"); err != nil {
		return DownloadURL{}, err
	}
	path := "/buckets/" + url.PathEscape(bucketID) + "/objects/" + url.PathEscape(objectID) + "/download-url"
	var result DownloadURL
	err := c.do(ctx, http.MethodPost, path, accessToken, nil, &result)
	return result, err
}

// ListBucketPolicies retrieves the current bucket policy set.
func (c *Client) ListBucketPolicies(ctx context.Context, accessToken, bucketID string) (BucketPolicySet, error) {
	if err := validateSegment(bucketID, "bucket ID"); err != nil {
		return BucketPolicySet{}, err
	}
	var result BucketPolicySet
	path := "/buckets/" + url.PathEscape(bucketID) + "/policies"
	err := c.do(ctx, http.MethodGet, path, accessToken, nil, &result)
	return result, err
}

// ReplaceBucketPolicies atomically replaces a bucket policy set if expectedVersion
// still matches. The mutation is sent once and is never retried automatically.
func (c *Client) ReplaceBucketPolicies(ctx context.Context, accessToken, bucketID string, expectedVersion int64, rules []BucketPolicyRule) (BucketPolicySet, error) {
	if err := validateSegment(bucketID, "bucket ID"); err != nil {
		return BucketPolicySet{}, err
	}
	if expectedVersion < 1 {
		return BucketPolicySet{}, errors.New("nucleus: expected policy version must be positive")
	}
	if rules == nil {
		rules = []BucketPolicyRule{}
	}
	var result BucketPolicySet
	path := "/buckets/" + url.PathEscape(bucketID) + "/policies"
	body := struct {
		ExpectedVersion int64              `json:"expected_version"`
		Rules           []BucketPolicyRule `json:"rules"`
	}{ExpectedVersion: expectedVersion, Rules: rules}
	err := c.do(ctx, http.MethodPut, path, accessToken, body, &result)
	return result, err
}

func validSHA256(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

type exactReader struct {
	reader    io.Reader
	remaining int64
}

func (r *exactReader) Read(buffer []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n, err := r.reader.Read(buffer)
	if int64(n) > r.remaining {
		n = int(r.remaining)
		err = errors.New("nucleus: upload source exceeds declared size")
	}
	r.remaining -= int64(n)
	if err == io.EOF && r.remaining > 0 {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func encodeObjectKey(key string) (string, error) {
	if key == "" {
		return "", nil
	}
	if !utf8.ValidString(key) || len(key) > 1024 {
		return "", errors.New("nucleus: object display key exceeds 1024 UTF-8 bytes")
	}
	const attr = "!#$&+-.^_`|~"
	var b strings.Builder
	b.WriteString("UTF-8''")
	for _, value := range []byte(key) {
		if value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' || strings.ContainsRune(attr, rune(value)) {
			b.WriteByte(value)
		} else {
			fmt.Fprintf(&b, "%%%02X", value)
		}
	}
	return b.String(), nil
}

func (c *Client) doStream(ctx context.Context, method, path, bearer string, headers map[string]string, body io.Reader, output any, size int64) error {
	requestCtx, cancel := boundedContext(ctx, c.requestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, method, c.endpoint(path), body)
	if err != nil {
		return fmt.Errorf("nucleus: create request: %w", err)
	}
	if bearer == "" || strings.ContainsAny(bearer, "\r\n") {
		return errors.New("nucleus: valid bearer token is required")
	}
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.ContentLength = size
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("nucleus: request failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &APIError{StatusCode: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("nucleus: read response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return errors.New("nucleus: response exceeds 1048576 bytes")
	}
	if err := json.Unmarshal(data, output); err != nil {
		return fmt.Errorf("nucleus: decode response: %w", err)
	}
	return nil
}

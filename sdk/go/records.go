package nucleus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const maxFilterBytes = 16 << 10

// Record and RecordPage are generated from the REST contract. Record data is
// decoded as raw JSON to preserve large integers and fixed precision decimals.

// RecordListOptions controls one record-list request. Filter is a typed filter
// AST encoded as JSON; callers should construct it from validated structures.
type RecordListOptions struct {
	Limit  int
	Cursor string
	Filter json.RawMessage
}

// ListRecords lists records after policy filtering and pagination on the
// server. Filters are encoded as unpadded base64url JSON, matching the REST API.
func (c *Client) ListRecords(ctx context.Context, accessToken, collectionID string, options RecordListOptions) (RecordPage, error) {
	if err := validateSegment(collectionID, "collection ID"); err != nil {
		return RecordPage{}, err
	}
	limit := options.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return RecordPage{}, errors.New("nucleus: record page limit must be between 1 and 200")
	}
	query := url.Values{}
	query.Set("limit", strconv.Itoa(limit))
	if options.Cursor != "" {
		query.Set("cursor", options.Cursor)
	}
	if len(options.Filter) != 0 {
		filter, err := EncodeFilter(options.Filter)
		if err != nil {
			return RecordPage{}, err
		}
		query.Set("filter", filter)
	}
	var page RecordPage
	path := "/collections/" + url.PathEscape(collectionID) + "/records?" + query.Encode()
	err := c.do(ctx, http.MethodGet, path, accessToken, nil, &page)
	return page, err
}

// Records iterates authorized records, preserving the filter on every page.
func (c *Client) Records(ctx context.Context, accessToken, collectionID string, options RecordListOptions) *PageIterator[Record] {
	options.Cursor = ""
	return cursorPageIterator(ctx, func(ctx context.Context, cursor string) ([]Record, *string, error) {
		options.Cursor = cursor
		page, err := c.ListRecords(ctx, accessToken, collectionID, options)
		return page.Items, page.NextCursor, err
	})
}

// GetRecord reads one authorized record.
func (c *Client) GetRecord(ctx context.Context, accessToken, collectionID, recordID string) (Record, error) {
	if err := validateSegment(collectionID, "collection ID"); err != nil {
		return Record{}, err
	}
	if err := validateSegment(recordID, "record ID"); err != nil {
		return Record{}, err
	}
	var record Record
	path := "/collections/" + url.PathEscape(collectionID) + "/records/" + url.PathEscape(recordID)
	err := c.do(ctx, http.MethodGet, path, accessToken, nil, &record)
	return record, err
}

// CreateRecord creates one record. Mutations are never automatically retried.
func (c *Client) CreateRecord(ctx context.Context, accessToken, collectionID string, data map[string]json.RawMessage) (Record, error) {
	if err := validateSegment(collectionID, "collection ID"); err != nil {
		return Record{}, err
	}
	var record Record
	path := "/collections/" + url.PathEscape(collectionID) + "/records"
	err := c.do(ctx, http.MethodPost, path, accessToken, struct {
		Data map[string]json.RawMessage `json:"data"`
	}{Data: data}, &record)
	return record, err
}

// UpdateRecord replaces a record's data when its current version matches
// expectedVersion. A stale version returns the server's conflict/precondition
// error and is never retried automatically.
func (c *Client) UpdateRecord(ctx context.Context, accessToken, collectionID, recordID string, expectedVersion int64, data map[string]json.RawMessage) (Record, error) {
	version, err := formatVersion(expectedVersion)
	if err != nil {
		return Record{}, err
	}
	if err := validateSegment(collectionID, "collection ID"); err != nil {
		return Record{}, err
	}
	if err := validateSegment(recordID, "record ID"); err != nil {
		return Record{}, err
	}
	var record Record
	path := "/collections/" + url.PathEscape(collectionID) + "/records/" + url.PathEscape(recordID)
	err = c.doWithHeaders(ctx, http.MethodPatch, path, accessToken, map[string]string{"If-Match": `"` + version + `"`}, struct {
		Data map[string]json.RawMessage `json:"data"`
	}{Data: data}, &record)
	return record, err
}

// DeleteRecord deletes a record only when expectedVersion still matches.
func (c *Client) DeleteRecord(ctx context.Context, accessToken, collectionID, recordID string, expectedVersion int64) error {
	version, err := formatVersion(expectedVersion)
	if err != nil {
		return err
	}
	if err := validateSegment(collectionID, "collection ID"); err != nil {
		return err
	}
	if err := validateSegment(recordID, "record ID"); err != nil {
		return err
	}
	path := "/collections/" + url.PathEscape(collectionID) + "/records/" + url.PathEscape(recordID)
	return c.doWithHeaders(ctx, http.MethodDelete, path, accessToken, map[string]string{"If-Match": `"` + version + `"`}, nil, nil)
}

func formatVersion(version int64) (string, error) {
	if version < 1 {
		return "", errors.New("nucleus: expected record version must be a positive int64")
	}
	return strconv.FormatInt(version, 10), nil
}

// EncodeFilter returns the REST query representation of a bounded JSON filter.
func EncodeFilter(filter json.RawMessage) (string, error) {
	if len(filter) == 0 || len(filter) > maxFilterBytes || !json.Valid(filter) {
		return "", errors.New("nucleus: filter must be nonempty valid JSON no larger than 16384 bytes")
	}
	return base64.RawURLEncoding.EncodeToString(filter), nil
}

func validateSegment(value, label string) error {
	if value == "" || strings.TrimSpace(value) != value || strings.ContainsAny(value, "/\\?#%") {
		return fmt.Errorf("nucleus: invalid %s", label)
	}
	return nil
}

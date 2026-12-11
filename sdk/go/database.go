package nucleus

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// Collection and CollectionPage are generated from the REST contract.

// ListCollections lists the caller's authorized collections. The API accepts
// limits from 1 through 200. Cursor tokens are opaque and scoped by the server.
func (c *Client) ListCollections(ctx context.Context, accessToken string, limit int, cursor string) (CollectionPage, error) {
	if limit < 1 || limit > 200 {
		return CollectionPage{}, fmt.Errorf("nucleus: collection page limit must be between 1 and 200")
	}
	query := url.Values{}
	query.Set("limit", fmt.Sprint(limit))
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	var page CollectionPage
	err := c.do(ctx, http.MethodGet, "/collections?"+query.Encode(), accessToken, nil, &page)
	return page, err
}

// Collections iterates authorized collections page by page.
func (c *Client) Collections(ctx context.Context, accessToken string, limit int) *PageIterator[Collection] {
	return cursorPageIterator(ctx, func(ctx context.Context, cursor string) ([]Collection, *string, error) {
		page, err := c.ListCollections(ctx, accessToken, limit, cursor)
		return page.Items, page.NextCursor, err
	})
}

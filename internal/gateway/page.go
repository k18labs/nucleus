package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/policy"
)

type Page struct {
	Query   PageQuery
	Filter  *policy.Expression
	After   time.Time
	SortKey string
	ID      string
}

// Page binds a list request to its authenticated principal, project and resource.
func (c *Cursors) Page(scope identity.ProjectScope, path string, limit *int64, cursor *string, rawFilter []byte) (Page, error) {
	var p Page
	size := 50
	if limit != nil {
		if *limit < 1 {
			return p, database.ErrInvalid
		}
		size = int(min(*limit, database.MaxListLimit))
	}
	if rawFilter != nil {
		expr, err := policy.DecodeUnbound(rawFilter)
		if err != nil {
			return p, database.ErrInvalid
		}
		p.Filter = &expr
	}
	principal := scope.Principal()
	sum := sha256.Sum256(rawFilter)
	p.Query = PageQuery{Project: scope.ProjectID(), Principal: string(principal.Type()) + "/" + principal.ID(), Path: path, FilterHash: hex.EncodeToString(sum[:]), Limit: size}
	if cursor != nil {
		var err error
		p.After, p.SortKey, p.ID, err = c.DecodePosition(*cursor, p.Query, time.Now())
		if err != nil {
			return p, database.ErrInvalid
		}
	}
	return p, nil
}

func (c *Cursors) NextKey(p Page, key, id string, more bool) (*string, error) {
	if !more {
		return nil, nil
	}
	token, err := c.EncodeKey(p.Query, key, id, time.Now())
	if err != nil {
		return nil, err
	}
	return &token, nil
}

func (c *Cursors) Next(p Page, at time.Time, id string, more bool) (*string, error) {
	if !more {
		return nil, nil
	}
	token, err := c.Encode(p.Query, at, id, time.Now())
	if err != nil {
		return nil, err
	}
	return &token, nil
}

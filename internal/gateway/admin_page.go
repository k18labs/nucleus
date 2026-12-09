package gateway

import (
	"encoding/json"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/projects"
)

type AdminPageQuery struct {
	Project, SessionProject, PrincipalID, PrincipalType, Operation string
	Limit                                                          int
}

func AdminQuery(p auth.AuthenticatedPrincipal, project, op string, limit *int64) (AdminPageQuery, error) {
	n := projects.DefaultListLimit
	if limit != nil {
		if *limit < 1 {
			return AdminPageQuery{}, database.ErrInvalid
		}
		n = int(min(*limit, projects.MaxListLimit))
	}
	return AdminPageQuery{project, p.ProjectID(), p.Principal().ID(), string(p.Principal().Type()), op, n}, nil
}

type adminCursor[P comparable] struct {
	Query   AdminPageQuery
	After   P
	Expires time.Time
}

// The key is serialized directly. SQLite timestamp strings and composite role
// keys must reach the repository byte for byte on the next request.
func AdminAfter[P comparable](c *Cursors, q AdminPageQuery, token *string) (P, error) {
	var zero P
	if token == nil {
		return zero, nil
	}
	raw, err := c.open(*token)
	if err != nil {
		return zero, database.ErrInvalid
	}
	var data adminCursor[P]
	if json.Unmarshal(raw, &data) != nil || data.Query != q || data.After == zero || !data.Expires.After(time.Now()) {
		return zero, database.ErrInvalid
	}
	return data.After, nil
}
func AdminNext[P comparable](c *Cursors, q AdminPageQuery, position P) (*string, error) {
	var zero P
	if position == zero {
		return nil, nil
	}
	raw, err := json.Marshal(adminCursor[P]{q, position, time.Now().Add(15 * time.Minute)})
	if err != nil {
		return nil, err
	}
	token, err := c.seal(raw)
	if err != nil {
		return nil, err
	}
	return &token, nil
}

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

type secretCursor struct {
	Project       string
	Principal     string
	PrincipalType string
	Limit         int
	Name          string
	ID            string
	Expires       time.Time
}

func SecretAfter(c *Cursors, project, principalID, principalType string, limit int, token string) (string, string, error) {
	if token == "" {
		return "", "", nil
	}
	raw, err := c.open(token)
	if err != nil {
		return "", "", database.ErrInvalid
	}
	var cursor secretCursor
	if json.Unmarshal(raw, &cursor) != nil || cursor.Project != project || cursor.Principal != principalID || cursor.PrincipalType != principalType || cursor.Limit != limit || cursor.Name == "" || cursor.ID == "" || !cursor.Expires.After(time.Now()) {
		return "", "", database.ErrInvalid
	}
	return cursor.Name, cursor.ID, nil
}

func SecretNext(c *Cursors, project, principalID, principalType string, limit int, name, id string, more bool) (string, error) {
	if !more {
		return "", nil
	}
	raw, err := json.Marshal(secretCursor{Project: project, Principal: principalID, PrincipalType: principalType, Limit: limit, Name: name, ID: id, Expires: time.Now().Add(15 * time.Minute)})
	if err != nil {
		return "", err
	}
	return c.seal(raw)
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

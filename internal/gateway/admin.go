package gateway

import (
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/projects"
	"net/url"
	"strings"
)

func InvitationURL(origin, project, token string) string {
	fragment := url.Values{"project_id": {project}, "token": {token}}
	return strings.TrimSuffix(origin, "/") + "/console/invite#" + fragment.Encode()
}

type AdminPageResult[T any] struct {
	Items []T     `json:"items"`
	Next  *string `json:"next_cursor"`
}

func FetchAdminPage[T any, P comparable](c *Cursors, q AdminPageQuery, token *string, fetch func(P, int) (admin.Page[T, P], error)) (AdminPageResult[T], error) {
	var out AdminPageResult[T]
	after, err := AdminAfter[P](c, q, token)
	if err != nil {
		return out, err
	}
	rows, err := fetch(after, q.Limit)
	if err != nil {
		return out, err
	}
	out.Items = rows.Items
	out.Next, err = AdminNext(c, q, rows.Next)
	return out, err
}
func ProjectPage(p projects.Page, err error) (admin.Page[projects.Project, projects.PagePosition], error) {
	result := admin.Page[projects.Project, projects.PagePosition]{Items: p.Items}
	if p.Next != nil {
		result.Next = *p.Next
	}
	return result, err
}

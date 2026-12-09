package projects

import (
	"context"

	"github.com/k18labs/nucleus/internal/identity"
)

type Repository interface {
	CreateStarter(ctx context.Context) (Project, error)
	Create(ctx context.Context, name, slug string) (Project, error)
	Get(ctx context.Context, id string) (Project, error)
	List(ctx context.Context, limit int) ([]Project, error)
	ListForPrincipal(ctx context.Context, principal identity.Principal, projectID string, after PagePosition, limit int) (Page, error)
}

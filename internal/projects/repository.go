package projects

import "context"

type Repository interface {
	Create(ctx context.Context, name, slug string) (Project, error)
	Get(ctx context.Context, id string) (Project, error)
	List(ctx context.Context, limit int) ([]Project, error)
}

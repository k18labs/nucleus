package admin

import (
	"context"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"time"
)

type AuditEvent struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"project_id,omitempty"`
	ActorType  string    `json:"actor_type,omitempty"`
	ActorID    string    `json:"actor_id,omitempty"`
	Action     string    `json:"action"`
	TargetType string    `json:"target_type"`
	TargetID   string    `json:"target_id"`
	Outcome    string    `json:"outcome"`
	RequestID  string    `json:"request_id"`
	CreatedAt  time.Time `json:"created_at"`
}

func (s *Service) ListProjectAudit(ctx context.Context, scope identity.ProjectScope, after audit.Position, limit int) (Page[AuditEvent, audit.Position], error) {
	if !scope.HasPermission("audit.read") {
		return Page[AuditEvent, audit.Position]{}, ErrDenied
	}
	events, next, err := s.audit.ListProjectPage(ctx, scope, after, limit)
	return auditPage(events, next, err)
}
func (s *Service) ListPlatformAudit(ctx context.Context, scope identity.PlatformScope, after audit.Position, limit int) (Page[AuditEvent, audit.Position], error) {
	if !scope.HasPermission(identity.PlatformPermissionAuditRead) {
		return Page[AuditEvent, audit.Position]{}, ErrDenied
	}
	events, next, err := s.audit.ListPlatformPage(ctx, scope, after, limit)
	return auditPage(events, next, err)
}
func auditPage(events []audit.Event, next audit.Position, err error) (Page[AuditEvent, audit.Position], error) {
	if err != nil {
		return Page[AuditEvent, audit.Position]{}, err
	}
	out := Page[AuditEvent, audit.Position]{Items: make([]AuditEvent, 0, len(events)), Next: next}
	for _, e := range events {
		row := AuditEvent{ID: e.ID, ProjectID: e.ProjectID, Action: e.Action, TargetType: e.TargetType, TargetID: e.TargetID, Outcome: e.Outcome, RequestID: e.RequestID, CreatedAt: e.CreatedAt.UTC()}
		if e.ActorPresent {
			row.ActorID = e.Actor.ID()
			row.ActorType = string(e.Actor.Type())
		}
		out.Items = append(out.Items, row)
	}
	return out, nil
}

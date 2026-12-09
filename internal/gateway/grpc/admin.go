package grpc

import (
	"context"
	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"time"
)

func projectMessage(p projects.Project) *v1.Project {
	return &v1.Project{Id: p.ID, Slug: p.Slug, Name: p.Name, Status: string(p.Status), CreatedAt: timestamppb.New(p.CreatedAt)}
}
func optionalTime(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}
func userMessage(u admin.ProjectUser) *v1.ProjectUser {
	return &v1.ProjectUser{Id: u.ID, Email: u.Email, Status: u.Status, CreatedAt: timestamppb.New(u.CreatedAt), VerifiedAt: optionalTime(u.VerifiedAt)}
}
func membershipMessage(m admin.Membership) *v1.Membership {
	return &v1.Membership{PrincipalType: string(m.PrincipalType), PrincipalId: m.PrincipalID, RoleName: m.RoleName, CreatedAt: timestamppb.New(m.CreatedAt)}
}
func sessionMessage(s admin.ProjectSession) *v1.Session {
	return &v1.Session{Id: s.ID, UserId: s.UserID, CreatedAt: timestamppb.New(s.CreatedAt), AccessExpiresAt: timestamppb.New(s.AccessExpiresAt), ExpiresAt: timestamppb.New(s.ExpiresAt), RevokedAt: optionalTime(s.RevokedAt)}
}
func auditMessage(e admin.AuditEvent) *v1.AuditEvent {
	return &v1.AuditEvent{Id: e.ID, ProjectId: e.ProjectID, ActorId: e.ActorID, ActorType: e.ActorType, Action: e.Action, TargetType: e.TargetType, TargetId: e.TargetID, RequestId: e.RequestID, Outcome: e.Outcome, CreatedAt: timestamppb.New(e.CreatedAt)}
}
func protoItems[T, R any](items []T, convert func(T) *R) []*R {
	out := make([]*R, 0, len(items))
	for _, item := range items {
		out = append(out, convert(item))
	}
	return out
}

func (s *service) CreateProject(ctx context.Context, r *v1.CreateProjectRequest) (*v1.Project, error) {
	p, err := s.admin.ForSession(state(ctx).principal).CreateProject(ctx, state(ctx).platform, r.Name, r.Slug)
	if err != nil {
		return nil, err
	}
	return projectMessage(p), nil
}
func (s *service) AdoptStarter(ctx context.Context, r *v1.ProjectRequest) (*v1.Project, error) {
	p, err := s.admin.ForSession(state(ctx).principal).AdoptStarter(ctx, state(ctx).platform, r.ProjectId)
	if err != nil {
		return nil, err
	}
	return projectMessage(p), nil
}
func (s *service) CreateInvitation(ctx context.Context, r *v1.InviteRequest) (*v1.Invitation, error) {
	if r.Email == "" {
		return nil, database.ErrInvalid
	}
	c, err := s.admin.ForSession(state(ctx).principal).CreateInvitation(ctx, state(ctx).scope, r.Email)
	if err != nil {
		return nil, err
	}
	return &v1.Invitation{UserId: c.UserID, ExpiresAt: timestamppb.New(c.ExpiresAt), VerificationUrl: gateway.InvitationURL(s.origin, r.ProjectId, c.Token)}, nil
}
func (s *service) DisableUser(ctx context.Context, r *v1.UserRequest) (*emptypb.Empty, error) {
	if r.UserId == "" {
		return nil, database.ErrInvalid
	}
	return empty(s.admin.ForSession(state(ctx).principal).DisableUser(ctx, state(ctx).scope, r.UserId))
}
func (s *service) RevokeSession(ctx context.Context, r *v1.SessionRequest) (*emptypb.Empty, error) {
	if r.SessionId == "" {
		return nil, database.ErrInvalid
	}
	return empty(s.admin.ForSession(state(ctx).principal).RevokeSession(ctx, state(ctx).scope, r.SessionId))
}
func (s *service) GrantRole(ctx context.Context, r *v1.RoleRequest) (*emptypb.Empty, error) {
	return s.manageRole(ctx, r, true)
}
func (s *service) RevokeRole(ctx context.Context, r *v1.RoleRequest) (*emptypb.Empty, error) {
	return s.manageRole(ctx, r, false)
}
func (s *service) manageRole(ctx context.Context, r *v1.RoleRequest, grant bool) (*emptypb.Empty, error) {
	if r.PrincipalId == "" || r.PrincipalType == "" || r.RoleName == "" {
		return nil, database.ErrInvalid
	}
	writer := s.admin.ForSession(state(ctx).principal)
	op := writer.RevokeRole
	if grant {
		op = writer.GrantRole
	}
	return empty(op(ctx, state(ctx).scope, identity.PrincipalType(r.PrincipalType), r.PrincipalId, r.RoleName))
}
func policyMessage(p admin.PolicySet) *v1.PolicySet {
	out := &v1.PolicySet{Action: p.Action, Version: p.Version}
	for _, r := range p.Rules {
		out.Rules = append(out.Rules, &v1.PolicyRule{Effect: string(r.Effect), ExpressionJson: r.Expression})
	}
	for _, r := range p.InheritedRules {
		out.InheritedRules = append(out.InheritedRules, &v1.InheritedPolicyRule{Effect: string(r.Effect), ExpressionJson: r.Expression, Scope: r.Scope, ResourceId: r.ResourceID, Version: r.Version})
	}
	return out
}
func (s *service) ListPolicies(ctx context.Context, r *v1.PolicyRequest) (*v1.PolicySet, error) {
	p, err := s.admin.ListPolicies(ctx, state(ctx).scope, r.CollectionId, r.Action)
	if err != nil {
		return nil, err
	}
	return policyMessage(p), nil
}
func (s *service) ReplacePolicy(ctx context.Context, r *v1.ReplacePolicyRequest) (*v1.PolicySet, error) {
	if r.ExpectedVersion == nil {
		return nil, database.ErrInvalid
	}
	rules := make([]admin.PolicyRule, 0, len(r.Rules))
	for _, rule := range r.Rules {
		if rule == nil {
			return nil, database.ErrInvalid
		}
		rules = append(rules, admin.PolicyRule{Effect: policy.Effect(rule.Effect), Expression: rule.ExpressionJson})
	}
	p, err := s.admin.ReplaceSessionPolicy(ctx, state(ctx).principal, state(ctx).scope, r.CollectionId, r.Action, *r.ExpectedVersion, rules)
	if err != nil {
		return nil, err
	}
	return policyMessage(p), nil
}
func (s *service) PreviewPolicy(ctx context.Context, r *v1.PreviewPolicyRequest) (*v1.PolicyPreview, error) {
	sample, err := gateway.Object(r.SampleDataJson)
	if err != nil {
		return nil, err
	}
	matches, err := s.admin.PreviewPolicy(ctx, state(ctx).scope, r.CollectionId, r.Action, r.ExpressionJson, sample)
	if err != nil {
		return nil, err
	}
	return &v1.PolicyPreview{Matches: matches}, nil
}
func (s *service) ListProjects(ctx context.Context, r *v1.PageRequest) (*v1.ProjectPage, error) {
	call := state(ctx)
	q, err := gateway.AdminQuery(call.principal, "", "projects", r.Limit)
	if err != nil {
		return nil, err
	}
	rows, err := gateway.FetchAdminPage(s.cursors, q, r.Cursor, func(after projects.PagePosition, limit int) (admin.Page[projects.Project, projects.PagePosition], error) {
		return gateway.ProjectPage(s.admin.ListProjects(ctx, call.principal, after, limit))
	})
	if err != nil {
		return nil, err
	}
	return &v1.ProjectPage{Items: protoItems(rows.Items, projectMessage), NextCursor: rows.Next}, nil
}
func (s *service) ListUsers(ctx context.Context, r *v1.ProjectPageRequest) (*v1.UserPage, error) {
	call := state(ctx)
	q, err := gateway.AdminQuery(call.principal, r.ProjectId, "users", r.Limit)
	if err != nil {
		return nil, err
	}
	rows, err := gateway.FetchAdminPage(s.cursors, q, r.Cursor, func(after string, limit int) (admin.Page[admin.ProjectUser, string], error) {
		return s.admin.ListUsers(ctx, call.scope, after, limit)
	})
	if err != nil {
		return nil, err
	}
	return &v1.UserPage{Items: protoItems(rows.Items, userMessage), NextCursor: rows.Next}, nil
}
func (s *service) ListMemberships(ctx context.Context, r *v1.ProjectPageRequest) (*v1.MembershipPage, error) {
	call := state(ctx)
	q, err := gateway.AdminQuery(call.principal, r.ProjectId, "memberships", r.Limit)
	if err != nil {
		return nil, err
	}
	rows, err := gateway.FetchAdminPage(s.cursors, q, r.Cursor, func(after admin.MembershipPosition, limit int) (admin.Page[admin.Membership, admin.MembershipPosition], error) {
		return s.admin.ListMemberships(ctx, call.scope, after, limit)
	})
	if err != nil {
		return nil, err
	}
	return &v1.MembershipPage{Items: protoItems(rows.Items, membershipMessage), NextCursor: rows.Next}, nil
}
func (s *service) ListSessions(ctx context.Context, r *v1.ProjectPageRequest) (*v1.SessionPage, error) {
	call := state(ctx)
	q, err := gateway.AdminQuery(call.principal, r.ProjectId, "sessions", r.Limit)
	if err != nil {
		return nil, err
	}
	rows, err := gateway.FetchAdminPage(s.cursors, q, r.Cursor, func(after string, limit int) (admin.Page[admin.ProjectSession, string], error) {
		return s.admin.ListSessions(ctx, call.scope, after, limit)
	})
	if err != nil {
		return nil, err
	}
	return &v1.SessionPage{Items: protoItems(rows.Items, sessionMessage), NextCursor: rows.Next}, nil
}
func (s *service) ListProjectAudit(ctx context.Context, r *v1.ProjectPageRequest) (*v1.AuditPage, error) {
	call := state(ctx)
	q, err := gateway.AdminQuery(call.principal, r.ProjectId, "project-audit", r.Limit)
	if err != nil {
		return nil, err
	}
	rows, err := gateway.FetchAdminPage(s.cursors, q, r.Cursor, func(after audit.Position, limit int) (admin.Page[admin.AuditEvent, audit.Position], error) {
		return s.admin.ListProjectAudit(ctx, call.scope, after, limit)
	})
	if err != nil {
		return nil, err
	}
	return &v1.AuditPage{Items: protoItems(rows.Items, auditMessage), NextCursor: rows.Next}, nil
}
func (s *service) ListPlatformAudit(ctx context.Context, r *v1.PageRequest) (*v1.AuditPage, error) {
	call := state(ctx)
	q, err := gateway.AdminQuery(call.principal, "", "platform-audit", r.Limit)
	if err != nil {
		return nil, err
	}
	rows, err := gateway.FetchAdminPage(s.cursors, q, r.Cursor, func(after audit.Position, limit int) (admin.Page[admin.AuditEvent, audit.Position], error) {
		return s.admin.ListPlatformAudit(ctx, call.platform, after, limit)
	})
	if err != nil {
		return nil, err
	}
	return &v1.AuditPage{Items: protoItems(rows.Items, auditMessage), NextCursor: rows.Next}, nil
}

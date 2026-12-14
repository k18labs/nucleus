package admin_test

import (
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
)

func TestLegacyListTimestampsUseUTCAndKeepOriginalAuditCursor(t *testing.T) {
	ctx := t.Context()
	db, svc, login, owner, _ := prepareProjectIdentity(t)
	const stamp = "2300-01-02T03:04:05+05:00"
	project := owner.ProjectID()
	inviteProjectUser(t, svc, login, owner, "user@example.test")
	loginProjectUser(t, login, project, "user@example.test")
	execSQL(t, db, "UPDATE users SET created_at=?,verified_at=? WHERE project_id=?", stamp, stamp, project)
	execSQL(t, db, "UPDATE memberships SET created_at=? WHERE project_id=?", stamp, project)
	execSQL(t, db, "UPDATE sessions SET created_at=?,access_expires_at=?,expires_at=?,revoked_at=? WHERE project_id=?", stamp, stamp, stamp, stamp, project)
	for _, id := range []string{"legacy-a", "legacy-b"} {
		execSQL(t, db, `INSERT INTO audit_events(id,project_id,action,target_type,target_id,outcome,request_id,created_at)
            VALUES(?,?,'user.invite','user','test','success','test',?)`, id, project, stamp)
	}
	users, err := svc.ListUsers(ctx, owner, "", 1)
	if err != nil || len(users.Items) != 1 || users.Items[0].VerifiedAt == nil {
		t.Fatalf("user list: %v", err)
	}
	members, err := svc.ListMemberships(ctx, owner, admin.MembershipPosition{}, 1)
	if err != nil || len(members.Items) != 1 {
		t.Fatalf("member list: %v", err)
	}
	sessions, err := svc.ListSessions(ctx, owner, "", 1)
	if err != nil || len(sessions.Items) != 1 || sessions.Items[0].RevokedAt == nil {
		t.Fatalf("session list: %v", err)
	}
	page, err := svc.ListProjectAudit(ctx, owner, audit.Position{}, 1)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "legacy-b" || page.Next.CreatedAtKey != stamp {
		t.Fatalf("audit cursor changed: %+v %v", page.Next, err)
	}
	next, err := svc.ListProjectAudit(ctx, owner, page.Next, 1)
	if err != nil || len(next.Items) != 1 || next.Items[0].ID != "legacy-a" {
		t.Fatalf("wrong second page: %v", err)
	}
	u, m, s := users.Items[0], members.Items[0], sessions.Items[0]
	for _, ts := range []time.Time{u.CreatedAt, *u.VerifiedAt, m.CreatedAt, s.CreatedAt, s.AccessExpiresAt, s.ExpiresAt, *s.RevokedAt, page.Items[0].CreatedAt} {
		if ts.Format(time.RFC3339Nano) != "2300-01-01T22:04:05Z" {
			t.Fatalf("wire timestamp = %v", ts)
		}
	}
}

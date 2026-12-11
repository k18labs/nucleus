package sqlite

import (
	"errors"
	"testing"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

func TestStarterProjectMigrationPreservesReservation(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		assigned   bool
	}{
		{name: "ownerless starter", want: "unowned"},
		{name: "already assigned starter", want: "adopted", assigned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openDatabase(t)
			if err := migrate(ctx, db, migrationPrefix(t, "migrations/000[1-5]_*.sql")); err != nil {
				t.Fatal(err)
			}
			statements := []string{
				"INSERT INTO projects VALUES ('legacy-id', 'starter', 'Starter Project', 'active', '2000-01-01T00:00:00Z')",
				"INSERT INTO projects VALUES ('other-id', 'other', 'Starter Project', 'active', '2000-01-01T00:00:00Z')",
			}
			if tc.assigned {
				statements = append(statements,
					"INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES ('legacy-op', 'op@example.test', 'unused', 'active', 'now')",
					"INSERT INTO roles VALUES ('legacy-id', 'legacy-role', 'legacy-role', '[]', 1)",
					"INSERT INTO memberships VALUES ('legacy-id', 'operator', 'legacy-op', 'legacy-role', 'now')",
				)
			}
			for _, statement := range statements {
				if _, err := db.ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			if err := Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			var state string
			if err := db.QueryRowContext(ctx, "SELECT state FROM starter_project WHERE project_id = 'legacy-id'").Scan(&state); err != nil || state != tc.want {
				t.Fatalf("legacy starter state = %q, want %q: %v", state, tc.want, err)
			}
			var unmarked bool
			if err := db.QueryRowContext(ctx, "SELECT NOT EXISTS (SELECT 1 FROM starter_project WHERE project_id = 'other-id')").Scan(&unmarked); err != nil || !unmarked {
				t.Fatalf("legacy ordinary project unmarked = %v, want true: %v", unmarked, err)
			}
		})
	}
}

func TestStarterProjectMigrationAdoptsCompatibleLegacySeed(t *testing.T) {
	const legacyOwnerPermissions = `[ "user.manage", "record.write", "record.read", "record.delete", "policy.manage", "membership.manage", "collection.read", "collection.create", "audit.read" ]`
	for _, tc := range []struct {
		name        string
		roleID      string
		permissions string
		policyID    string
		effect      string
		expression  string
		conflict    bool
	}{
		{
			name:        "legacy IDs, reordered permission set, and equivalent allow",
			roleID:      "legacy-owner",
			permissions: legacyOwnerPermissions,
			policyID:    "legacy-allow",
			effect:      "allow",
			expression:  `{"op":"not","children":[{"op":"false"}]}`,
		},
		{
			name:        "equivalent allow compares trusted project IDs",
			roleID:      "legacy-owner",
			permissions: legacyOwnerPermissions,
			policyID:    "owner-collection-create",
			effect:      "allow",
			expression:  `{"op":"eq","field":"principal.project_id","compare_field":"record.project_id"}`,
		},
		{
			name:       "allow depends on the acting operator",
			policyID:   "owner-collection-create",
			effect:     "allow",
			expression: `{"op":"eq","field":"principal.id","value":{"kind":"string","string":"operator"}}`,
			conflict:   true,
		},
		{
			name:       "allow compares to a different project ID",
			policyID:   "owner-collection-create",
			effect:     "allow",
			expression: `{"op":"eq","field":"principal.project_id","value":{"kind":"string","string":"different-project"}}`,
			conflict:   true,
		},
		{
			name:        "incompatible role",
			roleID:      "owner",
			permissions: `["audit.read","unrecognized.permission"]`,
			conflict:    true,
		},
		{
			name:       "incompatible policy",
			policyID:   "owner-collection-create",
			effect:     "deny",
			expression: `{"op":"true"}`,
			conflict:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openDatabase(t)
			if err := migrate(ctx, db, migrationPrefix(t, "migrations/000[1-5]_*.sql")); err != nil {
				t.Fatal(err)
			}
			execute := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			execute("INSERT INTO projects VALUES ('legacy-starter', 'starter', 'Starter Project', 'active', '2026-12-09T00:00:00Z')")
			execute("INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES ('operator', 'op@example.test', 'unused', 'active', 'now')")
			if tc.roleID != "" {
				execute("INSERT INTO roles VALUES ('legacy-starter', ?, 'owner', ?, 3)", tc.roleID, tc.permissions)
			}
			if tc.policyID != "" {
				execute("INSERT INTO policies VALUES ('legacy-starter', ?, 'collection', NULL, 'collection.create', ?, ?, 2, 'previously')", tc.policyID, tc.effect, tc.expression)
			}
			// A pre-existing unrelated rule may already own the later seed ID.
			execute(`INSERT INTO policies VALUES('legacy-starter','console-collection-read','record',NULL,'record.read','deny','{"op":"true"}',9,'before')`)
			if err := Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			principal, err := identity.NewPrincipal("operator", identity.PrincipalOperator)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := identity.NewPlatformScopeWithRole(principal, identity.PlatformRoleOperator)
			if err != nil {
				t.Fatal(err)
			}
			project, err := admin.NewService(dbx.New(db, dbx.SQLite), nil).AdoptStarter(ctx, scope, "legacy-starter")
			if tc.conflict {
				if !errors.Is(err, admin.ErrStarterSeedConflict) {
					t.Fatalf("AdoptStarter(incompatible seed) error = %v", err)
				}
				var state string
				var members, events int
				if err := db.QueryRowContext(ctx, `SELECT state, (SELECT count(*) FROM memberships), (SELECT count(*) FROM audit_events)
					FROM starter_project WHERE project_id = 'legacy-starter'`).Scan(&state, &members, &events); err != nil || state != "unowned" || members != 0 || events != 0 {
					t.Fatalf("failed adoption changed the reservation, membership or audit: state=%q members=%d events=%d err=%v", state, members, events, err)
				}
				return
			}
			if err != nil || project.ID != "legacy-starter" {
				t.Fatalf("AdoptStarter(compatible seed) project = %+v, err = %v", project, err)
			}
			var retained int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM policies WHERE id='console-collection-read' AND action='record.read' AND effect='deny' AND version=9 AND created_at='before'`).Scan(&retained); err != nil || retained != 1 {
				t.Fatalf("prior unrelated policy changed: %v", err)
			}
			var assignedRole, retainedPolicy string
			var roleVersion, policyVersion, policies, roles int
			if err := db.QueryRowContext(ctx, `SELECT m.role_id, r.version, p.id, p.version,
				(SELECT count(*) FROM policies WHERE project_id = m.project_id),
				(SELECT count(*) FROM roles WHERE project_id = m.project_id)
				FROM memberships m
				JOIN roles r ON r.project_id = m.project_id AND r.id = m.role_id
				JOIN policies p ON p.project_id = m.project_id AND p.id = ?
				WHERE m.project_id = 'legacy-starter' AND m.principal_id = 'operator'`, tc.policyID).Scan(&assignedRole, &roleVersion, &retainedPolicy, &policyVersion, &policies, &roles); err != nil {
				t.Fatal(err)
			}
			if assignedRole != tc.roleID || roleVersion != 4 || retainedPolicy != tc.policyID || policyVersion != 2 || policies != 4 || roles != 5 {
				t.Fatalf("adoption did not preserve role and policy definitions: role=%q version=%d policy=%q version=%d policies=%d roles=%d", assignedRole, roleVersion, retainedPolicy, policyVersion, policies, roles)
			}
		})
	}
}

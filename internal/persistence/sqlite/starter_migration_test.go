package sqlite

import "testing"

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
				"INSERT INTO projects VALUES ('legacy-id', 'starter', 'Starter Project', 'active', 'previously')",
				"INSERT INTO projects VALUES ('other-id', 'other', 'Starter Project', 'active', 'previously')",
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

package core

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/gateway"
	grpcapi "github.com/k18labs/nucleus/internal/gateway/grpc"
	"github.com/k18labs/nucleus/internal/gateway/rest"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/testauth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type pendingMutation struct {
	name, path, body, unchanged string
	rpc                         func(context.Context) error
}

// The handlers authenticate through the ordinary pool. Only the application
// write uses the separately gated pool on the same WAL database. WaitCount
// proves admission and the preflight password check have already succeeded.
func TestTransportMutationsCheckSessionAfterWaitingForWriter(t *testing.T) {
	f := adminFixture(t)
	ctx := t.Context()
	var file, dbName string
	var seq int
	if err := f.app.db.QueryRow("PRAGMA database_list").Scan(&seq, &dbName, &file); err != nil {
		t.Fatal(err)
	}
	writes, err := sqlite.Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	defer writes.Close()
	writes.SetMaxOpenConns(1)
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := auth.NewService(dbx.New(f.app.db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	writeAuth, err := auth.NewService(dbx.New(writes, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	service := admin.NewService(dbx.New(writes, dbx.SQLite), writeAuth)
	cursors, err := gateway.NewCursors()
	if err != nil {
		t.Fatal(err)
	}
	limiter := gateway.NewCredentialLimiter(time.Now)
	web := rest.New(reader, nil, cursors, limiter, 4096, service, "http://localhost")
	rpc := grpcapi.New(reader, nil, cursors, limiter, 4096, nil, discardLogger(), service, "http://localhost")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Stop()
	go rpc.Serve(listener)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := v1.NewAdminServiceClient(conn)
	operator, err := testauth.AuthenticateOperator(ctx, reader, "operator@example.test", "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	f.token = operator.AccessToken
	project := f.call("POST", "/v1/projects", `{"name":"Race","slug":"race"}`, nil, 201, "")["id"].(string)
	prefix := "/v1/projects/" + project
	f.exec(`UPDATE projects SET slug='starter',created_at='2026-01-01T00:00:00Z' WHERE id='beta'`)
	f.exec(`INSERT INTO starter_project(slot,project_id,state) VALUES(1,'beta','unowned')`)
	f.exec(`INSERT INTO users(project_id,id,email_normalized,password_hash,verified_at,status,created_at) SELECT ?,'target',email_normalized,password_hash,verified_at,status,created_at FROM users WHERE project_id='alpha' AND id='reader'`, project)
	target, err := reader.AuthenticateUser(ctx, project, "reader@example.test", "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,'user','target','developer','2026-01-01T00:00:00Z')`, project)
	grant := &v1.RoleRequest{ProjectId: project, PrincipalType: "user", PrincipalId: "target", RoleName: "auditor"}
	revoke := &v1.RoleRequest{ProjectId: project, PrincipalType: "user", PrincipalId: "target", RoleName: "developer"}
	rows := []pendingMutation{
		{"create", "/v1/projects", `{"name":"Forbidden","slug":"forbidden"}`, `SELECT count(*)=0 FROM projects WHERE slug='forbidden'`, func(ctx context.Context) error {
			_, err := client.CreateProject(ctx, &v1.CreateProjectRequest{Name: "Forbidden", Slug: "forbidden"})
			return err
		}},
		{"adopt", "/v1/projects/beta/adopt-starter", "", `SELECT state='unowned' FROM starter_project WHERE project_id='beta'`, func(ctx context.Context) error {
			_, err := client.AdoptStarter(ctx, &v1.ProjectRequest{ProjectId: "beta"})
			return err
		}},
		{"invite", prefix + "/invitations", `{"email":"absent@example.test"}`, `SELECT count(*)=0 FROM users WHERE email_normalized='absent@example.test'`, func(ctx context.Context) error {
			_, err := client.CreateInvitation(ctx, &v1.InviteRequest{ProjectId: project, Email: "absent@example.test"})
			return err
		}},
		{"disable", prefix + "/users/target/disable", "", `SELECT status='active' FROM users WHERE id='target'`, func(ctx context.Context) error {
			_, err := client.DisableUser(ctx, &v1.UserRequest{ProjectId: project, UserId: "target"})
			return err
		}},
		{"grant", prefix + "/memberships/grant", `{"principal_type":"user","principal_id":"target","role_name":"auditor"}`, `SELECT count(*)=0 FROM memberships WHERE principal_id='target' AND role_id='auditor'`, func(ctx context.Context) error { _, err := client.GrantRole(ctx, grant); return err }},
		{"revoke", prefix + "/memberships/revoke", `{"principal_type":"user","principal_id":"target","role_name":"developer"}`, `SELECT count(*)=1 FROM memberships WHERE principal_id='target' AND role_id='developer'`, func(ctx context.Context) error { _, err := client.RevokeRole(ctx, revoke); return err }},
		{"session", prefix + "/sessions/" + target.SessionID + "/revoke", "", `SELECT revoked_at IS NULL FROM sessions WHERE principal_id='target'`, func(ctx context.Context) error {
			_, err := client.RevokeSession(ctx, &v1.SessionRequest{ProjectId: project, SessionId: target.SessionID})
			return err
		}},
	}
	run := func(t *testing.T, op pendingMutation, network, change string) {
		t.Helper()
		creds, err := testauth.AuthenticateOperator(ctx, reader, "operator@example.test", "a long test password")
		if err != nil {
			t.Fatal(err)
		}
		// Reserve the sole connection through which the mutation can acquire its
		// writer transaction. Authentication and the competing change still run
		// against the real database through the other connection pool.
		writer, err := writes.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		var competing *sql.Tx
		// These changes are already under SQLite's physical WAL writer lock when
		// the request starts. Transport reads see the old committed state.
		updates := map[string]string{
			"disabled":      "UPDATE operators SET status='disabled' WHERE id='operator'",
			"platform-role": "UPDATE operators SET platform_role='auditor' WHERE id='operator'",
			"membership":    "DELETE FROM memberships WHERE principal_id='operator' AND project_id=?",
			"proof":         "UPDATE sessions SET password_verified_at=NULL WHERE id=?",
		}
		if query := updates[change]; query != "" {
			competing, err = f.app.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer competing.Rollback()
			var args []any
			switch change {
			case "disabled":
				t.Cleanup(func() { f.exec("UPDATE operators SET status='active' WHERE id='operator'") })
			case "platform-role":
				t.Cleanup(func() { f.exec("UPDATE operators SET platform_role='operator' WHERE id='operator'") })
			case "membership":
				args = []any{project}
				t.Cleanup(func() {
					f.exec("INSERT OR IGNORE INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,'operator','operator','owner','2026-01-01T00:00:00Z')", project)
				})
			case "proof":
				args = []any{creds.SessionID}
			}
			if _, err = competing.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		before := writes.Stats().WaitCount
		result := make(chan string, 1)
		go func() {
			if network == "grpc" {
				result <- status.Code(op.rpc(grpcBearer(ctx, creds.AccessToken))).String()
				return
			}
			req := httptest.NewRequest("POST", op.path, strings.NewReader(op.body))
			req.Header.Set("Authorization", "Bearer "+creds.AccessToken)
			w := httptest.NewRecorder()
			web.ServeHTTP(w, req)
			result <- fmt.Sprint(w.Code)
		}()
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		for writes.Stats().WaitCount == before {
			select {
			case early := <-result:
				t.Fatalf("request returned %s before entering the mutation", early)
			case <-deadline.C:
				t.Fatal("request did not reach the mutation transaction")
			case <-time.After(time.Millisecond):
			}
		}
		wantHTTP, wantRPC := "401", codes.Unauthenticated
		switch change {
		case "rotation":
			_, err = reader.RefreshOperator(ctx, creds.RefreshToken)
		case "revocation":
			err = reader.LogoutAccess(ctx, creds.ProjectID, creds.AccessToken)
		case "platform-role", "membership", "proof":
			wantHTTP, wantRPC = "403", codes.PermissionDenied
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if competing != nil {
			if err := competing.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		want := wantHTTP
		if network == "grpc" {
			want = wantRPC.String()
		}
		select {
		case got := <-result:
			if got != want {
				t.Fatalf("got %s after %s, want %s", got, change, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mutation did not finish")
		}
		var unchanged bool
		if err := f.app.db.QueryRowContext(ctx, op.unchanged).Scan(&unchanged); err != nil || !unchanged {
			t.Fatalf("sensitive mutation changed state: %v", err)
		}
	}
	for _, op := range rows {
		t.Run(op.name+"/rest-revocation", func(t *testing.T) { run(t, op, "rest", "revocation") })
		t.Run(op.name+"/grpc-rotation", func(t *testing.T) { run(t, op, "grpc", "rotation") })
	}
	for _, tc := range []struct {
		op     int
		change string
	}{{0, "disabled"}, {1, "platform-role"}, {2, "membership"}, {6, "proof"}} {
		t.Run(rows[tc.op].name+"/"+tc.change, func(t *testing.T) { run(t, rows[tc.op], "grpc", tc.change) })
	}
}

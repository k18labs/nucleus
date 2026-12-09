package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway/websocket"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/realtime"
)

const cutoverTestPassword = "a long passphrase for legacy cutover tests"

func TestPopulatedLegacyDeleteUpgradeReopenRefreshesOwnerSnapshotsOverWebSocket(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-cutover.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, migrationFSThrough(t, 15)); err != nil {
		t.Fatal(err)
	}
	closeDB := true
	t.Cleanup(func() {
		if closeDB {
			_ = db.Close()
		}
	})
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	login, err := auth.NewService(db, passwords)
	if err != nil {
		t.Fatal(err)
	}
	bootstrapPath := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := bootstrap.Ensure(ctx, db, bootstrapPath, time.Hour); err != nil {
		t.Fatal(err)
	}
	bootstrapToken, err := os.ReadFile(bootstrapPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := login.EnrollOperator(ctx, string(bootstrapToken), "cutover-owner@example.test", cutoverTestPassword); err != nil {
		t.Fatal(err)
	}
	operatorCredentials, err := login.AuthenticateOperator(ctx, "cutover-owner@example.test", cutoverTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	operatorPrincipal, err := login.ValidateAccess(ctx, operatorCredentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := login.ResolvePlatformScope(ctx, operatorPrincipal)
	if err != nil {
		t.Fatal(err)
	}
	project, err := admin.NewService(db, login).CreateProject(ctx, platform, "Legacy cutover", "legacy-cutover")
	if err != nil {
		t.Fatal(err)
	}
	ownerScope, err := login.ResolveProjectScope(ctx, operatorPrincipal, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	adminService := admin.NewService(db, login)
	invitation, err := adminService.CreateInvitation(ctx, ownerScope, "cutover-other@example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := login.CompleteInvitation(ctx, project.ID, invitation.Token, cutoverTestPassword); err != nil {
		t.Fatal(err)
	}
	if err := adminService.GrantRole(ctx, ownerScope, identity.PrincipalUser, invitation.UserID, "application user"); err != nil {
		t.Fatal(err)
	}
	otherCredentials, err := login.AuthenticateUser(ctx, project.ID, "cutover-other@example.test", cutoverTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	otherPrincipal, err := login.ValidateAccess(ctx, otherCredentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	otherScope, err := login.ResolveProjectScope(ctx, otherPrincipal, project.ID)
	if err != nil {
		t.Fatal(err)
	}

	records := database.NewSQLiteRepository(db)
	collection, err := records.CreateCollection(ctx, ownerScope, "owned", database.CollectionSchema{Fields: map[string]database.Field{
		"owner": {Type: database.FieldTypeString, Required: true}, "label": {Type: database.FieldTypeString, Required: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"eq","field":"record.owner","compare_field":"principal.id"}',1,?)`, project.ID, collection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	create := func(scope identity.ProjectScope, owner, label string) database.Record {
		t.Helper()
		record, createErr := records.CreateRecord(ctx, scope, collection.ID, map[string]json.RawMessage{
			"owner": json.RawMessage(`"` + owner + `"`), "label": json.RawMessage(`"` + label + `"`),
		})
		if createErr != nil {
			t.Fatal(createErr)
		}
		return record
	}
	deletedRow := create(ownerScope, ownerScope.Principal().ID(), "deleted-owned-row")
	createdEvent := legacyLatestEvent(t, db, ownerScope)
	otherRow := create(otherScope, otherScope.Principal().ID(), "other-owner-row")
	otherEvent := legacyLatestEvent(t, db, otherScope)
	_ = create(ownerScope, ownerScope.Principal().ID(), "owner-anchor")
	ownerCursor := legacyLatestEvent(t, db, ownerScope)
	if createdEvent.Sequence+1 != otherEvent.Sequence || otherEvent.Sequence+1 != ownerCursor.Sequence {
		t.Fatalf("unexpected pre-delete event order: target=%d other=%d anchor=%d", createdEvent.Sequence, otherEvent.Sequence, ownerCursor.Sequence)
	}
	deleteTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deleteTx.ExecContext(ctx, `DELETE FROM records WHERE project_id=? AND collection_id=? AND id=? AND version=?`, project.ID, collection.ID, deletedRow.ID, deletedRow.Version); err != nil {
		_ = deleteTx.Rollback()
		t.Fatal(err)
	}
	if err := outbox.AppendRecordTx(ctx, deleteTx, ownerScope, collection.ID, deletedRow.ID, outbox.EventRecordDeleted, deletedRow.Version); err != nil {
		_ = deleteTx.Rollback()
		t.Fatal(err)
	}
	if err := deleteTx.Commit(); err != nil {
		t.Fatal(err)
	}
	deleteEvent := legacyLatestEvent(t, db, ownerScope)

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("upgrade populated legacy database after reopen: %v", err)
	}
	var cutover int64
	if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_legacy_delete_cutover WHERE project_id=?`, project.ID).Scan(&cutover); err != nil {
		t.Fatal(err)
	}
	if cutover != deleteEvent.Sequence {
		t.Fatalf("cutover=%d, want highest pre-tombstone delete sequence %d", cutover, deleteEvent.Sequence)
	}

	login, err = auth.NewService(db, passwords)
	if err != nil {
		t.Fatal(err)
	}
	ownerCredentials, err := login.AuthenticateOperator(ctx, "cutover-owner@example.test", cutoverTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	operatorPrincipal, err = login.ValidateAccess(ctx, ownerCredentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	ownerScope, err = login.ResolveProjectScope(ctx, operatorPrincipal, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	otherCredentials, err = login.AuthenticateUser(ctx, project.ID, "cutover-other@example.test", cutoverTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	otherPrincipal, err = login.ValidateAccess(ctx, otherCredentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	otherScope, err = login.ResolveProjectScope(ctx, otherPrincipal, project.ID)
	if err != nil {
		t.Fatal(err)
	}

	data := database.NewService(database.NewSQLiteRepository(db), policy.NewSQLiteRepository(db))
	if err := data.AuthorizeCollectionResync(ctx, ownerScope, collection.ID); err != nil {
		t.Fatalf("owner cannot refresh current collection snapshot: %v", err)
	}
	if err := data.AuthorizeCollectionResync(ctx, otherScope, collection.ID); err != nil {
		t.Fatalf("unrelated owner cannot refresh current collection snapshot: %v", err)
	}
	tickets, err := realtime.NewTickets(login, realtime.TicketConfig{TTL: 30 * time.Second, GlobalLimit: 8, PerSessionLimit: 2})
	if err != nil {
		t.Fatal(err)
	}
	cfg := realtime.DefaultConfig()
	cfg.PollInterval = 10 * time.Millisecond
	cfg.IdentityCheckInterval = time.Minute
	hub, err := realtime.NewHub(login, data, outbox.NewSQLiteRepository(db), projects.NewSQLiteRepository(db), tickets, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	go func() { _ = hub.Run(runCtx) }()
	handler, err := websocket.New(tickets, hub, "https://cutover.example.test", 16<<10, 32)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	defer func() { _ = handler.Close(context.Background()) }()
	connect := func(token string) *ws.Conn {
		t.Helper()
		ticket, issueErr := tickets.Issue(ctx, token, project.ID)
		if issueErr != nil {
			t.Fatal(issueErr)
		}
		conn, _, dialErr := ws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), &ws.DialOptions{
			HTTPHeader:   http.Header{"Origin": []string{"https://cutover.example.test"}},
			Subprotocols: []string{"nucleus.v1", "nucleus.auth." + ticket.Value},
		})
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		return conn
	}
	ownerConn := connect(ownerCredentials.AccessToken)
	otherConn := connect(otherCredentials.AccessToken)
	defer ownerConn.Close(ws.StatusNormalClosure, "test complete")
	defer otherConn.Close(ws.StatusNormalClosure, "test complete")
	subscribe := func(conn *ws.Conn, requestID, subscriptionID string, scope identity.ProjectScope, cursor string) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"type": "subscribe", "request_id": requestID, "subscription_id": subscriptionID, "collection_id": collection.ID, "cursor": cursor})
		if err := conn.Write(ctx, ws.MessageText, body); err != nil {
			t.Fatal(err)
		}
		frame := readCutoverFrame(t, conn, 5*time.Second)
		if frame["type"] != "subscribed" || frame["event_id"] != cursor {
			t.Fatalf("pre-cutover valid cursor was not accepted for %s (scope principal %s): %v", requestID, scope.Principal().ID(), frame)
		}
		return frame
	}
	subscribe(ownerConn, "owner-old-cursor", "owner-sub", ownerScope, ownerCursor.EventID)
	subscribe(otherConn, "other-old-cursor", "other-sub", otherScope, otherEvent.EventID)
	for name, conn := range map[string]*ws.Conn{"row-owner": ownerConn, "unrelated-owner": otherConn} {
		cue := readCutoverFrame(t, conn, 5*time.Second)
		if cue["type"] != "resync_required" || cue["event_id"] != nil || cue["sequence"] != nil || cue["resource_id"] != nil || cue["collection_id"] != nil {
			t.Fatalf("%s got row-specific legacy delete activity instead of generic migration cue: %v", name, cue)
		}
	}

	rows, _, _, _, err := data.ListRecords(ctx, ownerScope, collection.ID, nil, time.Time{}, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == deletedRow.ID {
			t.Fatalf("owner snapshot still contains pre-upgrade deleted row %q", row.ID)
		}
	}
	otherRows, _, _, _, err := data.ListRecords(ctx, otherScope, collection.ID, nil, time.Time{}, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(otherRows) != 1 || otherRows[0].ID != otherRow.ID {
		t.Fatalf("unrelated owner's refreshed snapshot = %+v, want only own row %q", otherRows, otherRow.ID)
	}

	postCutoverRecord, err := database.NewSQLiteRepository(db).CreateRecord(ctx, ownerScope, collection.ID, map[string]json.RawMessage{
		"owner": json.RawMessage(`"` + ownerScope.Principal().ID() + `"`), "label": json.RawMessage(`"post-cutover"`),
	})
	if err != nil {
		t.Fatal(err)
	}
	postCutoverEvent := legacyLatestEvent(t, db, ownerScope)
	freshConn := connect(ownerCredentials.AccessToken)
	defer freshConn.Close(ws.StatusNormalClosure, "test complete")
	subscribe(freshConn, "fresh-cutover-cursor", "fresh-sub", ownerScope, postCutoverEvent.EventID)
	_ = postCutoverRecord
	if frame, err := readCutoverFrameMaybe(freshConn, 30*time.Millisecond); err == nil {
		t.Fatalf("post-cutover subscription received an unnecessary legacy cue: %v", frame)
	}
}

func legacyLatestEvent(t *testing.T, db *sql.DB, scope identity.ProjectScope) outbox.Event {
	t.Helper()
	var event outbox.Event
	var eventType, createdAt string
	err := db.QueryRowContext(t.Context(), `SELECT project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at FROM outbox WHERE project_id=? ORDER BY sequence DESC LIMIT 1`, scope.ProjectID()).Scan(&event.ProjectID, &event.Sequence, &event.EventID, &eventType, &event.CollectionID, &event.ResourceID, &event.Version, &createdAt)
	if err != nil {
		t.Fatalf("read latest legacy event: %v", err)
	}
	event.Type = outbox.EventType(eventType)
	event.CreatedAt, _ = time.Parse("2006-01-02T15:04:05.000000000Z", createdAt)
	return event
}

func readCutoverFrame(t *testing.T, conn *ws.Conn, timeout time.Duration) map[string]any {
	t.Helper()
	frame, err := readCutoverFrameMaybe(conn, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func readCutoverFrameMaybe(conn *ws.Conn, timeout time.Duration) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, body, err := conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	var frame map[string]any
	if err := json.Unmarshal(body, &frame); err != nil {
		return nil, err
	}
	return frame, nil
}

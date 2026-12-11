package sqlite

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/realtime"
)

const cutoverTestPassword = "a long passphrase for legacy cutover tests"

// legacyOperatorSession creates only the fixture session needed to exercise
// historical schema upgrades. Authentication and MFA are tested separately
// against the current schema; this v15 fixture intentionally predates the
// operator login challenge table.
func legacyOperatorSession(ctx context.Context, db *sql.DB, email string) (auth.Credentials, error) {
	var operatorID string
	if err := db.QueryRowContext(ctx, `SELECT id FROM operators WHERE normalized_email=? AND status='active'`, email).Scan(&operatorID); err != nil {
		return auth.Credentials{}, err
	}
	principal, err := identity.NewPrincipal(operatorID, identity.PrincipalOperator)
	if err != nil {
		return auth.Credentials{}, err
	}
	var access, refresh, id, family [32]byte
	if _, err := rand.Read(access[:]); err != nil {
		return auth.Credentials{}, err
	}
	if _, err := rand.Read(refresh[:]); err != nil {
		return auth.Credentials{}, err
	}
	if _, err := rand.Read(id[:]); err != nil {
		return auth.Credentials{}, err
	}
	if _, err := rand.Read(family[:]); err != nil {
		return auth.Credentials{}, err
	}
	accessToken, refreshToken := base64.RawURLEncoding.EncodeToString(access[:]), base64.RawURLEncoding.EncodeToString(refresh[:])
	accessHash, refreshHash := sha256.Sum256([]byte(accessToken)), sha256.Sum256([]byte(refreshToken))
	now := time.Now().UTC()
	format := "2006-01-02T15:04:05.000000000Z"
	expires := now.Add(time.Hour)
	sessionID, familyID := fmt.Sprintf("legacy-%x", id[:]), fmt.Sprintf("legacy-%x", family[:])
	_, err = db.ExecContext(ctx, `INSERT INTO sessions(id,family_id,principal_type,principal_id,project_id,access_hash,refresh_hash,access_expires_at,expires_at,created_at) VALUES(?,?,'operator',?,NULL,?,?,?,?,?)`, sessionID, familyID, operatorID, accessHash[:], refreshHash[:], expires.Format(format), expires.Format(format), now.Format(format))
	if err != nil {
		return auth.Credentials{}, err
	}
	return auth.Credentials{SessionID: sessionID, FamilyID: familyID, Principal: principal, AccessToken: accessToken, RefreshToken: refreshToken, AccessExpiresAt: expires, ExpiresAt: expires}, nil
}

func legacyUserSession(ctx context.Context, db *sql.DB, projectID, email string) (auth.Credentials, error) {
	var userID string
	if err := db.QueryRowContext(ctx, `SELECT id FROM users WHERE project_id=? AND email_normalized=? AND status='active' AND verified_at IS NOT NULL`, projectID, email).Scan(&userID); err != nil {
		return auth.Credentials{}, err
	}
	principal, err := identity.NewPrincipal(userID, identity.PrincipalUser)
	if err != nil {
		return auth.Credentials{}, err
	}
	var access, refresh, id, family [32]byte
	if _, err := rand.Read(access[:]); err != nil {
		return auth.Credentials{}, err
	}
	if _, err := rand.Read(refresh[:]); err != nil {
		return auth.Credentials{}, err
	}
	if _, err := rand.Read(id[:]); err != nil {
		return auth.Credentials{}, err
	}
	if _, err := rand.Read(family[:]); err != nil {
		return auth.Credentials{}, err
	}
	accessToken, refreshToken := base64.RawURLEncoding.EncodeToString(access[:]), base64.RawURLEncoding.EncodeToString(refresh[:])
	accessHash, refreshHash := sha256.Sum256([]byte(accessToken)), sha256.Sum256([]byte(refreshToken))
	now := time.Now().UTC()
	format := "2006-01-02T15:04:05.000000000Z"
	expires := now.Add(time.Hour)
	sessionID, familyID := fmt.Sprintf("legacy-%x", id[:]), fmt.Sprintf("legacy-%x", family[:])
	_, err = db.ExecContext(ctx, `INSERT INTO sessions(id,family_id,principal_type,principal_id,project_id,access_hash,refresh_hash,access_expires_at,expires_at,created_at) VALUES(?,?,'user',?,?,?,?,?,?,?)`, sessionID, familyID, userID, projectID, accessHash[:], refreshHash[:], expires.Format(format), expires.Format(format), now.Format(format))
	if err != nil {
		return auth.Credentials{}, err
	}
	return auth.Credentials{SessionID: sessionID, FamilyID: familyID, Principal: principal, ProjectID: projectID, AccessToken: accessToken, RefreshToken: refreshToken, AccessExpiresAt: expires, ExpiresAt: expires}, nil
}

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
	login, err := auth.NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	bootstrapPath := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := bootstrap.Ensure(ctx, dbx.New(db, dbx.SQLite), bootstrapPath, time.Hour); err != nil {
		t.Fatal(err)
	}
	bootstrapToken, err := os.ReadFile(bootstrapPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := login.EnrollOperator(ctx, string(bootstrapToken), "cutover-owner@example.test", cutoverTestPassword); err != nil {
		t.Fatal(err)
	}
	operatorCredentials, err := legacyOperatorSession(ctx, db, "cutover-owner@example.test")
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
	project, err := admin.NewService(dbx.New(db, dbx.SQLite), login).CreateProject(ctx, platform, "Legacy cutover", "legacy-cutover")
	if err != nil {
		t.Fatal(err)
	}
	ownerScope, err := login.ResolveProjectScope(ctx, operatorPrincipal, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	adminService := admin.NewService(dbx.New(db, dbx.SQLite), login)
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
	otherCredentials, err := legacyUserSession(ctx, db, project.ID, "cutover-other@example.test")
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

	records := database.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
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
	deleteTx, err := dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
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
	if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id=?`, project.ID).Scan(&cutover); err != nil {
		t.Fatal(err)
	}
	if cutover != deleteEvent.Sequence {
		t.Fatalf("checkpoint=%d, want migration-time project head %d", cutover, deleteEvent.Sequence)
	}

	login, err = auth.NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	ownerCredentials, err := legacyOperatorSession(ctx, db, "cutover-owner@example.test")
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
	otherCredentials, err = legacyUserSession(ctx, db, project.ID, "cutover-other@example.test")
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

	data := database.NewService(database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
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
	hub, err := realtime.NewHub(login, data, outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), projects.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), tickets, cfg, nil)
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

	postCutoverRecord, err := database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)).CreateRecord(ctx, ownerScope, collection.ID, map[string]json.RawMessage{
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

func TestPopulatedUpgradeWebSocketTraceDoesNotRevealPrivateUpdateVersusDelete(t *testing.T) {
	buildTrace := func(t *testing.T, privateEvent outbox.EventType, staged bool) []map[string]any {
		t.Helper()
		ctx := context.Background()
		path := filepath.Join(t.TempDir(), "paired-history.db")
		db, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if err := migrate(ctx, db, migrationFSThrough(t, 15)); err != nil {
			t.Fatalf("create pre-tombstone schema: %v", err)
		}
		passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
		if err != nil {
			t.Fatal(err)
		}
		login, err := auth.NewService(dbx.New(db, dbx.SQLite), passwords)
		if err != nil {
			t.Fatal(err)
		}
		bootstrapPath := filepath.Join(t.TempDir(), "bootstrap.token")
		if _, err := bootstrap.Ensure(ctx, dbx.New(db, dbx.SQLite), bootstrapPath, time.Hour); err != nil {
			t.Fatal(err)
		}
		bootstrapToken, err := os.ReadFile(bootstrapPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := login.EnrollOperator(ctx, string(bootstrapToken), "paired-owner@example.test", cutoverTestPassword); err != nil {
			t.Fatal(err)
		}
		ownerCredentials, err := legacyOperatorSession(ctx, db, "paired-owner@example.test")
		if err != nil {
			t.Fatal(err)
		}
		ownerPrincipal, err := login.ValidateAccess(ctx, ownerCredentials.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		platform, err := login.ResolvePlatformScope(ctx, ownerPrincipal)
		if err != nil {
			t.Fatal(err)
		}
		project, err := admin.NewService(dbx.New(db, dbx.SQLite), login).CreateProject(ctx, platform, "Paired history", "paired-history")
		if err != nil {
			t.Fatal(err)
		}
		ownerScope, err := login.ResolveProjectScope(ctx, ownerPrincipal, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		adminService := admin.NewService(dbx.New(db, dbx.SQLite), login)
		invitation, err := adminService.CreateInvitation(ctx, ownerScope, "paired-viewer@example.test")
		if err != nil {
			t.Fatal(err)
		}
		if err := login.CompleteInvitation(ctx, project.ID, invitation.Token, cutoverTestPassword); err != nil {
			t.Fatal(err)
		}
		if err := adminService.GrantRole(ctx, ownerScope, identity.PrincipalUser, invitation.UserID, "application user"); err != nil {
			t.Fatal(err)
		}
		viewerCredentials, err := legacyUserSession(ctx, db, project.ID, "paired-viewer@example.test")
		if err != nil {
			t.Fatal(err)
		}
		viewerPrincipal, err := login.ValidateAccess(ctx, viewerCredentials.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		viewerScope, err := login.ResolveProjectScope(ctx, viewerPrincipal, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		records := database.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
		collection, err := records.CreateCollection(ctx, ownerScope, "paired-items", database.CollectionSchema{Fields: map[string]database.Field{
			"owner": {Type: database.FieldTypeString, Required: true}, "label": {Type: database.FieldTypeString, Required: true},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE collections SET id='paired-items' WHERE project_id=? AND id=?`, project.ID, collection.ID); err != nil {
			t.Fatal(err)
		}
		collection.ID = "paired-items"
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
		cursorRow := create(viewerScope, viewerPrincipal.Principal().ID(), "visible-cursor")
		cursorEvent := legacyLatestEvent(t, db, ownerScope)
		const sharedCursor = "11111111-1111-4111-8111-111111111111"
		if _, err := db.ExecContext(ctx, `UPDATE outbox SET event_id=? WHERE project_id=? AND sequence=1`, sharedCursor, project.ID); err != nil {
			t.Fatal(err)
		}
		if cursorEvent.Sequence != 1 || cursorRow.ID == "" {
			t.Fatalf("paired history cursor sequence=%d row=%s, want visible sequence 1", cursorEvent.Sequence, cursorRow.ID)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO records(project_id,collection_id,id,data_json,version,created_at,updated_at) VALUES(?,?, 'private-row', ?,1,'2000-01-01T00:00:00.000000000Z','2000-01-01T00:00:00.000000000Z')`, project.ID, collection.ID, `{"owner":"`+ownerPrincipal.Principal().ID()+`","label":"private"}`); err != nil {
			t.Fatal(err)
		}
		tx, err := dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		version := int64(2)
		if privateEvent == outbox.EventRecordUpdated {
			if _, err := tx.ExecContext(ctx, `UPDATE records SET data_json=?,version=2 WHERE project_id=? AND collection_id=? AND id='private-row'`, `{"owner":"`+ownerPrincipal.Principal().ID()+`","label":"private updated"}`, project.ID, collection.ID); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		} else {
			version = 1
			if _, err := tx.ExecContext(ctx, `DELETE FROM records WHERE project_id=? AND collection_id=? AND id='private-row'`, project.ID, collection.ID); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if err := outbox.AppendRecordTx(ctx, tx, ownerScope, collection.ID, "private-row", privateEvent, version); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		_ = create(viewerScope, viewerPrincipal.Principal().ID(), "visible-before-cutover")
		if _, err := db.ExecContext(ctx, `UPDATE outbox SET created_at='2000-01-01T00:00:00.000000000Z' WHERE project_id=?`, project.ID); err != nil {
			t.Fatal(err)
		}
		if staged {
			if err := migrate(ctx, db, migrationFSThrough(t, 16)); err != nil {
				t.Fatalf("stage populated schema-15 database at schema 16: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
		}
		defer db.Close()
		if err := Migrate(ctx, db); err != nil {
			t.Fatalf("complete schema-16 to current upgrade: %v", err)
		}
		var checkpoint int64
		if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id=?`, project.ID).Scan(&checkpoint); err != nil || checkpoint != 3 {
			t.Fatalf("staged history checkpoint=%d err=%v, want pre-0016 head 3", checkpoint, err)
		}

		login, err = auth.NewService(dbx.New(db, dbx.SQLite), passwords)
		if err != nil {
			t.Fatal(err)
		}
		tickets, err := realtime.NewTickets(login, realtime.TicketConfig{TTL: 30 * time.Second, GlobalLimit: 8, PerSessionLimit: 2})
		if err != nil {
			t.Fatal(err)
		}
		cfg := realtime.DefaultConfig()
		cfg.PollInterval = 10 * time.Millisecond
		cfg.IdentityCheckInterval = time.Minute
		// Preserve the fixed year-2000 events for this migration replay test.
		cfg.Retention = 100 * 365 * 24 * time.Hour
		hub, err := realtime.NewHub(login, database.NewService(database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite))), outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), projects.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), tickets, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancelRun := context.WithCancel(ctx)
		defer cancelRun()
		go func() { _ = hub.Run(runCtx) }()
		handler, err := websocket.New(tickets, hub, "https://paired.example.test", 16<<10, 32)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(handler)
		defer server.Close()
		defer func() { _ = handler.Close(context.Background()) }()
		ticket, err := tickets.Issue(ctx, viewerCredentials.AccessToken, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		conn, _, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), &ws.DialOptions{
			HTTPHeader:   http.Header{"Origin": []string{"https://paired.example.test"}},
			Subprotocols: []string{"nucleus.v1", "nucleus.auth." + ticket.Value},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ws.StatusNormalClosure, "test complete")
		request, _ := json.Marshal(map[string]string{"type": "subscribe", "request_id": "same-request", "subscription_id": "same-subscription", "collection_id": collection.ID, "cursor": sharedCursor})
		if err := conn.Write(ctx, ws.MessageText, request); err != nil {
			t.Fatal(err)
		}
		ack := readCutoverFrame(t, conn, 5*time.Second)
		cue := readCutoverFrame(t, conn, 5*time.Second)
		if ack["type"] != "subscribed" || ack["event_id"] != sharedCursor || ack["sequence"] != float64(1) {
			t.Fatalf("staged upgrade cursor acknowledgement: %v", ack)
		}
		if cue["type"] != "resync_required" || cue["event_id"] != nil || cue["sequence"] != nil || cue["resource_id"] != nil || cue["collection_id"] != nil {
			t.Fatalf("staged upgrade cue exposed hidden event data: %v", cue)
		}
		tx, err = dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		postData := `{"owner":"` + viewerPrincipal.Principal().ID() + `","label":"visible-after-epoch"}`
		if _, err := tx.ExecContext(ctx, `INSERT INTO records(project_id,collection_id,id,data_json,version,created_at,updated_at) VALUES(?,?,'visible-after',?,1,'2026-12-09T00:00:00.000000000Z','2026-12-09T00:00:00.000000000Z')`, project.ID, collection.ID, postData); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := outbox.AppendRecordTx(ctx, tx, ownerScope, collection.ID, "visible-after", outbox.EventRecordCreated, 1); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		const sharedPostID = "44444444-4444-4444-8444-444444444444"
		if _, err := tx.ExecContext(ctx, `UPDATE outbox SET event_id=? WHERE project_id=? AND sequence=4`, sharedPostID, project.ID); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outbox_sequence SET last_event_id=? WHERE project_id=?`, sharedPostID, project.ID); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		postFrame := readCutoverFrame(t, conn, 5*time.Second)
		if postFrame["type"] != "event" || postFrame["event_type"] != string(outbox.EventRecordCreated) || postFrame["event_id"] != sharedPostID || postFrame["sequence"] != float64(4) || postFrame["collection_id"] != collection.ID || postFrame["resource_id"] != "visible-after" {
			t.Fatalf("post-epoch shared visible event frame: %v", postFrame)
		}
		return []map[string]any{ack, cue, postFrame}
	}

	for _, upgrade := range []struct {
		name   string
		staged bool
	}{{name: "direct-15-to-current"}, {name: "staged-15-through-16", staged: true}} {
		t.Run(upgrade.name, func(t *testing.T) {
			updateTrace := buildTrace(t, outbox.EventRecordUpdated, upgrade.staged)
			deleteTrace := buildTrace(t, outbox.EventRecordDeleted, upgrade.staged)
			if !reflect.DeepEqual(updateTrace, deleteTrace) {
				t.Fatalf("decoded peer frames differ between private update and delete histories:\nupdate: %v\ndelete: %v", updateTrace, deleteTrace)
			}
		})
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

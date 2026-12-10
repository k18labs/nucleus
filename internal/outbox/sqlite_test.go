package outbox_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
)

func fixture(t *testing.T) (*sql.DB, database.Repository, outbox.Repository, identity.ProjectScope, identity.ProjectScope) {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	wrapped := dbx.New(db, dbx.SQLite)
	records, events, first, second := seedOutboxFixture(t, wrapped)
	return db, records, events, first, second
}

func seedOutboxFixture(t *testing.T, db *dbx.DB) (database.Repository, outbox.Repository, identity.ProjectScope, identity.ProjectScope) {
	t.Helper()
	principal, err := identity.NewPrincipal("00000000-0000-4000-8000-000000000010", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	makeScope := func(id, slug string) identity.ProjectScope {
		if _, err := db.ExecContext(t.Context(), "INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)", id, slug, slug, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		scope, err := identity.NewProjectScope(principal, id, "role", nil)
		if err != nil {
			t.Fatal(err)
		}
		return scope
	}
	first := makeScope("00000000-0000-4000-8000-000000000101", "project-a")
	second := makeScope("00000000-0000-4000-8000-000000000102", "project-b")
	return database.NewSQLiteRepository(db), outbox.NewSQLiteRepository(db), first, second
}

func runOutboxTest(t *testing.T, test func(*testing.T, *sql.DB, *dbx.DB, database.Repository, outbox.Repository, identity.ProjectScope, identity.ProjectScope)) {
	t.Helper()
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		db := dbx.New(pool, dialect)
		records, events, first, second := seedOutboxFixture(t, db)
		test(t, pool, db, records, events, first, second)
	})
}

func collection(t *testing.T, repo database.Repository, scope identity.ProjectScope) database.Collection {
	t.Helper()
	c, err := repo.CreateCollection(t.Context(), scope, "items", database.CollectionSchema{Fields: map[string]database.Field{"title": {Type: database.FieldTypeString, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func createRecord(t *testing.T, repo database.Repository, scope identity.ProjectScope, collectionID, title string) database.Record {
	t.Helper()
	r, err := repo.CreateRecord(t.Context(), scope, collectionID, map[string]json.RawMessage{"title": json.RawMessage(`"` + title + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRecordMutationWritesExactlyOneOutboxEvent(t *testing.T) {
	db, records, events, scope, _ := fixture(t)
	c := collection(t, records, scope)
	r := createRecord(t, records, scope, c.ID, "first")
	updated, err := records.UpdateRecord(t.Context(), scope, c.ID, r.ID, r.Version, map[string]json.RawMessage{"title": json.RawMessage(`"second"`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := records.DeleteRecord(t.Context(), scope, c.ID, r.ID, updated.Version); err != nil {
		t.Fatal(err)
	}
	items, err := events.ListAfter(t.Context(), scope, 0, 10)
	if err != nil || len(items) != 3 {
		t.Fatalf("ListAfter = %d events, %v; want exactly 3", len(items), err)
	}
	wantTypes := []outbox.EventType{outbox.EventRecordCreated, outbox.EventRecordUpdated, outbox.EventRecordDeleted}
	for i, event := range items {
		if event.Sequence != int64(i+1) || event.ProjectID != scope.ProjectID() || event.CollectionID != c.ID || event.ResourceID != r.ID || event.Type != wantTypes[i] {
			t.Errorf("event %d = %+v", i, event)
		}
		if event.Type == outbox.EventRecordDeleted && event.Version != updated.Version {
			t.Errorf("delete version = %d, want prior version %d", event.Version, updated.Version)
		}
		if event.EventID == "" || event.CreatedAt.IsZero() || event.CreatedAt.Location() != time.UTC {
			t.Errorf("event metadata missing: %+v", event)
		}
	}
	var recordJSON string
	if err := db.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_master WHERE type='table' AND name='outbox'`).Scan(&recordJSON); err != nil {
		t.Fatal(err)
	}
	if containsAny(recordJSON, "data_json", "payload_json", "access_token") {
		t.Fatalf("outbox schema must not store record payload or credentials: %s", recordJSON)
	}
}

func TestRecordMutationRollsBackWhenOutboxAppendFails(t *testing.T) {
	db, records, events, scope, _ := fixture(t)
	c := collection(t, records, scope)
	r := createRecord(t, records, scope, c.ID, "first")
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER reject_outbox BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT,'injected outbox failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := records.CreateRecord(t.Context(), scope, c.ID, map[string]json.RawMessage{"title": json.RawMessage(`"create"`)}); err == nil {
		t.Fatal("CreateRecord succeeded with outbox insertion failure")
	}
	if _, err := records.UpdateRecord(t.Context(), scope, c.ID, r.ID, r.Version, map[string]json.RawMessage{"title": json.RawMessage(`"update"`)}); err == nil {
		t.Fatal("UpdateRecord succeeded with outbox insertion failure")
	}
	if err := records.DeleteRecord(t.Context(), scope, c.ID, r.ID, r.Version); err == nil {
		t.Fatal("DeleteRecord succeeded with outbox insertion failure")
	}
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM records WHERE project_id=? AND collection_id=?`, scope.ProjectID(), c.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("records after failed mutations = %d, %v; want original only", count, err)
	}
	stored, err := records.GetRecord(t.Context(), scope, c.ID, r.ID)
	if err != nil || stored.Version != r.Version || string(stored.Data["title"]) != `"first"` {
		t.Fatalf("record after failed mutations = %+v, %v", stored, err)
	}
	items, err := events.ListAfter(t.Context(), scope, 0, 10)
	if err != nil || len(items) != 1 || items[0].Type != outbox.EventRecordCreated {
		t.Fatalf("outbox after failed mutations = %+v, %v", items, err)
	}
}

func TestRecordDeleteRollsBackEventWhenTombstoneWriteFails(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, db *dbx.DB, records database.Repository, events outbox.Repository, scope, _ identity.ProjectScope) {
		ctx := t.Context()
		c := collection(t, records, scope)
		r := createRecord(t, records, scope, c.ID, "original")
		// A view with no mutation support fails only after the delete path
		// has allocated and written its event inside the transaction.
		if _, err := db.ExecContext(ctx, "ALTER TABLE record_tombstones RENAME TO hidden_tombstones"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `CREATE VIEW record_tombstones AS SELECT * FROM hidden_tombstones WHERE FALSE UNION ALL SELECT * FROM hidden_tombstones WHERE FALSE`); err != nil {
			t.Fatal(err)
		}
		if err := records.DeleteRecord(ctx, scope, c.ID, r.ID, r.Version); err == nil {
			t.Fatal("deleted a record even though its tombstone could not be written")
		}
		if retained, err := records.GetRecord(ctx, scope, c.ID, r.ID); err != nil || retained.Version != r.Version {
			t.Fatalf("record after tombstone write failure = %+v, %v", retained, err)
		}
		if _, seq, ok, err := events.Watermark(ctx, scope); err != nil || !ok || seq != 1 {
			t.Fatalf("watermark after tombstone write failure = %d, %v, %v", seq, ok, err)
		}
		after := createRecord(t, records, scope, c.ID, "next")
		if page, err := events.ListAfter(ctx, scope, 1, 10); err != nil || len(page) != 1 || page[0].Sequence != 2 || page[0].ResourceID != after.ID {
			t.Fatalf("outbox after failed delete and committed create = %+v, %v", page, err)
		}
	})
}

func TestOutboxSequenceIsProjectScopedAndOrdered(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, _ *dbx.DB, records database.Repository, events outbox.Repository, a, b identity.ProjectScope) {
		ca, cb := collection(t, records, a), collection(t, records, b)
		ra1 := createRecord(t, records, a, ca.ID, "a1")
		rb1 := createRecord(t, records, b, cb.ID, "b1")
		ra2 := createRecord(t, records, a, ca.ID, "a2")
		aEvents, err := events.ListAfter(t.Context(), a, 0, 1)
		if err != nil || len(aEvents) != 1 || aEvents[0].ResourceID != ra1.ID || aEvents[0].Sequence != 1 {
			t.Fatalf("first project A page = %+v, %v", aEvents, err)
		}
		aEvents, err = events.ListAfter(t.Context(), a, aEvents[0].Sequence, 10)
		if err != nil || len(aEvents) != 1 || aEvents[0].ResourceID != ra2.ID || aEvents[0].Sequence != 2 {
			t.Fatalf("second project A page = %+v, %v", aEvents, err)
		}
		bEvents, err := events.ListAfter(t.Context(), b, 0, 10)
		if err != nil || len(bEvents) != 1 || bEvents[0].ResourceID != rb1.ID || bEvents[0].Sequence != 1 {
			t.Fatalf("project B page = %+v, %v", bEvents, err)
		}
		if sequence, err := events.FindSequence(t.Context(), b, aEvents[0].EventID); !errors.Is(err, outbox.ErrNotFound) || sequence != 0 {
			t.Fatalf("cross-project event cursor = %d, %v; want not found", sequence, err)
		}
		if _, err := events.ListAfter(t.Context(), identity.ProjectScope{}, 0, 1); !errors.Is(err, outbox.ErrInvalid) {
			t.Fatalf("empty scope ListAfter = %v; want invalid", err)
		}
	})
}

func TestOutboxConcurrentMutationsAllocateContiguousSequences(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, _ *dbx.DB, records database.Repository, events outbox.Repository, scope, _ identity.ProjectScope) {
		c := collection(t, records, scope)
		const writers = 8
		errs := make(chan error, writers)
		for i := 0; i < writers; i++ {
			go func() {
				_, err := records.CreateRecord(t.Context(), scope, c.ID, map[string]json.RawMessage{"title": json.RawMessage(`"item"`)})
				errs <- err
			}()
		}
		for i := 0; i < writers; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("concurrent record create: %v", err)
			}
		}
		items, err := events.ListAfter(t.Context(), scope, 0, writers)
		if err != nil || len(items) != writers {
			t.Fatalf("ListAfter = %d events, %v; want %d", len(items), err, writers)
		}
		for i, event := range items {
			if event.Sequence != int64(i+1) {
				t.Fatalf("event %d has sequence %d; want %d", i, event.Sequence, i+1)
			}
		}
	})
}

func TestOutboxCursorLookupAndMissingCursor(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, _ *dbx.DB, records database.Repository, events outbox.Repository, scope, _ identity.ProjectScope) {
		c := collection(t, records, scope)
		r := createRecord(t, records, scope, c.ID, "first")
		latest, ok, err := events.Latest(t.Context(), scope)
		if err != nil || !ok || latest.ResourceID != r.ID {
			t.Fatalf("Latest = %+v, %v, %v", latest, ok, err)
		}
		sequence, err := events.FindSequence(t.Context(), scope, latest.EventID)
		if err != nil || sequence != latest.Sequence {
			t.Fatalf("FindSequence = %d, %v; want %d", sequence, err, latest.Sequence)
		}
		if _, err := events.FindSequence(t.Context(), scope, "not-an-event"); !errors.Is(err, outbox.ErrNotFound) {
			t.Fatalf("missing cursor error = %v, want ErrNotFound", err)
		}
		if earliest, err := events.EarliestSequence(t.Context(), scope); err != nil || earliest != 1 {
			t.Fatalf("EarliestSequence = %d, %v; want 1", earliest, err)
		}
	})
}

func TestOutboxPruneIsBoundedAndReportsOldestCursor(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, _ *dbx.DB, records database.Repository, events outbox.Repository, scope, _ identity.ProjectScope) {
		c := collection(t, records, scope)
		for i := 0; i < 3; i++ {
			createRecord(t, records, scope, c.ID, "item")
		}
		before := time.Now().UTC().Add(time.Hour)
		serviceScope, err := identity.NewServiceScope("retention-test", scope.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		removed, err := events.Prune(t.Context(), serviceScope, before, 1)
		if err != nil || removed != 1 {
			t.Fatalf("first bounded prune = %d, %v; want one row", removed, err)
		}
		if earliest, err := events.EarliestSequence(t.Context(), serviceScope); err != nil || earliest != 2 {
			t.Fatalf("earliest after one prune = %d, %v; want 2", earliest, err)
		}
		removed, err = events.Prune(t.Context(), serviceScope, before, 2)
		if err != nil || removed != 2 {
			t.Fatalf("second bounded prune = %d, %v; want two rows", removed, err)
		}
		if earliest, err := events.EarliestSequence(t.Context(), serviceScope); err != nil || earliest != 0 {
			t.Fatalf("earliest after full prune = %d, %v; want empty zero position", earliest, err)
		}
		latest, ok, err := events.Latest(t.Context(), serviceScope)
		if err != nil || ok {
			t.Fatalf("Latest after full prune = %+v, %v, %v; want no row", latest, ok, err)
		}
		watermarkID, watermarkSequence, ok, err := events.Watermark(t.Context(), serviceScope)
		if err != nil || !ok || watermarkSequence != 3 {
			t.Fatalf("durable watermark = %q %d %v %v; want sequence 3", watermarkID, watermarkSequence, ok, err)
		}
		if sequence, err := events.FindSequence(t.Context(), serviceScope, watermarkID); err != nil || sequence != watermarkSequence {
			t.Fatalf("durable watermark cursor = %d, %v; want %d", sequence, err, watermarkSequence)
		}
		if pruned, err := events.PrunedThrough(t.Context(), serviceScope); err != nil || pruned != 3 {
			t.Fatalf("pruned-through watermark = %d, %v; want 3", pruned, err)
		}
		createRecord(t, records, scope, c.ID, "after-prune")
		if sequence, err := events.FindSequence(t.Context(), serviceScope, watermarkID); err != nil || sequence != watermarkSequence {
			t.Fatalf("retention watermark after append = %d, %v; want %d", sequence, err, watermarkSequence)
		}
	})
}

func TestOutboxPruneDoesNotRemoveAnotherProjectRows(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, db *dbx.DB, records database.Repository, events outbox.Repository, projectA, projectB identity.ProjectScope) {
		collectionA := collection(t, records, projectA)
		collectionB := collection(t, records, projectB)
		createRecord(t, records, projectA, collectionA.ID, "old-a")
		createRecord(t, records, projectB, collectionB.ID, "old-b")
		if _, err := db.ExecContext(t.Context(), `UPDATE outbox SET created_at=?`, time.Now().UTC().Add(-24*time.Hour).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		serviceA, err := identity.NewServiceScope("retention-test", projectA.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		if removed, err := events.Prune(t.Context(), serviceA, time.Now().UTC(), outbox.MaxPruneBatch); err != nil || removed != 1 {
			t.Fatalf("project A prune = %d, %v; want one row", removed, err)
		}
		if latest, ok, err := events.Latest(t.Context(), projectB); err != nil || !ok || latest.ProjectID != projectB.ProjectID() {
			t.Fatalf("project B event after project A prune = %+v %v %v", latest, ok, err)
		}
	})
}

func TestOutboxCursorAliasesStayBoundedAcrossRetentionCycles(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, db *dbx.DB, records database.Repository, events outbox.Repository, scope, _ identity.ProjectScope) {
		c := collection(t, records, scope)
		service, err := identity.NewServiceScope("alias-retention", scope.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		for range 300 {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := outbox.AppendRecordTx(t.Context(), tx, scope, c.ID, uuid.NewString(), outbox.EventRecordCreated, 1); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if _, err := events.Prune(t.Context(), service, time.Now().Add(time.Hour), outbox.MaxPruneBatch); err != nil {
				t.Fatal(err)
			}
		}
		var count int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM outbox_cursor_alias WHERE project_id=?`, scope.ProjectID()).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count > 256 {
			t.Fatalf("cursor aliases=%d, want bounded to 256", count)
		}
		id, seq, ok, err := events.Watermark(t.Context(), service)
		if err != nil || !ok {
			t.Fatalf("watermark after retention cycles: %q %d %v %v", id, seq, ok, err)
		}
		if got, err := events.FindSequence(t.Context(), service, id); err != nil || got != seq {
			t.Fatalf("current watermark lookup=%d %v, want %d", got, err, seq)
		}
	})
}

func TestOutboxReplayCursorSurvivesReconnect(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, pool *sql.DB, db *dbx.DB, records database.Repository, events outbox.Repository, a, b identity.ProjectScope) {
		ctx := t.Context()
		c := collection(t, records, a)
		first := createRecord(t, records, a, c.ID, "first")
		second := createRecord(t, records, a, c.ID, "second")
		if _, err := db.ExecContext(ctx, "UPDATE outbox_sequence SET last_event_id='' WHERE project_id=?", a.ProjectID()); err != nil {
			t.Fatal(err)
		}
		cursor, seq, ok, err := events.Watermark(ctx, a)
		if err != nil || !ok || seq != 2 {
			t.Fatalf("repair durable cursor = %q, %d, %v, %v", cursor, seq, ok, err)
		}
		service, err := identity.NewServiceScope("retention-test", a.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		if n, err := events.Prune(ctx, service, time.Now().Add(time.Hour), 1); err != nil || n != 1 {
			t.Fatalf("bounded prune = %d, %v", n, err)
		}
		// Release physical connections and read through a new repository as a
		// restarting process would. No cursor or retention state is in memory.
		pool.SetMaxIdleConns(0)
		events = outbox.NewSQLiteRepository(dbx.New(pool, db.Dialect()))
		resolution, err := events.ResolveCursor(ctx, a, cursor)
		if err != nil || resolution.Kind != outbox.CursorWatermarkAlias || resolution.Sequence != 2 || resolution.ResourceID != second.ID {
			t.Fatalf("reopened cursor = %+v, %v", resolution, err)
		}
		if _, err := events.ResolveCursor(ctx, b, cursor); !errors.Is(err, outbox.ErrNotFound) {
			t.Fatalf("foreign cursor = %v", err)
		}
		floor, page, err := events.ReadReplayPage(ctx, a, 0, 10)
		if err != nil || floor != 1 || len(page) != 1 || page[0].Sequence != 2 || page[0].ResourceID != second.ID || page[0].ResourceID == first.ID {
			t.Fatalf("reopened page = %d, %+v, %v", floor, page, err)
		}
	})
}

func TestOutboxConcurrentPruneAdvancesProjectFloor(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, _ *dbx.DB, records database.Repository, events outbox.Repository, a, b identity.ProjectScope) {
		ctx := t.Context()
		ca, cb := collection(t, records, a), collection(t, records, b)
		for range 4 {
			createRecord(t, records, a, ca.ID, "item")
		}
		createRecord(t, records, b, cb.ID, "foreign")
		service, err := identity.NewServiceScope("retention-test", a.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		results := make(chan error, 2)
		for range 2 {
			go func() {
				<-start
				n, err := events.Prune(ctx, service, time.Now().Add(time.Hour), 1)
				if n != 1 || err != nil {
					err = fmt.Errorf("bounded prune = %d, %v", n, err)
				}
				results <- err
			}()
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		floor, page, err := events.ReadReplayPage(ctx, a, 0, 10)
		if err != nil || floor != 2 || len(page) != 2 || page[0].Sequence != 3 || page[1].Sequence != 4 {
			t.Fatalf("project replay page = %d, %+v, %v", floor, page, err)
		}
		if floor, page, err := events.ReadReplayPage(ctx, b, 0, 10); err != nil || floor != 0 || len(page) != 1 || page[0].Sequence != 1 {
			t.Fatalf("foreign replay page = %d, %+v, %v", floor, page, err)
		}
	})
}

func TestOutboxPruneKeepsSnapshotForRestoredRecordDelete(t *testing.T) {
	runOutboxTest(t, func(t *testing.T, _ *sql.DB, db *dbx.DB, records database.Repository, events outbox.Repository, scope, _ identity.ProjectScope) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		c := collection(t, records, scope)
		r := createRecord(t, records, scope, c.ID, "original")
		if err := records.DeleteRecord(ctx, scope, c.ID, r.ID, r.Version); err != nil {
			t.Fatal(err)
		}
		old := time.Unix(10, 0).UTC().Format("2006-01-02T15:04:05.000000000Z")
		if _, err := db.ExecContext(ctx, `UPDATE outbox SET created_at=? WHERE project_id=?`, old, scope.ProjectID()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO records(project_id,collection_id,id,data_json,version,created_at,updated_at)
			VALUES(?,?,?,'{"title":"restored"}',1,?,?)`, scope.ProjectID(), c.ID, r.ID, old, old); err != nil {
			t.Fatal(err)
		}
		writer := records.(interface {
			DeleteRecordWithSnapshot(context.Context, identity.ProjectScope, string, string, int64, map[string]json.RawMessage) error
		})
		remove := func() error {
			return writer.DeleteRecordWithSnapshot(ctx, scope, c.ID, r.ID, 1, map[string]json.RawMessage{"title": json.RawMessage(`"restored"`)})
		}
		if db.Dialect() == dbx.Postgres {
			assertDeleteLocksSequenceBeforeTombstone(t, ctx, db, scope.ProjectID(), c.ID, r.ID, remove)
		} else if err := remove(); err != nil {
			t.Fatal(err)
		}
		service, err := identity.NewServiceScope("retention-test", scope.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		if removed, err := events.Prune(ctx, service, time.Unix(20, 0), 2); err != nil || removed != 2 {
			t.Fatalf("prune original record events = %d, %v", removed, err)
		}
		floor, page, err := events.ReadReplayPage(ctx, scope, 0, 10)
		if err != nil || floor != 2 || len(page) != 1 || page[0].Sequence != 3 || page[0].Type != outbox.EventRecordDeleted {
			t.Fatalf("replay after pruning original delete = %d, %+v, %v", floor, page, err)
		}
		var snapshot map[string]string
		if err := json.Unmarshal(page[0].DeleteSnapshot, &snapshot); err != nil || snapshot["title"] != "restored" {
			t.Fatalf("restored delete snapshot = %s, %v", page[0].DeleteSnapshot, err)
		}
		if removed, err := events.Prune(ctx, service, time.Now().Add(time.Hour), 1); err != nil || removed != 1 {
			t.Fatalf("prune restored delete = %d, %v", removed, err)
		}
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_tombstones WHERE project_id=? AND collection_id=? AND record_id=?`, scope.ProjectID(), c.ID, r.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("tombstones after final delete was pruned = %d, %v", count, err)
		}
	})
}

func assertDeleteLocksSequenceBeforeTombstone(t *testing.T, ctx context.Context, db *dbx.DB, projectID, collectionID, recordID string, remove func() error) {
	t.Helper()
	holder, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	var pid int
	if err := holder.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM outbox_sequence WHERE project_id=? FOR NO KEY UPDATE`, projectID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- remove() }()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var blocked bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("delete completed while its sequence row was locked: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
	var version int64
	if err := holder.QueryRowContext(ctx, `SELECT record_version FROM record_tombstones
		WHERE project_id=? AND collection_id=? AND record_id=? FOR UPDATE NOWAIT`, projectID, collectionID, recordID).Scan(&version); err != nil {
		t.Fatalf("waiting delete had already locked its tombstone: %v", err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func containsAny(value string, terms ...string) bool {
	for _, term := range terms {
		if strings.Contains(value, term) {
			return true
		}
	}
	return false
}

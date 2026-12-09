package outbox_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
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
	principal, err := identity.NewPrincipal("operator", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	scopes := make([]identity.ProjectScope, 0, 2)
	for _, id := range []string{"project-a", "project-b"} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, id, id, id, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		scope, err := identity.NewProjectScope(principal, id, "role", nil)
		if err != nil {
			t.Fatal(err)
		}
		scopes = append(scopes, scope)
	}
	return db, database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), scopes[0], scopes[1]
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

func TestOutboxSequenceIsProjectScopedAndOrdered(t *testing.T) {
	_, records, events, a, b := fixture(t)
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
}

func TestOutboxConcurrentMutationsAllocateContiguousSequences(t *testing.T) {
	_, records, events, scope, _ := fixture(t)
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
}

func TestOutboxCursorLookupAndMissingCursor(t *testing.T) {
	_, records, events, scope, _ := fixture(t)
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
}

func TestOutboxPruneIsBoundedAndReportsOldestCursor(t *testing.T) {
	_, records, events, scope, _ := fixture(t)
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
}

func TestOutboxPruneDoesNotRemoveAnotherProjectRows(t *testing.T) {
	db, records, events, projectA, projectB := fixture(t)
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
}

func TestOutboxCursorAliasesStayBoundedAcrossRetentionCycles(t *testing.T) {
	db, _, events, scope, _ := fixture(t)
	c := collection(t, database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), scope)
	service, err := identity.NewServiceScope("alias-retention", scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		tx, err := dbx.New(db, dbx.SQLite).BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := outbox.AppendRecordTx(t.Context(), tx, scope, c.ID, fmt.Sprintf("record-%d", i+1), outbox.EventRecordCreated, 1); err != nil {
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
}

func containsAny(value string, terms ...string) bool {
	for _, term := range terms {
		if strings.Contains(value, term) {
			return true
		}
	}
	return false
}

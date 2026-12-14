package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
)

func setupRepository(t *testing.T) (*sql.DB, Repository, identity.ProjectScope, identity.ProjectScope) {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	principal, err := identity.NewPrincipal("principal", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	scopes := make([]identity.ProjectScope, 0, 2)
	for _, projectID := range []string{"project-a", "project-b"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id, slug, name, status, created_at) VALUES (?, ?, ?, 'active', '2026-12-09T00:00:00Z')`,
			projectID, projectID, projectID); err != nil {
			t.Fatal(err)
		}
		scope, err := identity.NewProjectScope(principal, projectID, "role", nil)
		if err != nil {
			t.Fatal(err)
		}
		scopes = append(scopes, scope)
	}
	return db, NewSQLiteRepository(dbx.New(db, dbx.SQLite)), scopes[0], scopes[1]
}

func createTestCollection(t *testing.T, repo Repository, scope identity.ProjectScope, name string, fields map[string]Field) Collection {
	t.Helper()
	if fields == nil {
		fields = map[string]Field{}
	}
	result, err := repo.CreateCollection(context.Background(), scope, name, CollectionSchema{Fields: fields})
	if err != nil {
		t.Fatalf("CreateCollection(%q): %v", name, err)
	}
	id, err := uuid.Parse(result.ID)
	if err != nil || id.String() != result.ID || id.Version() != 4 || result.SchemaVersion != 1 || result.ProjectID != scope.ProjectID() || result.CreatedAt.Location() != time.UTC {
		t.Fatalf("unexpected collection metadata %+v", result)
	}
	return result
}

func runRepositoryEngines(t *testing.T, test func(*testing.T, *dbx.DB, Repository, identity.ProjectScope, identity.ProjectScope)) {
	t.Helper()
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		db := dbx.New(pool, dialect)
		principal, err := identity.NewPrincipal("b4721652-3fc4-4a22-ba55-49a0d1d42a30", identity.PrincipalOperator)
		if err != nil {
			t.Fatal(err)
		}
		scope := func(projectID, slug string) identity.ProjectScope {
			t.Helper()
			if _, err := db.ExecContext(t.Context(), `INSERT INTO projects(id, slug, name, status, created_at)
				VALUES (?, ?, ?, 'active', '2026-12-09T00:00:00Z')`, projectID, slug, slug); err != nil {
				t.Fatal(err)
			}
			result, err := identity.NewProjectScope(principal, projectID, "role", nil)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		test(t, db, NewRepository(db), scope("21220578-ef6c-4319-b1cc-5996fd64ed97", "project-a"), scope("cd95dec5-6fdf-4e9f-a886-9c0b23dc4b9f", "project-b"))
	})
}

func TestCollectionsAreUniqueWithinProject(t *testing.T) {
	runRepositoryEngines(t, exerciseCollectionsAreUniqueWithinProject)
}

func exerciseCollectionsAreUniqueWithinProject(t *testing.T, db *dbx.DB, repo Repository, a, b identity.ProjectScope) {
	ctx := context.Background()
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := repo.CreateCollection(ctx, a, "tasks", CollectionSchema{Fields: map[string]Field{}})
			errs <- err
		}()
	}
	var successes, conflicts int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			successes++
		case errors.Is(err, ErrConflict):
			conflicts++
		default:
			t.Fatalf("CreateCollection: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("got %d successful creates and %d conflicts, want one each", successes, conflicts)
	}
	foreign := createTestCollection(t, repo, b, "tasks", nil)
	if _, err := repo.GetCollection(ctx, a, foreign.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetCollection of another project: %v", err)
	}
	collections, err := repo.ListCollections(ctx, a, 200)
	if err != nil || len(collections) != 1 || collections[0].ProjectID != a.ProjectID() {
		t.Fatalf("ListCollections = %+v, %v", collections, err)
	}
	if _, err := repo.ListCollections(ctx, a, 201); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ListCollections with excessive limit: %v", err)
	}
	if _, err := repo.GetCollection(ctx, identity.ProjectScope{}, foreign.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("GetCollection with empty scope: %v", err)
	}
	var auditCount int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id = ? AND target_id = ? AND action = 'collection.create'`,
		a.ProjectID(), collections[0].ID).Scan(&auditCount)
	if err != nil || auditCount != 1 {
		t.Fatalf("collection creation audit count = %d, %v, want 1", auditCount, err)
	}
}

func TestRecordsAreScopedAndUpdatedAtExpectedVersion(t *testing.T) {
	runRepositoryEngines(t, exerciseRecordsAreScopedAndUpdatedAtExpectedVersion)
}

func exerciseRecordsAreScopedAndUpdatedAtExpectedVersion(t *testing.T, db *dbx.DB, repo Repository, a, b identity.ProjectScope) {
	tombstones := repo.(interface {
		DeleteRecordWithSnapshot(context.Context, identity.ProjectScope, string, string, int64, map[string]json.RawMessage) error
		GetDeletedRecord(context.Context, identity.ProjectScope, string, string) (Record, error)
	})
	ctx := context.Background()
	fields := map[string]Field{"title": {Type: FieldType("string"), Required: true}}
	collection := createTestCollection(t, repo, a, "tasks", fields)
	other := createTestCollection(t, repo, a, "other", fields)
	initial := map[string]json.RawMessage{"title": json.RawMessage(`"first"`)}
	if _, err := repo.CreateRecord(ctx, b, collection.ID, initial); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign CreateRecord: %v", err)
	}
	if _, err := repo.CreateRecord(ctx, a, collection.ID, map[string]json.RawMessage{"title": json.RawMessage(`true`)}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong-type CreateRecord: %v", err)
	}
	record, err := repo.CreateRecord(ctx, a, collection.ID, initial)
	if err != nil {
		t.Fatal(err)
	}
	id, err := uuid.Parse(record.ID)
	if err != nil || id.String() != record.ID || id.Version() != 4 || record.Version != 1 || record.ProjectID != a.ProjectID() || record.CollectionID != collection.ID ||
		record.CreatedAt.Location() != time.UTC || !record.CreatedAt.Equal(record.UpdatedAt) {
		t.Fatalf("unexpected record metadata %+v", record)
	}
	if _, err := repo.GetRecord(ctx, b, collection.ID, record.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign GetRecord: %v", err)
	}
	if _, err := repo.GetRecord(ctx, a, other.ID, record.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRecord in wrong collection: %v", err)
	}
	for _, id := range []string{"", "not-a-record", strings.ToUpper(record.ID)} {
		if _, err := repo.GetRecord(ctx, a, collection.ID, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetRecord(%q) = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := repo.UpdateRecord(ctx, b, collection.ID, record.ID, 1, initial); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign UpdateRecord: %v", err)
	}
	if _, err := repo.UpdateRecord(ctx, a, other.ID, record.ID, 1, initial); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateRecord in wrong collection: %v", err)
	}
	if err := repo.DeleteRecord(ctx, b, collection.ID, record.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign DeleteRecord: %v", err)
	}

	errs := make(chan error, 2)
	start := make(chan struct{})
	for _, title := range []string{`"second"`, `"third"`} {
		go func() {
			<-start
			_, err := repo.UpdateRecord(ctx, a, collection.ID, record.ID, 1, map[string]json.RawMessage{"title": json.RawMessage(title)})
			errs <- err
		}()
	}
	close(start)
	var successes, conflicts int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			successes++
		case errors.Is(err, ErrStaleVersion):
			conflicts++
		default:
			t.Fatalf("UpdateRecord: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("got %d successful updates and %d conflicts, want one each", successes, conflicts)
	}
	if err := repo.DeleteRecord(ctx, a, collection.ID, record.ID, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale DeleteRecord: %v", err)
	}
	if err := repo.DeleteRecord(ctx, a, collection.ID, record.ID, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("zero-version DeleteRecord: %v", err)
	}
	got, err := repo.GetRecord(ctx, a, collection.ID, record.ID)
	title := string(got.Data["title"])
	if err != nil || got.Version != 2 || (title != `"second"` && title != `"third"`) || !got.CreatedAt.Equal(record.CreatedAt) || got.UpdatedAt.Before(record.UpdatedAt) {
		t.Fatalf("GetRecord = %+v, %v", got, err)
	}
	snapshot := map[string]json.RawMessage{"title": got.Data["title"]}
	if _, err := db.ExecContext(ctx, `INSERT INTO record_tombstones (project_id, collection_id, record_id, record_version, data_json, deleted_at)
		VALUES (?, ?, ?, 1, '{}', '2026-12-09T00:00:00.000000000Z')`, a.ProjectID(), collection.ID, record.ID); err != nil {
		t.Fatal(err)
	}
	if err := tombstones.DeleteRecordWithSnapshot(ctx, a, collection.ID, record.ID, 2, snapshot); err != nil {
		t.Fatalf("DeleteRecordWithSnapshot: %v", err)
	}
	if _, err := repo.GetRecord(ctx, a, collection.ID, record.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted GetRecord: %v", err)
	}
	tombstone, err := tombstones.GetDeletedRecord(ctx, a, collection.ID, record.ID)
	if err != nil || tombstone.Version != 2 || string(tombstone.Data["title"]) != title || tombstone.UpdatedAt.Location() != time.UTC {
		t.Fatalf("GetDeletedRecord = %+v, %v", tombstone, err)
	}
	if _, err := tombstones.GetDeletedRecord(ctx, b, collection.ID, record.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign GetDeletedRecord: %v", err)
	}
	var events int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE project_id = ? AND collection_id = ? AND resource_id = ?`,
		a.ProjectID(), collection.ID, record.ID).Scan(&events)
	if err != nil || events != 3 {
		t.Fatalf("committed record event count = %d, %v, want 3", events, err)
	}
}

func TestRecordCandidatesUseTimestampAndIDKeyset(t *testing.T) {
	db, repo, a, b := setupRepository(t)
	ctx := context.Background()
	collection := createTestCollection(t, repo, a, "tasks", nil)
	foreign := createTestCollection(t, repo, b, "tasks", nil)
	wrongCollection := createTestCollection(t, repo, a, "other", nil)
	for _, row := range []struct{ project, collection, id, time string }{
		{a.ProjectID(), collection.ID, "b", "2026-12-09T00:00:00.000000000Z"},
		{a.ProjectID(), collection.ID, "a", "2026-12-09T00:00:00.000000000Z"},
		{a.ProjectID(), collection.ID, "c", "2026-12-09T00:00:00.000000001Z"},
		{a.ProjectID(), wrongCollection.ID, "wrong-collection", "2026-12-09T00:00:00.000000001Z"},
		{b.ProjectID(), foreign.ID, "other-project", "2026-12-09T00:00:00.000000001Z"},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO records(project_id, collection_id, id, data_json, version, created_at, updated_at) VALUES (?, ?, ?, '{}', 1, ?, ?)`,
			row.project, row.collection, row.id, row.time, row.time); err != nil {
			t.Fatal(err)
		}
	}
	items, more, err := repo.ListRecordCandidates(ctx, a, collection.ID, time.Time{}, "", 1)
	if err != nil || !more || len(items) != 1 || items[0].ID != "a" {
		t.Fatalf("first candidate page = %+v, %v, %v", items, more, err)
	}
	items, more, err = repo.ListRecordCandidates(ctx, a, collection.ID, items[0].CreatedAt, items[0].ID, 2)
	if err != nil || more || len(items) != 2 || items[0].ID != "b" || items[1].ID != "c" {
		t.Fatalf("last candidate page = %+v, %v, %v", items, more, err)
	}
	items, more, err = repo.ListRecordCandidates(ctx, a, collection.ID, items[1].CreatedAt, items[1].ID, 1)
	if err != nil || more || len(items) != 0 {
		t.Fatalf("empty candidate page = %+v, %v, %v", items, more, err)
	}
	if _, _, err := repo.ListRecordCandidates(ctx, b, collection.ID, time.Time{}, "", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign ListRecordCandidates: %v", err)
	}
	if _, _, err := repo.ListRecordCandidates(ctx, a, collection.ID, time.Time{}, "", 201); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unbounded ListRecordCandidates: %v", err)
	}
}

func TestRepositoryCollectionIDFiltersAndRecordPages(t *testing.T) {
	runRepositoryEngines(t, func(t *testing.T, db *dbx.DB, repo Repository, a, b identity.ProjectScope) {
		ctx := t.Context()
		first := createTestCollection(t, repo, a, "first", nil)
		second := createTestCollection(t, repo, a, "second", nil)
		foreign := createTestCollection(t, repo, b, "foreign", nil)
		ids := []string{foreign.ID, first.ID, "", "not-a-collection", strings.ToUpper(second.ID)}
		collections, more, err := repo.ListCollectionsPage(ctx, a, ids, false, time.Time{}, "", 1)
		if err != nil || more || len(collections) != 1 || collections[0].ID != first.ID {
			t.Fatalf("included collections = %+v, more = %t, err = %v", collections, more, err)
		}
		collections, more, err = repo.ListCollectionsPage(ctx, a, ids, true, time.Time{}, "", 1)
		if err != nil || more || len(collections) != 1 || collections[0].ID != second.ID {
			t.Fatalf("excluded collections = %+v, more = %t, err = %v", collections, more, err)
		}
		// Force a timestamp tie so the keyset assertion does not depend on the
		// resolution of the test host's clock.
		stamp := sqliteTimestamp(time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC))
		if _, err := db.ExecContext(ctx, "UPDATE collections SET created_at=? WHERE project_id=? AND id IN (?,?)", stamp, a.ProjectID(), first.ID, second.ID); err != nil {
			t.Fatal(err)
		}
		collections, more, err = repo.ListCollectionsPage(ctx, a, nil, true, time.Time{}, "", 1)
		if err != nil || !more || len(collections) != 1 || collections[0].ID != min(first.ID, second.ID) {
			t.Fatalf("first collection page = %+v, more = %t, err = %v", collections, more, err)
		}
		collections, more, err = repo.ListCollectionsPage(ctx, a, nil, true, collections[0].CreatedAt, collections[0].ID, 1)
		if err != nil || more || len(collections) != 1 || collections[0].ID != max(first.ID, second.ID) {
			t.Fatalf("last collection page = %+v, more = %t, err = %v", collections, more, err)
		}
		firstRecord, err := repo.CreateRecord(ctx, a, first.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		secondRecord, err := repo.CreateRecord(ctx, a, first.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "UPDATE records SET created_at=? WHERE project_id=? AND collection_id=? AND id IN (?,?)", stamp, a.ProjectID(), first.ID, firstRecord.ID, secondRecord.ID); err != nil {
			t.Fatal(err)
		}
		records, more, err := repo.ListRecordCandidates(ctx, a, first.ID, time.Time{}, "", 1)
		if err != nil || !more || len(records) != 1 || records[0].ID != min(firstRecord.ID, secondRecord.ID) {
			t.Fatalf("first record page = %+v, more = %t, err = %v", records, more, err)
		}
		records, more, err = repo.ListRecordCandidates(ctx, a, first.ID, records[0].CreatedAt, records[0].ID, 1)
		if err != nil || more || len(records) != 1 || records[0].ID != max(firstRecord.ID, secondRecord.ID) {
			t.Fatalf("last record page = %+v, more = %t, err = %v", records, more, err)
		}
	})
}

func TestRepositoryEnforcesJSONNestingBeforePersistence(t *testing.T) {
	runRepositoryEngines(t, exerciseRepositoryEnforcesJSONNestingBeforePersistence)
}

func exerciseRepositoryEnforcesJSONNestingBeforePersistence(t *testing.T, _ *dbx.DB, repo Repository, scope, _ identity.ProjectScope) {
	ctx := context.Background()
	collection := createTestCollection(t, repo, scope, "nested", map[string]Field{
		"value": {Type: FieldTypeJSON, Default: nestedJSON(997)},
	})
	_, err := repo.CreateCollection(ctx, scope, "too deep", CollectionSchema{Fields: map[string]Field{
		"value": {Type: FieldTypeJSON, Default: nestedJSON(998)},
	}})
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("CreateCollection beyond the JSON depth limit: got %v, want ErrInvalid", err)
	}
	record, err := repo.CreateRecord(ctx, scope, collection.ID, map[string]json.RawMessage{"value": nestedJSON(999)})
	if err != nil {
		t.Fatalf("CreateRecord at the JSON depth limit: %v", err)
	}
	deep := map[string]json.RawMessage{"value": nestedJSON(1000)}
	if _, err := repo.CreateRecord(ctx, scope, collection.ID, deep); !errors.Is(err, ErrInvalid) {
		t.Errorf("CreateRecord beyond the JSON depth limit: got %v, want ErrInvalid", err)
	}
	if _, err := repo.UpdateRecord(ctx, scope, collection.ID, record.ID, record.Version, deep); !errors.Is(err, ErrInvalid) {
		t.Errorf("UpdateRecord beyond the JSON depth limit: got %v, want ErrInvalid", err)
	}
	stored, err := repo.GetRecord(ctx, scope, collection.ID, record.ID)
	if err != nil || stored.Version != record.Version {
		t.Errorf("rejected update changed record version: got %d, %v, want %d", stored.Version, err, record.Version)
	}
}

func TestRecordReferencesAreScopedAndUpdatedAtomically(t *testing.T) {
	runRepositoryEngines(t, exerciseRecordReferencesAreScopedAndUpdatedAtomically)
}

func exerciseRecordReferencesAreScopedAndUpdatedAtomically(t *testing.T, db *dbx.DB, repo Repository, a, b identity.ProjectScope) {
	ctx := context.Background()
	targetCollection := createTestCollection(t, repo, a, "targets", nil)
	wrongCollection := createTestCollection(t, repo, a, "other", nil)
	foreignCollection := createTestCollection(t, repo, b, "targets", nil)
	sourceSchema := CollectionSchema{Fields: map[string]Field{"target": {Type: FieldType("reference"), ReferenceCollection: targetCollection.ID}}}
	source, err := repo.CreateCollection(ctx, a, "sources", sourceSchema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateCollection(ctx, b, "sources", sourceSchema); !errors.Is(err, ErrInvalid) {
		t.Fatalf("collection with foreign reference schema: %v", err)
	}

	target, err := repo.CreateRecord(ctx, a, targetCollection.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := repo.CreateRecord(ctx, a, wrongCollection.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := repo.CreateRecord(ctx, b, foreignCollection.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	reference := func(id string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"target": json.RawMessage(`"` + id + `"`)}
	}
	for _, id := range []string{wrong.ID, foreign.ID, "4487b5cb-4141-4ce2-8026-02f44db42575"} {
		if _, err := repo.CreateRecord(ctx, a, source.ID, reference(id)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("creation with invalid reference: %v", err)
		}
	}
	record, err := repo.CreateRecord(ctx, a, source.ID, reference(target.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateRecord(ctx, a, source.ID, record.ID, 1, reference(foreign.ID)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update with foreign reference: %v", err)
	}
	got, err := repo.GetRecord(ctx, a, source.ID, record.ID)
	if err != nil || got.Version != 1 || string(got.Data["target"]) != `"`+target.ID+`"` {
		t.Fatalf("failed update changed record = %+v, %v", got, err)
	}
	items, _, err := repo.ListRecordCandidates(ctx, a, source.ID, time.Time{}, "", 200)
	if err != nil || len(items) != 1 {
		t.Fatalf("failed inserts left records = %+v, %v", items, err)
	}
	if err := repo.DeleteRecord(ctx, a, targetCollection.ID, target.ID, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete with incoming references: %v", err)
	}
	if _, err := repo.UpdateRecord(ctx, a, source.ID, record.ID, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteRecord(ctx, a, targetCollection.ID, target.ID, 1); err != nil {
		t.Fatalf("delete target after reference removal: %v", err)
	}
	remainingTarget, err := repo.CreateRecord(ctx, a, targetCollection.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateRecord(ctx, a, source.ID, record.ID, 2, reference(remainingTarget.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, a.ProjectID()); err == nil {
		t.Fatal("project deletion discarded collection audit history")
	}
	if _, err := repo.GetRecord(ctx, a, source.ID, record.ID); err != nil {
		t.Fatalf("failed deletion changed project records: %v", err)
	}
	if _, err := repo.GetRecord(ctx, b, foreignCollection.ID, foreign.ID); err != nil {
		t.Fatalf("deletion attempt touched different project: %v", err)
	}
}

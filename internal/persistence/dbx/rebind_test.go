package dbx

import "testing"

func TestRebindPostgres(t *testing.T) {
	for _, tt := range []struct {
		name, query, want string
	}{
		{"parameters", "SELECT ?, ?, ?::text", "SELECT $1, $2, $3::text"},
		{"parameter after keyword", "SELECT? AS value", "SELECT $1 AS value"},
		{"parameter before keyword", "SELECT ?AS value", "SELECT $1 AS value"},
		{"parameter between keywords", "SELECT?AS value", "SELECT $1 AS value"},
		{"parameter before non-ASCII alias", "SELECT ?café", "SELECT $1 café"},
		{"parameter next to punctuation", "SELECT(?,?::text)", "SELECT($1,$2::text)"},
		{"quoted text", "SELECT '?''?', \"?\"\"?\", ?", "SELECT '?''?', \"?\"\"?\", $1"},
		{"escape string", `SELECT E'\'?', e'\\?', 'ordinary\', ?`, `SELECT E'\'?', e'\\?', 'ordinary\', $1`},
		{"escape string continuation", "SELECT E'first' -- ?\n 'second\\'?', ?", "SELECT E'first' -- ?\n 'second\\'?', $1"},
		{"line comments", "SELECT ? -- ? ' \" /* $$\r\n, ? -- ? at EOF", "SELECT $1 -- ? ' \" /* $$\r\n, $2 -- ? at EOF"},
		{"block comments", "SELECT ? /* ? /* ? */ ' \" $$ ? */, ?", "SELECT $1 /* ? /* ? */ ' \" $$ ? */, $2"},
		{"dollar quoted strings", "SELECT $$? ' \" -- /*$$, $tag_1$ ? $other$ $tag_1$, $été$?$été$, ?", "SELECT $$? ' \" -- /*$$, $tag_1$ ? $other$ $tag_1$, $été$?$été$, $1"},
		{"dollars in identifiers", "SELECT col$tag$, col$$, $1", "SELECT col$tag$, col$$, $1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := rebind(Postgres, tt.query)
			if err != nil || got != tt.want {
				t.Fatalf("rebind(Postgres, %q) = %q, %v; want %q", tt.query, got, err, tt.want)
			}
		})
	}
}

func TestRebindPostgresRejectsUnterminatedTokens(t *testing.T) {
	for _, query := range []string{
		"SELECT ?, 'unterminated''",
		"SELECT ?, \"unterminated",
		"SELECT ?, E'escaped\\'",
		"SELECT ? /* outer /* inner */",
		"SELECT ?, $$unterminated",
		"SELECT ?, $tag$ wrong case $TAG$",
	} {
		t.Run(query, func(t *testing.T) {
			got, err := rebind(Postgres, query)
			if err == nil || got != "" {
				t.Fatalf("rebind(Postgres, %q) = %q, %v; want an error and no SQL", query, got, err)
			}
		})
	}
}

func TestRebindPostgresRejectsNumberedSQLiteParameters(t *testing.T) {
	const query = "SELECT ?, ?123"
	got, err := rebind(Postgres, query)
	if err == nil || got != "" {
		t.Fatalf("rebind(Postgres, %q) = %q, %v; want an error and no SQL", query, got, err)
	}
}

func TestRebindSQLitePreservesSQL(t *testing.T) {
	const query = "SELECT ?2, ?1, '?', [quoted?], `quoted?` FROM legacy /* unchanged?"
	got, err := rebind(SQLite, query)
	if err != nil || got != query {
		t.Fatalf("rebind(SQLite, %q) = %q, %v; want unchanged SQL", query, got, err)
	}
}

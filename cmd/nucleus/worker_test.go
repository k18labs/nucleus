package main

import (
	"bytes"
	"fmt"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerCLIReportsUnsupportedRuntime(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "nucleus.toml")
			want := "requires PostgreSQL"
			if engine == "postgres" {
				document := fmt.Sprintf("[database]\ndriver='postgres'\nurl=%q\nmax_open_conns=2\n", testdb.PostgresDSN(t))
				if err := os.WriteFile(path, []byte(document), 0600); err != nil {
					t.Fatal(err)
				}
				if code := Run(t.Context(), []string{"migrate", "--config", path}, nil, nil, nil); code != 0 {
					t.Fatalf("migrate exit %d", code)
				}
				want = "no trusted queue handlers"
			} else if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			if code := Run(t.Context(), []string{"worker", "--config", path}, nil, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), want) || stdout.Len() != 0 {
				t.Fatalf("worker exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
			}
			if _, err := os.Stat(filepath.Join(dir, "data", "nucleus.db")); !os.IsNotExist(err) {
				t.Fatalf("unexpected SQLite database: %v", err)
			}
		})
	}
}

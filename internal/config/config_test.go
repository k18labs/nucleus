package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultReturnsValidatedStandaloneConfiguration(t *testing.T) {
	cfg := Default()
	if cfg.Database.Driver != "sqlite" || cfg.Database.Path != "./data/nucleus.db" {
		t.Fatalf("Default().Database = %#v, want standalone SQLite defaults", cfg.Database)
	}
	if cfg.Server.Listen != "127.0.0.1:8080" {
		t.Fatalf("Default().Server.Listen = %q, want loopback default", cfg.Server.Listen)
	}
}

func TestWriteDefaultFileCreatesStrictConfigWithoutOverwriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "nucleus.toml")
	if err := WriteDefaultFile(path); err != nil {
		t.Fatalf("WriteDefaultFile() error = %v", err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	decoded, err := Load(strings.NewReader(string(written)))
	if err != nil {
		t.Fatalf("written default config does not load: %v", err)
	}
	if decoded.Limits != Default().Limits {
		t.Fatalf("written limits = %+v, want %+v", decoded.Limits, Default().Limits)
	}
	if err := os.WriteFile(path, []byte("operator-owned\n"), 0o600); err != nil {
		t.Fatalf("replace fixture: %v", err)
	}
	err = WriteDefaultFile(path)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("WriteDefaultFile(existing) error = %v, want os.ErrExist", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(existing) error = %v", err)
	}
	if string(got) != "operator-owned\n" {
		t.Fatalf("existing config = %q, want unchanged operator content", got)
	}
}

const designExample = `[server]
listen = "127.0.0.1:8080"
grpc_listen = "127.0.0.1:9090"
public_url = "http://localhost:8080"
[database]
driver = "sqlite"
path = "./data/nucleus.db"
[storage]
driver = "local"
path = "./data/objects"
[functions]
enabled = false
[security]
key_file = "./keys/master.key"
[limits]
request_bytes = 1048576
`

func TestLoadDesignExample(t *testing.T) {
	cfg, err := Load(strings.NewReader(designExample))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := Config{
		Server: ServerConfig{
			Listen:     "127.0.0.1:8080",
			GRPCListen: "127.0.0.1:9090",
			PublicURL:  "http://localhost:8080",
		},
		Database:  DatabaseConfig{Driver: "sqlite", Path: "./data/nucleus.db"},
		Storage:   StorageConfig{Driver: "local", Path: "./data/objects"},
		Functions: FunctionsConfig{Enabled: false},
		Security:  SecurityConfig{KeyFile: "./keys/master.key"},
		Limits: LimitsConfig{
			RequestBytes: 1_048_576, StorageMaxObjectBytes: 64 << 20, StorageBucketQuotaBytes: 1 << 30,
			StorageProjectQuotaBytes: 4 << 30, StorageMaxConcurrentUploads: 4, StorageReservationTTL: 15 * time.Minute,
		},
		Realtime: Default().Realtime,
		Queues:   Default().Queues,
	}
	if cfg != want {
		t.Fatalf("Load() = %#v, want %#v", cfg, want)
	}
}

func TestLoadAppliesStandaloneDefaults(t *testing.T) {
	cfg, err := Load(strings.NewReader(""))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Database.Driver != "sqlite" || cfg.Database.Path != "./data/nucleus.db" {
		t.Fatalf("Database = %#v, want standalone SQLite defaults", cfg.Database)
	}
	if cfg.Storage.Driver != "local" || cfg.Storage.Path != "./data/objects" {
		t.Fatalf("Storage = %#v, want local storage defaults", cfg.Storage)
	}
	if cfg.Functions.Enabled {
		t.Fatal("Functions.Enabled = true, want false")
	}
	if cfg.Server.Listen != "127.0.0.1:8080" || cfg.Server.PublicURL != "http://localhost:8080" {
		t.Fatalf("Server = %#v, want local server defaults", cfg.Server)
	}
	if cfg.Security.KeyFile != "./keys/master.key" || cfg.Limits.RequestBytes != 1_048_576 {
		t.Fatalf("Security/Limits = %#v/%#v, want safe defaults", cfg.Security, cfg.Limits)
	}
}

func TestLoadDatabaseDriverSettings(t *testing.T) {
	const testURL = "postgres://client:db-private-marker@localhost/app?sslmode=disable"
	t.Run("postgres with default pool", func(t *testing.T) {
		cfg, err := Load(strings.NewReader("[database]\ndriver = 'postgres'\nurl = '" + testURL + "'\n"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Database.Driver != "postgres" || cfg.Database.Path != "" {
			t.Fatal("PostgreSQL configuration inherited the SQLite path")
		}
	})
	t.Run("postgres with explicit pool bounds", func(t *testing.T) {
		settings := "[database]\ndriver = 'postgres'\nurl = '" + testURL + "'\nmax_open_conns = 1\nmax_idle_conns = 0\nconn_max_lifetime = '1s'\n"
		if _, err := Load(strings.NewReader(settings)); err != nil {
			t.Fatal(err)
		}
	})
	for _, tc := range []struct{ name, settings, want string }{
		{"unsupported driver", "driver = 'db-private-marker'", "database.driver"},
		{"empty driver", "driver = ''", "database.driver"},
		{"case sensitive driver", "driver = 'PG'", "database.driver"},
		{"SQLite with URL", "url = '" + testURL + "'", "database.url"},
		{"SQLite with pool settings", "max_idle_conns = 0", "database"},
		{"PostgreSQL missing URL", "driver = 'postgres'", "database.url"},
		{"PostgreSQL with path", "driver = 'postgres'\nurl = '" + testURL + "'\npath = 'data.db'", "database.path"},
		{"invalid URL", "driver = 'postgres'\nurl = 'postgres://client:db-private-marker%xx@localhost/app'", "database.url"},
		{"invalid zero capacity", "driver = 'postgres'\nurl = '" + testURL + "'\nmax_open_conns = 0", "maximum open connections"},
		{"invalid excessive capacity", "driver = 'postgres'\nurl = '" + testURL + "'\nmax_open_conns = 129", "maximum open connections"},
		{"invalid idle capacity", "driver = 'postgres'\nurl = '" + testURL + "'\nmax_idle_conns = 129", "maximum idle connections"},
		{"negative idle capacity", "driver = 'postgres'\nurl = '" + testURL + "'\nmax_idle_conns = -1", "maximum idle connections"},
		{"invalid lifetime", "driver = 'postgres'\nurl = '" + testURL + "'\nconn_max_lifetime = '50ms'", "connection lifetime"},
		{"malformed lifetime hides value", "driver = 'postgres'\nurl = '" + testURL + "'\nconn_max_lifetime = 'db-private-marker'", "decode config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(strings.NewReader("[database]\n" + tc.settings + "\n"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("configuration error = %v, want %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "db-private-marker") {
				t.Error("configuration error disclosed a private input value")
			}
		})
	}
}

func TestLoadRejectsMalformedValue(t *testing.T) {
	_, err := Load(strings.NewReader("[limits]\nrequest_bytes = \"many\"\n"))
	if err == nil {
		t.Fatal("Load() error = nil, want malformed-value error")
	}
}

func TestLoadRejectsUnknownKey(t *testing.T) {
	_, err := Load(strings.NewReader("[server]\nlisten = \"127.0.0.1:8080\"\nmystery = true\n"))
	if err == nil {
		t.Fatal("Load() error = nil, want unknown-key error")
	}
}

func TestLoadRejectsUnsupportedStandaloneModes(t *testing.T) {
	tests := []struct {
		name string
		toml string
	}{
		{name: "database driver", toml: "[database]\ndriver = \"postgres\"\n"},
		{name: "storage driver", toml: "[storage]\ndriver = \"s3\"\n"},
		{name: "functions enabled", toml: "[functions]\nenabled = true\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(strings.NewReader(tt.toml)); err == nil {
				t.Fatal("Load() error = nil, want unsupported-mode error")
			}
		})
	}
}

func TestLoadRejectsUnsafeBlankPaths(t *testing.T) {
	tests := []struct {
		name string
		toml string
	}{
		{name: "database", toml: "[database]\npath = \"  \"\n"},
		{name: "storage", toml: "[storage]\npath = \"\"\n"},
		{name: "key file", toml: "[security]\nkey_file = \"\\t\"\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(strings.NewReader(tt.toml)); err == nil {
				t.Fatal("Load() error = nil, want blank-path error")
			}
		})
	}
}

func TestLoadRejectsInvalidServerConfiguration(t *testing.T) {
	tests := []struct {
		name string
		toml string
	}{
		{name: "HTTP listen", toml: "[server]\nlisten = \"localhost\"\n"},
		{name: "gRPC listen", toml: "[server]\ngrpc_listen = \"  \"\n"},
		{name: "public URL", toml: "[server]\npublic_url = \"localhost:8080\"\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(strings.NewReader(tt.toml)); err == nil {
				t.Fatal("Load() error = nil, want invalid-server error")
			}
		})
	}
}

func TestLoadRejectsNonPositiveRequestLimit(t *testing.T) {
	for _, value := range []string{"0", "-1"} {
		t.Run(value, func(t *testing.T) {
			document := "[limits]\nrequest_bytes = " + value + "\n"
			if _, err := Load(strings.NewReader(document)); err == nil {
				t.Fatal("Load() error = nil, want request-limit error")
			}
		})
	}
}

func TestLoadRealtimeTicketBounds(t *testing.T) {
	cfg, err := Load(strings.NewReader(`[realtime]
ticket_ttl = "30s"
ticket_limit = 200
tickets_per_session = 3
`))
	if err != nil {
		t.Fatal(err)
	}
	want := Default().Realtime
	want.TicketTTL, want.TicketLimit, want.TicketsPerSession = 30*time.Second, 200, 3
	if cfg.Realtime != want {
		t.Fatalf("realtime config = %+v, want %+v", cfg.Realtime, want)
	}
}

func TestLoadRejectsRealtimeTicketBounds(t *testing.T) {
	for _, setting := range []string{
		"ticket_ttl = \"0s\"",
		"ticket_ttl = \"61s\"",
		"ticket_limit = 0",
		"ticket_limit = 4097",
		"tickets_per_session = 0",
		"tickets_per_session = 17",
		"ticket_limit = 2\ntickets_per_session = 3",
	} {
		t.Run(setting, func(t *testing.T) {
			if _, err := Load(strings.NewReader("[realtime]\n" + setting + "\n")); err == nil {
				t.Fatal("accepted realtime ticket bounds outside limits")
			}
		})
	}
}

func TestLoadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nucleus.toml")
	if err := os.WriteFile(path, []byte(designExample), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}
	if cfg.Database.Driver != "sqlite" || cfg.Storage.Driver != "local" || cfg.Functions.Enabled {
		t.Fatalf("LoadFile() = %#v, want standalone design configuration", cfg)
	}
}

func TestLoadFileReportsOpenError(t *testing.T) {
	_, err := LoadFile(filepath.Join(t.TempDir(), "missing.toml"))
	if err == nil {
		t.Fatal("LoadFile() error = nil, want open error")
	}
}

func TestLoadStorageLimits(t *testing.T) {
	cfg, err := Load(strings.NewReader(`[limits]
storage_max_object_bytes = 4096
storage_bucket_quota_bytes = 8192
storage_project_quota_bytes = 16384
storage_max_concurrent_uploads = 2
storage_reservation_ttl = "30s"
`))
	if err != nil {
		t.Fatal(err)
	}
	want := LimitsConfig{
		RequestBytes: 1_048_576, StorageMaxObjectBytes: 4096, StorageBucketQuotaBytes: 8192,
		StorageProjectQuotaBytes: 16384, StorageMaxConcurrentUploads: 2, StorageReservationTTL: 30 * time.Second,
	}
	if cfg.Limits != want {
		t.Fatalf("storage limits = %+v, want %+v", cfg.Limits, want)
	}
}

func TestLoadRejectsStorageLimitsOutsideBounds(t *testing.T) {
	for _, setting := range []string{
		"storage_max_object_bytes = 0",
		"storage_max_object_bytes = 1073741825",
		"storage_bucket_quota_bytes = -1",
		"storage_bucket_quota_bytes = 17592186044417",
		"storage_project_quota_bytes = 0",
		"storage_project_quota_bytes = 17592186044417",
		"storage_max_concurrent_uploads = 0",
		"storage_max_concurrent_uploads = 129",
		"storage_reservation_ttl = \"999ms\"",
		"storage_reservation_ttl = \"24h1ns\"",
	} {
		t.Run(setting, func(t *testing.T) {
			if _, err := Load(strings.NewReader("[limits]\n" + setting)); err == nil {
				t.Fatal("accepted storage limit outside bounds")
			}
		})
	}
}

func TestLoadQueueBounds(t *testing.T) {
	cfg, err := Load(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Queues != (QueuesConfig{Workers: 2, ProjectConcurrencyLimit: 16, LeaseDuration: 30 * time.Second, PollInterval: 250 * time.Millisecond, RecoveryBatchSize: 100, ShutdownGrace: 5 * time.Second, MaxPayloadBytes: 1 << 20, MaxResultBytes: 256 << 10}) {
		t.Fatalf("queue defaults = %+v", cfg.Queues)
	}
	for _, tc := range []struct{ name, toml string }{
		{"zero workers", "[queues]\nworkers = 0\n"},
		{"too many workers", "[queues]\nworkers = 129\n"},
		{"short lease", "[queues]\nlease_duration = \"2s\"\n"},
		{"oversized payload", "[queues]\nmax_payload_bytes = 1048577\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(strings.NewReader(tc.toml)); err == nil {
				t.Fatal("Load accepted invalid queue configuration")
			}
		})
	}
}

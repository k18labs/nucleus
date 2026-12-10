// Package config loads and validates nucleus configuration.
package config

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/k18labs/nucleus/internal/config/s3config"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
)

// Default returns the validated standalone configuration.
func Default() Config {
	return defaultConfig()
}

// WriteDefaultFile writes the standalone defaults to a new file. It creates
// parent directories as needed and never overwrites an existing file.
func WriteDefaultFile(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("write default config: path must not be blank")
	}
	var contents bytes.Buffer
	if err := toml.NewEncoder(&contents).Encode(Default()); err != nil {
		return fmt.Errorf("encode default config: %w", err)
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create default config %q: %w", path, err)
	}
	removePartial := true
	defer func() {
		_ = f.Close()
		if removePartial {
			_ = os.Remove(path)
		}
	}()
	if _, err := f.Write(contents.Bytes()); err != nil {
		return fmt.Errorf("write default config %q: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close default config %q: %w", path, err)
	}
	removePartial = false
	return nil
}

// Config is the validated nucleus configuration.
type Config struct {
	Server    ServerConfig    `toml:"server"`
	Database  DatabaseConfig  `toml:"database"`
	Storage   StorageConfig   `toml:"storage"`
	Functions FunctionsConfig `toml:"functions"`
	Security  SecurityConfig  `toml:"security"`
	Limits    LimitsConfig    `toml:"limits"`
	Realtime  RealtimeConfig  `toml:"realtime"`
	Queues    QueuesConfig    `toml:"queues"`
}

type ServerConfig struct {
	Listen      string `toml:"listen"`
	GRPCListen  string `toml:"grpc_listen"`
	PublicURL   string `toml:"public_url"`
	TLSCertFile string `toml:"tls_cert_file,omitempty"`
	TLSKeyFile  string `toml:"tls_key_file,omitempty"`
}

const (
	DatabaseSQLite   = "sqlite"
	DatabasePostgres = "postgres"
)

type DatabaseConfig struct {
	Driver          string        `toml:"driver"`
	Path            string        `toml:"path,omitempty"`
	URL             string        `toml:"url,omitempty"`
	MaxOpenConns    int           `toml:"max_open_conns,omitzero"`
	MaxIdleConns    int           `toml:"max_idle_conns,omitzero"`
	ConnMaxLifetime time.Duration `toml:"conn_max_lifetime,omitzero"`
}

// PostgresConfig maps the configured pool settings to the PostgreSQL adapter.
func (d DatabaseConfig) PostgresConfig() postgres.Config {
	return postgres.Config{
		DSN: d.URL, MaxOpenConns: d.MaxOpenConns, MaxIdleConns: d.MaxIdleConns,
		ConnMaxLifetime: d.ConnMaxLifetime,
	}
}

// Validate rejects settings belonging to another engine and validates
// connection settings without opening the database.
func (d DatabaseConfig) Validate() error {
	switch d.Driver {
	case DatabaseSQLite:
		if d.URL != "" {
			return fmt.Errorf("validate config: database.url requires the postgres driver")
		}
		if d.MaxOpenConns != 0 || d.MaxIdleConns != 0 || d.ConnMaxLifetime != 0 {
			return fmt.Errorf("validate config: database connection pool settings require the postgres driver")
		}
		return requirePath("database.path", d.Path)
	case DatabasePostgres:
		if d.Path != "" {
			return fmt.Errorf("validate config: database.path requires the sqlite driver")
		}
		if strings.TrimSpace(d.URL) == "" {
			return fmt.Errorf("validate config: database.url is required for the postgres driver")
		}
		if err := d.PostgresConfig().Validate(); err != nil {
			return fmt.Errorf("validate config: database.url and pool settings: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("validate config: database.driver must be sqlite or postgres")
	}
}

const (
	StorageLocal = "local"
	StorageS3    = "s3"
)

type StorageConfig struct {
	Driver string           `toml:"driver"`
	Path   string           `toml:"path,omitempty"`
	S3     *s3config.Config `toml:"s3,omitempty"`
}

// S3Config combines transport settings with the service's object limit and upload lease.
func (s StorageConfig) S3Config(maxObjectBytes int64, reservationTTL time.Duration) s3config.Config {
	var cfg s3config.Config
	if s.S3 != nil {
		cfg = *s.S3
	}
	cfg.MaxObjectBytes = maxObjectBytes
	cfg.UploadReservationTTL = reservationTTL
	return cfg
}

func (s StorageConfig) validate(maxObjectBytes int64, reservationTTL time.Duration) error {
	switch s.Driver {
	case StorageLocal:
		if s.S3 != nil {
			return fmt.Errorf("validate config: storage.s3 requires the s3 driver")
		}
		return requirePath("storage.path", s.Path)
	case StorageS3:
		if s.Path != "" {
			return fmt.Errorf("validate config: storage.path requires the local driver")
		}
		if err := s.S3Config(maxObjectBytes, reservationTTL).Validate(); err != nil {
			return fmt.Errorf("validate config: storage.s3: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("validate config: storage.driver must be local or s3")
	}
}

type FunctionsConfig struct {
	Enabled bool `toml:"enabled"`
}

type SecurityConfig struct {
	KeyFile string `toml:"key_file"`
}

type LimitsConfig struct {
	RequestBytes                int64         `toml:"request_bytes"`
	StorageMaxObjectBytes       int64         `toml:"storage_max_object_bytes"`
	StorageBucketQuotaBytes     int64         `toml:"storage_bucket_quota_bytes"`
	StorageProjectQuotaBytes    int64         `toml:"storage_project_quota_bytes"`
	StorageMaxConcurrentUploads int           `toml:"storage_max_concurrent_uploads"`
	StorageReservationTTL       time.Duration `toml:"storage_reservation_ttl"`
}

// RealtimeConfig bounds tickets, subscriptions, event queues, and replay work.
type RealtimeConfig struct {
	TicketTTL                     time.Duration `toml:"ticket_ttl"`
	TicketLimit                   int           `toml:"ticket_limit"`
	TicketsPerSession             int           `toml:"tickets_per_session"`
	MaxConnections                int           `toml:"max_connections"`
	MaxSubscriptionsPerConnection int           `toml:"max_subscriptions_per_connection"`
	QueueEvents                   int           `toml:"queue_events"`
	MaxFrameBytes                 int           `toml:"max_frame_bytes"`
	ReplayPageSize                int           `toml:"replay_page_size"`
	PollInterval                  time.Duration `toml:"poll_interval"`
	Retention                     time.Duration `toml:"retention"`
	TicketCleanupInterval         time.Duration `toml:"ticket_cleanup_interval"`
	IdentityCheckInterval         time.Duration `toml:"identity_check_interval"`
}

// QueuesConfig bounds durable queue workers and stored job data.
type QueuesConfig struct {
	Workers                 int           `toml:"workers"`
	ProjectConcurrencyLimit int           `toml:"project_concurrency_limit"`
	LeaseDuration           time.Duration `toml:"lease_duration"`
	PollInterval            time.Duration `toml:"poll_interval"`
	RecoveryBatchSize       int           `toml:"recovery_batch_size"`
	ShutdownGrace           time.Duration `toml:"shutdown_grace"`
	MaxPayloadBytes         int           `toml:"max_payload_bytes"`
	MaxResultBytes          int           `toml:"max_result_bytes"`
}

func (q QueuesConfig) validate() error {
	if q.Workers < 1 || q.Workers > 128 || q.ProjectConcurrencyLimit < 1 || q.ProjectConcurrencyLimit > 4096 ||
		q.LeaseDuration < 3*time.Second || q.LeaseDuration > 24*time.Hour ||
		q.PollInterval < 10*time.Millisecond || q.PollInterval > 30*time.Second ||
		q.RecoveryBatchSize < 1 || q.RecoveryBatchSize > 1000 ||
		q.ShutdownGrace < 0 || q.ShutdownGrace > 5*time.Minute ||
		q.MaxPayloadBytes < 1 || q.MaxPayloadBytes > 1<<20 || q.MaxResultBytes < 1 || q.MaxResultBytes > 1<<20 {
		return fmt.Errorf("validate config: queues settings are outside supported bounds")
	}
	return nil
}

// Load decodes and validates one strict TOML document.
func Load(r io.Reader) (Config, error) {
	return load(r, "", Config.validate)
}

func load(r io.Reader, base string, validate func(Config) error) (Config, error) {
	if r == nil {
		return Config{}, fmt.Errorf("decode config: reader is nil")
	}

	cfg := defaultConfig()
	metadata, err := toml.NewDecoder(r).Decode(&cfg)
	if err != nil {
		// Parser diagnostics can quote values or the entire input document.
		var parseErr toml.ParseError
		if errors.As(err, &parseErr) && parseErr.Position.Line > 0 {
			return Config{}, fmt.Errorf("decode config: invalid TOML at line %d", parseErr.Position.Line)
		}
		return Config{}, fmt.Errorf("decode config: invalid TOML")
	}
	if unknown := metadata.Undecoded(); len(unknown) != 0 {
		return Config{}, fmt.Errorf("decode config: unknown key")
	}
	if err := cfg.Database.applyDriverDefaults(metadata); err != nil {
		return Config{}, err
	}
	if err := cfg.Storage.applyDriverDefaults(metadata); err != nil {
		return Config{}, err
	}
	if base != "" {
		cfg = cfg.ResolvePaths(base)
	}
	if err := validate(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (d *DatabaseConfig) applyDriverDefaults(metadata toml.MetaData) error {
	switch d.Driver {
	case DatabasePostgres:
		if metadata.IsDefined("database", "path") {
			return fmt.Errorf("validate config: database.path requires the sqlite driver")
		}
		d.Path = ""
		if !metadata.IsDefined("database", "max_open_conns") {
			d.MaxOpenConns = 16
		}
		if !metadata.IsDefined("database", "max_idle_conns") {
			d.MaxIdleConns = min(4, d.MaxOpenConns)
		}
		if !metadata.IsDefined("database", "conn_max_lifetime") {
			d.ConnMaxLifetime = 30 * time.Minute
		}
	case DatabaseSQLite:
		for _, key := range []string{"url", "max_open_conns", "max_idle_conns", "conn_max_lifetime"} {
			if metadata.IsDefined("database", key) {
				return fmt.Errorf("validate config: database.%s requires the postgres driver", key)
			}
		}
	}
	return nil
}

func (s *StorageConfig) applyDriverDefaults(metadata toml.MetaData) error {
	switch s.Driver {
	case StorageLocal:
		if metadata.IsDefined("storage", "s3") {
			return fmt.Errorf("validate config: storage.s3 requires the s3 driver")
		}
	case StorageS3:
		if metadata.IsDefined("storage", "path") {
			return fmt.Errorf("validate config: storage.path requires the local driver")
		}
		s.Path = ""
		if s.S3 == nil {
			s.S3 = &s3config.Config{}
		}
		if !metadata.IsDefined("storage", "s3", "part_size") {
			s.S3.PartSize = s3config.DefaultPartSize
		}
		if !metadata.IsDefined("storage", "s3", "concurrency") {
			s.S3.Concurrency = s3config.DefaultConcurrency
		}
		if !metadata.IsDefined("storage", "s3", "request_timeout") {
			s.S3.RequestTimeout = s3config.DefaultRequestTimeout
		}
	}
	return nil
}

// LoadFile opens, decodes, and validates a TOML configuration file.
func LoadFile(path string) (Config, error) {
	return loadFile(path, Config.validate)
}

// LoadWorkerFile reads the same strict configuration as LoadFile. A queue
// process only needs database and queue settings, including when its server
// uses TLS keys or object storage credentials unavailable on the worker.
func LoadWorkerFile(path string) (Config, error) {
	return loadFile(path, func(cfg Config) error {
		if err := cfg.Database.Validate(); err != nil {
			return err
		}
		return cfg.Queues.validate()
	})
}

func loadFile(path string, validate func(Config) error) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open config %q: %w", path, err)
	}
	defer f.Close()

	abs, err := filepath.Abs(path)
	if err != nil {
		return Config{}, err
	}
	cfg, err := load(f, filepath.Dir(abs), validate)
	if err != nil {
		return Config{}, fmt.Errorf("load config %q: %w", path, err)
	}
	return cfg, nil
}

// ResolvePaths anchors nonempty relative paths to the configuration directory.
func (cfg Config) ResolvePaths(base string) Config {
	for _, path := range []*string{&cfg.Server.TLSCertFile, &cfg.Server.TLSKeyFile, &cfg.Database.Path, &cfg.Storage.Path, &cfg.Security.KeyFile} {
		if strings.TrimSpace(*path) != "" && !filepath.IsAbs(*path) {
			*path = filepath.Join(base, *path)
		}
	}
	return cfg
}

func defaultConfig() Config {
	return Config{
		Server: ServerConfig{
			Listen:     "127.0.0.1:8080",
			GRPCListen: "127.0.0.1:9090",
			PublicURL:  "http://localhost:8080",
		},
		Database:  DatabaseConfig{Driver: DatabaseSQLite, Path: "./data/nucleus.db"},
		Storage:   StorageConfig{Driver: StorageLocal, Path: "./data/objects"},
		Functions: FunctionsConfig{Enabled: false},
		Security:  SecurityConfig{KeyFile: "./keys/master.key"},
		Limits: LimitsConfig{
			RequestBytes:                1_048_576,
			StorageMaxObjectBytes:       64 << 20,
			StorageBucketQuotaBytes:     1 << 30,
			StorageProjectQuotaBytes:    4 << 30,
			StorageMaxConcurrentUploads: 4,
			StorageReservationTTL:       15 * time.Minute,
		},
		Queues: QueuesConfig{Workers: 2, ProjectConcurrencyLimit: 16, LeaseDuration: 30 * time.Second, PollInterval: 250 * time.Millisecond, RecoveryBatchSize: 100, ShutdownGrace: 5 * time.Second, MaxPayloadBytes: 1 << 20, MaxResultBytes: 256 << 10},
		Realtime: RealtimeConfig{
			TicketTTL:         60 * time.Second,
			TicketLimit:       1024,
			TicketsPerSession: 4,
			MaxConnections:    256, MaxSubscriptionsPerConnection: 8, QueueEvents: 64,
			MaxFrameBytes: 16 << 10, ReplayPageSize: 100, PollInterval: 250 * time.Millisecond,
			Retention: 7 * 24 * time.Hour, TicketCleanupInterval: time.Minute, IdentityCheckInterval: 5 * time.Second,
		},
	}
}

func (cfg Config) validate() error {
	if err := validateListen("server.listen", cfg.Server.Listen); err != nil {
		return err
	}
	if err := validateListen("server.grpc_listen", cfg.Server.GRPCListen); err != nil {
		return err
	}
	if _, err := cfg.Server.PublicOrigin(); err != nil {
		return err
	}
	if _, err := cfg.Server.ListenerTLS(cfg.Server.Listen); err != nil {
		return err
	}
	if _, err := cfg.Server.ListenerTLS(cfg.Server.GRPCListen); err != nil {
		return err
	}
	if err := cfg.Database.Validate(); err != nil {
		return err
	}
	if err := cfg.Storage.validate(cfg.Limits.StorageMaxObjectBytes, cfg.Limits.StorageReservationTTL); err != nil {
		return err
	}
	if cfg.Functions.Enabled {
		return fmt.Errorf("validate config: functions.enabled is not supported in v0.1")
	}
	if err := requirePath("security.key_file", cfg.Security.KeyFile); err != nil {
		return err
	}
	if cfg.Limits.RequestBytes <= 0 {
		return fmt.Errorf("validate config: limits.request_bytes must be positive")
	}
	if err := cfg.Limits.validateStorage(); err != nil {
		return err
	}
	if err := cfg.Realtime.validate(); err != nil {
		return err
	}
	return cfg.Queues.validate()
}

func (r RealtimeConfig) validate() error {
	if r.TicketTTL < time.Second || r.TicketTTL > 60*time.Second {
		return fmt.Errorf("validate config: realtime.ticket_ttl must be between 1s and 60s")
	}
	if r.TicketLimit < 1 || r.TicketLimit > 4096 {
		return fmt.Errorf("validate config: realtime.ticket_limit must be between 1 and 4096")
	}
	if r.TicketsPerSession < 1 || r.TicketsPerSession > 16 || r.TicketsPerSession > r.TicketLimit {
		return fmt.Errorf("validate config: realtime.tickets_per_session must be between 1 and 16 and no greater than realtime.ticket_limit")
	}
	if r.MaxConnections < 1 || r.MaxConnections > 100000 || r.MaxSubscriptionsPerConnection < 1 || r.MaxSubscriptionsPerConnection > 256 || r.QueueEvents < 1 || r.QueueEvents > 10000 || r.MaxFrameBytes < 256 || r.MaxFrameBytes > 1<<20 || r.ReplayPageSize < 1 || r.ReplayPageSize > 1000 {
		return fmt.Errorf("validate config: realtime dispatcher limits are outside supported bounds")
	}
	if r.PollInterval < 10*time.Millisecond || r.PollInterval > time.Minute || r.Retention < time.Hour || r.Retention > 365*24*time.Hour || r.TicketCleanupInterval < time.Second || r.TicketCleanupInterval > time.Hour || r.IdentityCheckInterval < time.Second || r.IdentityCheckInterval > time.Minute {
		return fmt.Errorf("validate config: realtime dispatcher intervals are outside supported bounds")
	}
	return nil
}

func (l LimitsConfig) validateStorage() error {
	for _, bound := range []struct {
		key        string
		value, max int64
	}{
		{"storage_max_object_bytes", l.StorageMaxObjectBytes, 1 << 30},
		{"storage_bucket_quota_bytes", l.StorageBucketQuotaBytes, 16 << 40},
		{"storage_project_quota_bytes", l.StorageProjectQuotaBytes, 16 << 40},
		{"storage_max_concurrent_uploads", int64(l.StorageMaxConcurrentUploads), 128},
	} {
		if bound.value < 1 || bound.value > bound.max {
			return fmt.Errorf("validate config: limits.%s must be between 1 and %d", bound.key, bound.max)
		}
	}
	if l.StorageReservationTTL < time.Second || l.StorageReservationTTL > 24*time.Hour {
		return fmt.Errorf("validate config: limits.storage_reservation_ttl must be between 1s and 24h")
	}
	return nil
}

func validateListen(name, address string) error {
	if strings.TrimSpace(address) != address || address == "" {
		return fmt.Errorf("validate config: %s must not be blank or padded", name)
	}
	if _, _, err := net.SplitHostPort(address); err != nil {
		return fmt.Errorf("validate config: %s must be a host:port address: %w", name, err)
	}
	return nil
}

func requirePath(name, path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("validate config: %s must not be blank", name)
	}
	return nil
}

// ListenerTLS validates transport security before opening a listener.
// Only a loopback address may use cleartext.
func (s ServerConfig) ListenerTLS(address string) (*tls.Config, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("invalid listener: %w", err)
	}
	loopback := strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
	if !loopback {
		u, err := url.ParseRequestURI(s.PublicURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			return nil, fmt.Errorf("external listener requires an HTTPS server.public_url")
		}
	}
	if loopback && s.TLSCertFile == "" && s.TLSKeyFile == "" {
		return nil, nil
	}
	if s.TLSCertFile == "" || s.TLSKeyFile == "" {
		return nil, fmt.Errorf("listener requires both server.tls_cert_file and server.tls_key_file")
	}
	pair, err := tls.LoadX509KeyPair(s.TLSCertFile, s.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load listener certificate and key: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse listener certificate: %w", err)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return nil, fmt.Errorf("listener certificate is outside its validity period")
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}, nil
}

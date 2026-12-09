package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/core"
	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/projects"
)

const (
	version           = "0.1.0"
	defaultConfigFile = "nucleus.toml"
	bootstrapLifetime = 15 * time.Minute
	operationTimeout  = 30 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// Run dispatches one nucleus CLI invocation and returns a process exit code.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	_ = stdin
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		writeUsage(stdout)
		return 0
	}
	if args[0] == "version" {
		fmt.Fprintf(stdout, "nucleus %s\n", version)
		return 0
	}

	var err error
	switch args[0] {
	case "init":
		err = runInit(ctx, args[1:], stdout, stderr)
	case "migrate":
		err = runMigrate(ctx, args[1:], stdout, stderr)
	case "doctor":
		err = runDoctor(ctx, args[1:], stdout, stderr)
	case "serve":
		err = runServe(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "nucleus: unknown command %q\n", args[0])
		writeUsage(stderr)
		return 2
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "nucleus: %v\n", err)
		return 1
	}
	return 0
}

func writeUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: nucleus <command> [options]")
	fmt.Fprintln(w, "Commands: init, migrate, doctor, serve, version")
}

func commandFlags(name string, args []string, stderr io.Writer) (string, error) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", defaultConfigFile, "path to nucleus TOML configuration")
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	if flags.NArg() != 0 {
		return "", fmt.Errorf("%s: unexpected argument %q", name, flags.Arg(0))
	}
	absConfig, err := filepath.Abs(*configPath)
	if err != nil {
		return "", fmt.Errorf("resolve config path: %w", err)
	}
	return filepath.Clean(absConfig), nil
}

func runInit(parent context.Context, args []string, stdout, stderr io.Writer) (err error) {
	configPath, err := commandFlags("init", args, stderr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()

	var cfg config.Config
	createConfig := false
	if _, statErr := os.Stat(configPath); statErr == nil {
		cfg, err = config.LoadFile(configPath)
		if err != nil {
			return err
		}
	} else if errors.Is(statErr, os.ErrNotExist) {
		cfg = config.Default()
		createConfig = true
	} else {
		return fmt.Errorf("inspect config %q: %w", configPath, statErr)
	}
	cfg = resolveLocalPaths(cfg, filepath.Dir(configPath))
	lock, err := core.AcquireDatabaseLock(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if createConfig {
		if err := config.WriteDefaultFile(configPath); err != nil {
			return err
		}
	}

	db, err := nucleussqlite.Open(ctx, cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		return err
	}
	repo := projects.NewSQLiteRepository(db)
	existing, err := repo.List(ctx, 1)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		if _, err := repo.Create(ctx, "Starter Project", "starter"); err != nil {
			return err
		}
	}
	tokenPath := filepath.Join(filepath.Dir(cfg.Database.Path), "bootstrap.token")
	expires, err := bootstrap.Ensure(ctx, db, tokenPath, bootstrapLifetime)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "init: ok; enrollment file %s expires %s\n", tokenPath, expires.UTC().Format(time.RFC3339Nano))
	return nil
}

func runMigrate(parent context.Context, args []string, stdout, stderr io.Writer) (err error) {
	configPath, err := commandFlags("migrate", args, stderr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	cfg, err := loadResolvedConfig(configPath)
	if err != nil {
		return err
	}
	lock, err := core.AcquireDatabaseLock(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	db, err := nucleussqlite.Open(ctx, cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "migrate: ok")
	return nil
}

func runDoctor(parent context.Context, args []string, stdout, stderr io.Writer) (err error) {
	configPath, err := commandFlags("doctor", args, stderr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	cfg, err := loadResolvedConfig(configPath)
	if err != nil {
		return err
	}
	if info, statErr := os.Stat(cfg.Database.Path); statErr != nil {
		return fmt.Errorf("inspect database: %w", statErr)
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("inspect database: %q is not a regular file", cfg.Database.Path)
	}
	db, err := nucleussqlite.OpenReadOnly(ctx, cfg.Database.Path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := checkDatabase(ctx, db); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "doctor: ok")
	return nil
}

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	configPath, err := commandFlags("serve", args, stderr)
	if err != nil {
		return err
	}
	cfg, err := loadResolvedConfig(configPath)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	app, err := core.Start(ctx, cfg, logger)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "serve: listening on %s (gRPC %s)\n", app.Addr(), app.GRPCAddr())
	return app.Serve(ctx)
}

func loadResolvedConfig(path string) (config.Config, error) {
	cfg, err := config.LoadFile(path)
	if err != nil {
		return config.Config{}, err
	}
	return resolveLocalPaths(cfg, filepath.Dir(path)), nil
}

func resolveLocalPaths(cfg config.Config, base string) config.Config {
	if !filepath.IsAbs(cfg.Database.Path) {
		cfg.Database.Path = filepath.Clean(filepath.Join(base, cfg.Database.Path))
	}
	if !filepath.IsAbs(cfg.Storage.Path) {
		cfg.Storage.Path = filepath.Clean(filepath.Join(base, cfg.Storage.Path))
	}
	if !filepath.IsAbs(cfg.Security.KeyFile) {
		cfg.Security.KeyFile = filepath.Clean(filepath.Join(base, cfg.Security.KeyFile))
	}
	return cfg
}

func checkDatabase(ctx context.Context, db *sql.DB) error {
	var migrationCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&migrationCount); err != nil {
		return fmt.Errorf("check migration catalog: %w", err)
	}
	if migrationCount == 0 {
		return fmt.Errorf("check migration catalog: no applied migrations")
	}
	var foreignKeys int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		return fmt.Errorf("check foreign keys: %w", err)
	}
	if foreignKeys != 1 {
		return fmt.Errorf("check foreign keys: disabled")
	}
	var integrity string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return fmt.Errorf("check database integrity: %w", err)
	}
	if integrity != "ok" {
		return fmt.Errorf("check database integrity: %s", integrity)
	}
	return nil
}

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
	"unicode"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/core"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/projects"
)

const (
	version           = "0.4.0-dev"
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
	case "operator":
		err = runOperator(ctx, args[1:], stdin, stdout, stderr, terminalPasswordReader(stdin))
	case "serve":
		err = runServe(ctx, args[1:], stdout, stderr)
	case "worker":
		err = runWorker(ctx, args[1:], stderr)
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
	fmt.Fprintln(w, "Commands: init, migrate, doctor, operator, serve, worker, version")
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
	return resolveConfigPath(*configPath)
}

func resolveConfigPath(configPath string) (string, error) {
	absConfig, err := filepath.Abs(configPath)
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
		cfg = config.Default().ResolvePaths(filepath.Dir(configPath))
		createConfig = true
	} else {
		return fmt.Errorf("inspect config %q: %w", configPath, statErr)
	}
	defer func() { err = databaseCommandError("init", cfg.Database.Driver, err) }()
	lock, err := core.LockSQLiteDatabase(cfg.Database)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if createConfig {
		if err := config.WriteDefaultFile(configPath); err != nil {
			return err
		}
	}

	db, err := core.OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.Migrate(ctx); err != nil {
		return err
	}
	repositoryDB := db.Repositories()
	repo := projects.NewSQLiteRepository(repositoryDB)
	existing, err := repo.List(ctx, 1)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		_, err := repo.CreateStarter(ctx)
		if errors.Is(err, projects.ErrSlugExists) {
			var reserved bool
			if lookupErr := repositoryDB.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM starter_project WHERE slot=1)").Scan(&reserved); lookupErr != nil {
				return fmt.Errorf("check concurrent starter reservation: %w", lookupErr)
			}
			if reserved {
				err = nil
			}
		}
		if err != nil {
			return err
		}
	}
	tokenPath := bootstrapTokenPath(cfg, configPath)
	expires, err := bootstrap.Ensure(ctx, repositoryDB, tokenPath, bootstrapLifetime)
	if err != nil {
		return err
	}
	if err := printStarterID(ctx, repositoryDB, stdout); err != nil {
		return err
	}
	if expires.IsZero() {
		fmt.Fprintln(stdout, "init: ok; operator enrollment is closed")
		return nil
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
	cfg, err := config.LoadFile(configPath)
	if err != nil {
		return err
	}
	defer func() { err = databaseCommandError("migrate", cfg.Database.Driver, err) }()
	lock, err := core.LockSQLiteDatabase(cfg.Database)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	db, err := core.OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.Migrate(ctx); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "migrate: ok (database=%s)\n", cfg.Database.Driver)
	return nil
}

func runDoctor(parent context.Context, args []string, stdout, stderr io.Writer) (err error) {
	configPath, err := commandFlags("doctor", args, stderr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	cfg, err := config.LoadFile(configPath)
	if err != nil {
		return err
	}
	defer func() { err = databaseCommandError("doctor", cfg.Database.Driver, err) }()
	if cfg.Database.Driver == config.DatabaseSQLite {
		if info, statErr := os.Stat(cfg.Database.Path); statErr != nil {
			return fmt.Errorf("inspect database: %w", statErr)
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("inspect database: %q is not a regular file", cfg.Database.Path)
		}
	}
	db, err := core.OpenDatabase(ctx, cfg.Database, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := checkDatabase(ctx, db); err != nil {
		return err
	}
	if cfg.Database.Driver == config.DatabaseSQLite {
		if err := printStarterID(ctx, db.Repositories(), stdout); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "doctor: ok (database=%s)\n", cfg.Database.Driver)
	return nil
}

// Local discovery reads the reservation directly. The authenticated API
// continues to list only the caller's project memberships.
func printStarterID(ctx context.Context, db *dbx.DB, stdout io.Writer) error {
	var id, state string
	err := db.QueryRowContext(ctx, "SELECT project_id,state FROM starter_project WHERE slot=1").Scan(&id, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read starter project reservation: %w", err)
	}
	if strings.ContainsFunc(id, unicode.IsControl) {
		return errors.New("starter project ID contains control characters")
	}
	_, err = fmt.Fprintf(stdout, "Starter project ID (%s): %s\n", state, id)
	return err
}

func runWorker(ctx context.Context, args []string, stderr io.Writer) error {
	path, err := commandFlags("worker", args, stderr)
	if err != nil {
		return err
	}
	cfg, err := config.LoadWorkerFile(path)
	if err != nil {
		return err
	}
	return databaseCommandError("worker", cfg.Database.Driver, core.RunWorker(ctx, cfg))
}

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	configPath, err := commandFlags("serve", args, stderr)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(configPath)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	app, err := core.Start(ctx, cfg, logger)
	if err != nil {
		return databaseCommandError("serve", cfg.Database.Driver, err)
	}
	fmt.Fprintf(stdout, "serve: listening on %s (gRPC %s)\n", app.Addr(), app.GRPCAddr())
	return app.Serve(ctx)
}

func checkDatabase(ctx context.Context, db *core.Database) error {
	if err := db.CheckMigrations(ctx); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
			return fmt.Errorf("check migration catalog: PostgreSQL database has pending migrations")
		}
		return fmt.Errorf("check migration catalog: %w", err)
	}
	queries := db.Repositories()
	if queries.Dialect() == dbx.Postgres {
		return nil
	}
	var foreignKeys int
	if err := queries.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		return fmt.Errorf("check foreign keys: %w", err)
	}
	if foreignKeys != 1 {
		return fmt.Errorf("check foreign keys: disabled")
	}
	var violations bool
	if err := queries.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)`).Scan(&violations); err != nil {
		return fmt.Errorf("check database references: %w", err)
	}
	if violations {
		return fmt.Errorf("check database references: foreign key violation")
	}
	var integrity string
	if err := queries.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return fmt.Errorf("check database integrity: %w", err)
	}
	if integrity != "ok" {
		return fmt.Errorf("check database integrity: %s", integrity)
	}
	return nil
}

func databaseCommandError(command, engine string, err error) error {
	if err == nil {
		return nil
	}
	if engine == config.DatabasePostgres {
		err = postgres.RedactServerError(err)
	}
	return fmt.Errorf("%s (database=%s): %w", command, engine, err)
}

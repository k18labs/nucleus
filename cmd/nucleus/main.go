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
	"github.com/k18labs/nucleus/internal/backup"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/core"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/k18labs/nucleus/internal/storage/local"
)

var version = "0.4.0-dev"

const (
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
	case "secrets":
		err = runSecrets(ctx, args[1:], stdout, stderr)
	case "backup":
		err = runBackup(ctx, args[1:], stdout, stderr)
	case "restore":
		err = runRestore(ctx, args[1:], stdout, stderr)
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
	fmt.Fprintln(w, "Commands: init, migrate [plan], secrets rotate, backup [verify|prune], restore, doctor, operator, serve, worker, version")
	fmt.Fprintln(w, "Backups are encrypted by default; use backup --plaintext only to create a legacy plaintext bundle.")
}

func writeBackupDurabilityWarning(w io.Writer) {
	if !backup.DirectorySyncSupported() {
		fmt.Fprintln(w, "warning: this platform does not flush backup directory metadata; a sudden power loss may lose newly created directory entries")
	}
}

func runRestore(parent context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("restore", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("backup", "", "path to a verified SQLite/local-storage backup bundle")
	destination := flags.String("output", "", "new isolated directory for the restored data")
	configPath := flags.String("config", "", "path to nucleus TOML configuration for encrypted backups")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *source == "" || *destination == "" {
		return errors.New("restore: --backup and --output are required and positional arguments are not accepted")
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	keyID, encrypted, err := backup.EncryptedKeyID(*source)
	if err != nil {
		return err
	}
	if encrypted {
		if *configPath == "" {
			return errors.New("restore: --config is required for encrypted backups")
		}
		cfg, err := config.LoadFile(*configPath)
		if err != nil {
			return err
		}
		keyring, err := secrets.LoadKeyring(cfg.Security.KeyFile)
		if err != nil {
			return fmt.Errorf("restore: load encryption keyring: %w", err)
		}
		restoredKeyID, err := backup.RestoreSQLiteEncryptedWithKeyring(ctx, *source, *destination, keyring)
		if err != nil {
			return err
		}
		keyID = restoredKeyID
	} else {
		if *configPath != "" {
			if _, err := config.LoadFile(*configPath); err != nil {
				return err
			}
		}
		if err := backup.RestoreSQLite(ctx, *source, *destination); err != nil {
			return err
		}
	}
	absDestination, err := filepath.Abs(*destination)
	if err != nil {
		return fmt.Errorf("restore: resolve output path: %w", err)
	}
	if encrypted {
		fmt.Fprintf(stdout, "restore: verified; key id %s; database %s; storage %s\n", keyID, filepath.Join(absDestination, backup.DatabaseName), filepath.Join(absDestination, "storage"))
	} else {
		fmt.Fprintf(stdout, "restore: verified; database %s; storage %s\n", filepath.Join(absDestination, backup.DatabaseName), filepath.Join(absDestination, "storage"))
	}
	writeBackupDurabilityWarning(stderr)
	return nil
}

func runBackup(parent context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "prune" {
		flags := flag.NewFlagSet("backup prune", flag.ContinueOnError)
		flags.SetOutput(stderr)
		root := flags.String("directory", "", "dedicated directory containing only nucleus backup bundles")
		keep := flags.Int("keep", 0, "number of newest verified bundles to retain (1-10000)")
		configPath := flags.String("config", "", "path to nucleus TOML configuration for encrypted backups")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *root == "" || *keep < 1 || *keep > 10000 {
			return errors.New("backup prune: --directory and --keep (1-10000) are required and positional arguments are not accepted")
		}
		ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
		defer cancel()
		var keyring *secrets.KeyringFile
		if *configPath != "" {
			cfg, err := config.LoadFile(*configPath)
			if err != nil {
				return err
			}
			keyring, err = secrets.LoadKeyring(cfg.Security.KeyFile)
			if err != nil {
				return fmt.Errorf("backup prune: load encryption keyring: %w", err)
			}
		}
		removed, err := backup.PruneVerifiedWith(ctx, *root, *keep, func(ctx context.Context, path string) error {
			_, encrypted, err := backup.EncryptedKeyID(path)
			if err != nil {
				return err
			}
			if !encrypted {
				_, err := backup.Verify(ctx, path)
				return err
			}
			if keyring == nil {
				return errors.New("encrypted backup prune requires --config")
			}
			_, _, err = backup.VerifyEncryptedWithKeyring(ctx, path, keyring)
			return err
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "backup prune: ok; removed %d verified bundles; retained at most %d\n", removed, *keep)
		writeBackupDurabilityWarning(stderr)
		return nil
	}
	if len(args) > 0 && args[0] == "verify" {
		flags := flag.NewFlagSet("backup verify", flag.ContinueOnError)
		flags.SetOutput(stderr)
		path := flags.String("path", "", "path to a nucleus backup bundle")
		configPath := flags.String("config", "", "path to nucleus TOML configuration for encrypted backups")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *path == "" {
			return errors.New("backup verify: --path is required and positional arguments are not accepted")
		}
		ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
		defer cancel()
		keyID, encrypted, err := backup.EncryptedKeyID(*path)
		if err != nil {
			return err
		}
		var manifest backup.Manifest
		if encrypted {
			if *configPath == "" {
				return errors.New("backup verify: --config is required for encrypted backups")
			}
			cfg, err := config.LoadFile(*configPath)
			if err != nil {
				return err
			}
			keyring, err := secrets.LoadKeyring(cfg.Security.KeyFile)
			if err != nil {
				return fmt.Errorf("backup verify: load encryption keyring: %w", err)
			}
			var verifiedKeyID string
			manifest, verifiedKeyID, err = backup.VerifyEncryptedWithKeyring(ctx, *path, keyring)
			if err != nil {
				return err
			}
			keyID = verifiedKeyID
		} else {
			manifest, err = backup.Verify(ctx, *path)
		}
		if err != nil {
			return err
		}
		if encrypted {
			fmt.Fprintf(stdout, "backup verify: ok; key id %s; %d objects; database sha256 %s\n", keyID, len(manifest.Objects), manifest.Database.SHA256)
		} else {
			fmt.Fprintf(stdout, "backup verify: ok; %d objects; database sha256 %s\n", len(manifest.Objects), manifest.Database.SHA256)
		}
		return nil
	}
	flags := flag.NewFlagSet("backup", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", defaultConfigFile, "path to nucleus TOML configuration")
	destination := flags.String("output", "", "new directory for the offline backup bundle")
	encrypt := flags.Bool("encrypt", true, "encrypt the backup using the installation keyring (default)")
	plaintext := flags.Bool("plaintext", false, "write a legacy plaintext v1 bundle (not recommended)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *destination == "" {
		return errors.New("backup: --output is required and positional arguments are not accepted")
	}
	explicitEncrypt := false
	flags.Visit(func(item *flag.Flag) {
		if item.Name == "encrypt" {
			explicitEncrypt = true
		}
	})
	if *plaintext && explicitEncrypt {
		return errors.New("backup: --encrypt and --plaintext cannot be used together")
	}
	if explicitEncrypt && !*encrypt && !*plaintext {
		return errors.New("backup: plaintext output requires the explicit --plaintext option")
	}
	if *plaintext {
		*encrypt = false
	}
	absDestination, err := filepath.Abs(*destination)
	if err != nil {
		return fmt.Errorf("backup: resolve output path: %w", err)
	}
	cfg, err := config.LoadFile(*configPath)
	if err != nil {
		return err
	}
	if cfg.Database.Driver != config.DatabaseSQLite {
		return errors.New("backup: PostgreSQL installations must use pg_dump or the configured PITR tooling")
	}
	if cfg.Storage.Driver != config.StorageLocal {
		return errors.New("backup: S3 installations must use provider backup and versioning tools")
	}
	if pathContains(cfg.Database.Path, absDestination) || pathContains(cfg.Storage.Path, absDestination) {
		return errors.New("backup: output directory must be outside the database and local storage roots")
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	db, err := core.OpenDatabase(ctx, cfg.Database, true)
	if err != nil {
		return databaseCommandError("backup", cfg.Database.Driver, err)
	}
	defer db.Close()
	err = db.WithInstallationLock(ctx, func() error {
		if err := db.CheckMigrations(ctx); err != nil {
			return err
		}
		storageRoot, err := filepath.Abs(cfg.Storage.Path)
		if err != nil {
			return fmt.Errorf("backup: resolve local storage root: %w", err)
		}
		info, err := os.Stat(storageRoot)
		if err != nil || !info.IsDir() {
			return errors.New("backup: configured local storage root must already exist")
		}
		storageLock, err := core.AcquireStorageLock(storageRoot)
		if err != nil {
			return err
		}
		defer storageLock.Close()
		blobs, err := local.New(storageRoot)
		if err != nil {
			return fmt.Errorf("backup: open local storage: %w", err)
		}
		defer blobs.Close()
		if *encrypt {
			keyring, err := secrets.LoadKeyring(cfg.Security.KeyFile)
			if err != nil {
				return fmt.Errorf("backup: load encryption keyring: %w", err)
			}
			key := keyring.Active()
			defer clear(key.Bytes)
			return backup.CreateSQLiteEncrypted(ctx, db.Repositories().Native(), blobs, absDestination, key.ID, key.Bytes)
		}
		return backup.CreateSQLite(ctx, db.Repositories().Native(), blobs, absDestination)
	})
	if err != nil {
		return databaseCommandError("backup", cfg.Database.Driver, err)
	}
	var manifest backup.Manifest
	if *encrypt {
		keyring, err := secrets.LoadKeyring(cfg.Security.KeyFile)
		if err != nil {
			return fmt.Errorf("backup: load encryption keyring: %w", err)
		}
		manifest, _, err = backup.VerifyEncryptedWithKeyring(ctx, absDestination, keyring)
	} else {
		manifest, err = backup.Verify(ctx, absDestination)
	}
	if err != nil {
		return fmt.Errorf("backup created but verification failed: %w", err)
	}
	if *encrypt {
		fmt.Fprintf(stdout, "backup: ok; encrypted; %d objects; output %s\n", len(manifest.Objects), absDestination)
	} else {
		fmt.Fprintf(stdout, "backup: ok; %d objects; output %s\n", len(manifest.Objects), absDestination)
		fmt.Fprintln(stderr, "warning: plaintext backup; database records and object bytes are not confidential")
	}
	writeBackupDurabilityWarning(stderr)
	return nil
}

func pathContains(root, candidate string) bool {
	if root == "" || candidate == "" {
		return false
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absRoot, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		return false
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(absCandidate))
	if err != nil {
		return false
	}
	absCandidate = filepath.Join(resolvedParent, filepath.Base(absCandidate))
	rel, err := filepath.Rel(filepath.Clean(absRoot), filepath.Clean(absCandidate))
	if err != nil {
		return false
	}
	return rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func runSecrets(parent context.Context, args []string, stdout, stderr io.Writer) (err error) {
	if len(args) == 0 || args[0] != "rotate" {
		return errors.New("secrets: expected subcommand rotate")
	}
	configPath, err := commandFlags("secrets rotate", args[1:], stderr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	cfg, err := config.LoadFile(configPath)
	if err != nil {
		return err
	}
	defer func() { err = databaseCommandError("secrets rotate", cfg.Database.Driver, err) }()
	if cfg.Database.Driver == config.DatabasePostgres && cfg.Database.MaxOpenConns < 2 {
		return errors.New("secrets rotate: PostgreSQL requires database.max_open_conns of at least 2")
	}
	db, err := core.OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.WithInstallationLock(ctx, func() error {
		if err := db.CheckMigrations(ctx); err != nil {
			return err
		}
		return secrets.RotateMasterKey(ctx, db.Repositories(), cfg.Security.KeyFile, nil, secrets.DefaultRotationBatchSize)
	}); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "secrets rotate: ok; old key retained for recovery")
	return nil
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
	if lock != nil {
		defer func() { err = errors.Join(err, lock.Close()) }()
	}
	if createConfig {
		if err := config.WriteDefaultFile(configPath); err != nil {
			return err
		}
	}
	if _, err := secrets.EnsureKeyring(cfg.Security.KeyFile, nil); err != nil {
		return fmt.Errorf("initialize secret keyring: %w", err)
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
	if len(args) > 0 && args[0] == "plan" {
		return runMigratePlan(parent, args[1:], stdout, stderr)
	}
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

func runMigratePlan(parent context.Context, args []string, stdout, stderr io.Writer) (err error) {
	configPath, err := commandFlags("migrate plan", args, stderr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	cfg, err := config.LoadFile(configPath)
	if err != nil {
		return err
	}
	defer func() { err = databaseCommandError("migrate plan", cfg.Database.Driver, err) }()
	if cfg.Database.Driver == config.DatabaseSQLite {
		info, statErr := os.Stat(cfg.Database.Path)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				fmt.Fprintln(stdout, "migrate plan: pending (database does not exist)")
				return nil
			}
			return fmt.Errorf("inspect database: %w", statErr)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("inspect database: %q is not a regular file", cfg.Database.Path)
		}
	}
	lock, err := core.LockSQLiteDatabase(cfg.Database)
	if err != nil {
		return err
	}
	if lock != nil {
		defer func() { err = errors.Join(err, lock.Close()) }()
	}
	db, err := core.OpenDatabase(ctx, cfg.Database, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	pending, err := db.PlanMigrations(ctx)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		fmt.Fprintf(stdout, "migrate plan: up to date (database=%s)\n", cfg.Database.Driver)
		return nil
	}
	fmt.Fprintf(stdout, "migrate plan: %d pending (database=%s)\n", len(pending), cfg.Database.Driver)
	for _, name := range pending {
		fmt.Fprintf(stdout, "  %s\n", name)
	}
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

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/backup"
	"github.com/k18labs/nucleus/internal/config"
	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/k18labs/nucleus/internal/storage/local"
)

func TestRunHelpVersionAndUnknownCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"--help"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), args, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("Run(%v) code = %d, stderr=%q", args, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "Usage:") || stderr.Len() != 0 {
			t.Fatalf("Run(%v) stdout=%q stderr=%q, want help on stdout", args, stdout.String(), stderr.String())
		}
	}

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"version"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("version code = %d, stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "nucleus 0.4.0-dev" || stderr.Len() != 0 {
		t.Fatalf("version stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"mystery"}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("unknown command code = %d, want 2", code)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "unknown command") {
		t.Fatalf("unknown stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestRunSecretsRotateCreatesDurableCheckpoint(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "nucleus.toml")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"init", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("init code=%d stderr=%q", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"secrets", "rotate", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("secrets rotate code=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "old key retained") {
		t.Fatalf("secrets rotate stdout=%q", stdout.String())
	}
	db, err := nucleussqlite.Open(context.Background(), filepath.Join(root, "data", "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var from, to string
	var completed any
	if err := db.QueryRow(`SELECT from_key_id,to_key_id,completed_at FROM secret_key_rotation WHERE slot=1`).Scan(&from, &to, &completed); err != nil || from == "" || to == "" || completed == nil {
		t.Fatalf("rotation checkpoint from=%q to=%q completed=%v err=%v", from, to, completed, err)
	}
}

func TestRunBackupCreatesAndVerifiesSQLiteLocalBundle(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "nucleus.toml")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"init", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("init code=%d stderr=%q", code, stderr.String())
	}
	storageRoot := filepath.Join(root, "data", "objects")
	store, err := local.New(storageRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "backup-2026-12-10")
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"backup", "--config", configPath, "--output", destination}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("backup code=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "backup: ok; encrypted; 0 objects") {
		t.Fatalf("backup output=%q", stdout.String())
	}
	if !backup.DirectorySyncSupported() && !strings.Contains(stderr.String(), "does not flush backup directory metadata") {
		t.Fatalf("Windows backup durability warning missing: %q", stderr.String())
	}
	stdout.Reset()
	if code := Run(context.Background(), []string{"backup", "verify", "--config", configPath, "--path", destination}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "backup verify: ok; key id") {
		t.Fatalf("backup verify code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	restored := filepath.Join(root, "restored")
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"restore", "--config", configPath, "--backup", destination, "--output", restored}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "restore: verified; key id") {
		t.Fatalf("restore code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !backup.DirectorySyncSupported() && !strings.Contains(stderr.String(), "does not flush backup directory metadata") {
		t.Fatalf("Windows restore durability warning missing: %q", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(restored, "database.sqlite")); err != nil {
		t.Fatalf("restored database missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(restored, "restore-verified.json")); err != nil {
		t.Fatalf("restore receipt missing: %v", err)
	}
	// Keep the installation keyring in its separately managed location and
	// point a fresh configuration at the restored database and object store.
	restoredConfig := filepath.Join(root, "recovered.toml")
	configContents, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	quoteTOMLPath := func(path string) string {
		encoded, marshalErr := json.Marshal(filepath.ToSlash(path))
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return string(encoded)
	}
	recoveredConfig := strings.Replace(string(configContents), `"./data/nucleus.db"`, quoteTOMLPath(filepath.Join(restored, "database.sqlite")), 1)
	recoveredConfig = strings.Replace(recoveredConfig, `"./data/objects"`, quoteTOMLPath(filepath.Join(restored, "storage")), 1)
	if err := os.WriteFile(restoredConfig, []byte(recoveredConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"doctor", "--config", restoredConfig}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "doctor: ok (database=sqlite)") {
		t.Fatalf("doctor rejected recovered installation: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), []string{"backup", "--config", configPath, "--plaintext", "--output", filepath.Join(storageRoot, "nested-backup")}, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "outside the database and local storage roots") {
		t.Fatalf("nested backup code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRootUsageDocumentsEncryptedBackupDefault(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"help"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("help code=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Backups are encrypted by default") || !strings.Contains(stdout.String(), "backup --plaintext") {
		t.Fatalf("help does not explain backup mode: %q", stdout.String())
	}
}

func TestRunEncryptedBackupVerifyAndRestore(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	configPath := filepath.Join(root, "nucleus.toml")
	var stdout, stderr bytes.Buffer
	if code := Run(ctx, []string{"init", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("init code=%d stderr=%q", code, stderr.String())
	}
	storageRoot := filepath.Join(root, "data", "objects")
	store, err := local.New(storageRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "encrypted")
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"backup", "--config", configPath, "--output", bundle}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "encrypted") {
		t.Fatalf("encrypted backup code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"backup", "verify", "--path", bundle}, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "--config is required") {
		t.Fatalf("encrypted verify without config code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"backup", "verify", "--config", configPath, "--path", bundle}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "key id") {
		t.Fatalf("encrypted verify code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	restored := filepath.Join(root, "restored")
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"restore", "--config", configPath, "--backup", bundle, "--output", restored}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "key id") {
		t.Fatalf("encrypted restore code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(restored, "restore-verified.json")); err != nil {
		t.Fatalf("encrypted restore receipt missing: %v", err)
	}
	unknownConfig := filepath.Join(root, "unrelated.toml")
	unknownKeyPath := filepath.Join(root, "unrelated", "master.json")
	if _, err := secrets.EnsureKeyring(unknownKeyPath, bytes.NewReader(bytes.Repeat([]byte{0x71}, 44))); err != nil {
		t.Fatal("create unrelated keyring:", err)
	}
	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	keyPathJSON, err := json.Marshal(filepath.ToSlash(unknownKeyPath))
	if err != nil {
		t.Fatal(err)
	}
	updatedConfig := bytes.Replace(configBytes, []byte(`"./keys/master.key"`), keyPathJSON, 1)
	if bytes.Equal(updatedConfig, configBytes) {
		t.Fatal("test config did not contain the expected key path")
	}
	if err := os.WriteFile(unknownConfig, updatedConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	unknownRestore := filepath.Join(root, "unknown-key-restore")
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"restore", "--config", unknownConfig, "--backup", bundle, "--output", unknownRestore}, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "key ID is not present") {
		t.Fatalf("restore with unrelated keyring code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Lstat(unknownRestore); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unrelated-key restore created destination: %v", err)
	}
}

func TestRunBackupPlaintextRequiresExplicitOptOut(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	configPath := filepath.Join(root, "nucleus.toml")
	var stdout, stderr bytes.Buffer
	if code := Run(ctx, []string{"init", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("init code=%d stderr=%q", code, stderr.String())
	}
	store, err := local.New(filepath.Join(root, "data", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "plaintext-v1")
	if code := Run(ctx, []string{"backup", "--config", configPath, "--plaintext", "--output", destination}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "backup: ok; 0 objects") || strings.Contains(stdout.String(), "encrypted") || !strings.Contains(stderr.String(), "plaintext backup; database records and object bytes are not confidential") {
		t.Fatalf("plaintext backup code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if code := Run(ctx, []string{"backup", "--config", configPath, "--encrypt", "--plaintext", "--output", filepath.Join(root, "conflicting")}, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "cannot be used together") {
		t.Fatalf("conflicting backup modes code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if code := Run(ctx, []string{"backup", "--config", configPath, "--encrypt=false", "--output", filepath.Join(root, "implicit-plaintext")}, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "requires the explicit --plaintext option") {
		t.Fatalf("implicit plaintext code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRunBackupPruneOnlyRemovesVerifiedBundles(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	configPath := filepath.Join(root, "nucleus.toml")
	var stdout, stderr bytes.Buffer
	if code := Run(ctx, []string{"init", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("init code=%d stderr=%q", code, stderr.String())
	}
	store, err := local.New(filepath.Join(root, "data", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	backupRoot := filepath.Join(root, "backups")
	if err := os.Mkdir(backupRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two", "three"} {
		if code := Run(ctx, []string{"backup", "--config", configPath, "--plaintext", "--output", filepath.Join(backupRoot, name)}, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("backup %s code=%d stderr=%q", name, code, stderr.String())
		}
	}
	stdout.Reset()
	if code := Run(ctx, []string{"backup", "prune", "--directory", backupRoot, "--keep", "2"}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "removed 1 verified bundles") {
		t.Fatalf("prune code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	entries, err := os.ReadDir(backupRoot)
	if err != nil || len(entries) != 2 {
		t.Fatalf("retained entries=%d err=%v", len(entries), err)
	}
	if err := os.WriteFile(filepath.Join(backupRoot, "unrelated.txt"), []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := Run(ctx, []string{"backup", "prune", "--directory", backupRoot, "--keep", "1"}, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "non-bundle entry") {
		t.Fatalf("prune with unrelated entry code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if data, err := os.ReadFile(filepath.Join(backupRoot, "unrelated.txt")); err != nil || string(data) != "preserve" {
		t.Fatalf("unrelated file changed: %q err=%v", data, err)
	}
}

func TestRunInitCreatesAndPreservesLocalFoundationWithoutPrintingToken(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "nucleus.toml")
	var stdout, stderr bytes.Buffer
	args := []string{"init", "--config", configPath}
	if code := Run(context.Background(), args, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("init code = %d, stderr=%q", code, stderr.String())
	}
	configContents, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("ReadFile(config) error = %v", err)
	}
	if _, err := config.Load(bytes.NewReader(configContents)); err != nil {
		t.Fatalf("generated config does not load: %v", err)
	}
	tokenPath := filepath.Join(root, "data", "bootstrap.token")
	rawToken, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("ReadFile(token) error = %v", err)
	}
	if bytes.Contains(stdout.Bytes(), rawToken) || bytes.Contains(stderr.Bytes(), rawToken) {
		t.Fatal("init printed the enrollment credential")
	}
	if !strings.Contains(stdout.String(), tokenPath) || !strings.Contains(stdout.String(), "expires") {
		t.Fatalf("init stdout = %q, want token path and expiry", stdout.String())
	}

	dbPath := filepath.Join(root, "data", "nucleus.db")
	db, err := nucleussqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer db.Close()
	var projectID, projectName, projectSlug, starterState string
	if err := db.QueryRow(`SELECT p.id, p.name, p.slug, s.state FROM projects p JOIN starter_project s ON s.project_id = p.id`).Scan(&projectID, &projectName, &projectSlug, &starterState); err != nil {
		t.Fatalf("query starter project: %v", err)
	}
	if projectID == "" || projectName != "Starter Project" || projectSlug != "starter" || starterState != "unowned" {
		t.Fatalf("starter project = %q %q %q %q", projectID, projectName, projectSlug, starterState)
	}
	var storedHash []byte
	var expiresRaw string
	if err := db.QueryRow(`SELECT token_hash, expires_at FROM bootstrap_tokens WHERE consumed_at IS NULL`).Scan(&storedHash, &expiresRaw); err != nil {
		t.Fatalf("query enrollment: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	wantHash := sha256.Sum256(rawToken)
	if !bytes.Equal(storedHash, wantHash[:]) {
		t.Fatalf("stored token hash = %x, want SHA-256 of file", storedHash)
	}
	expires, err := time.Parse(time.RFC3339Nano, expiresRaw)
	if err != nil || time.Until(expires) < 14*time.Minute || time.Until(expires) > 15*time.Minute {
		t.Fatalf("enrollment expiry = %q (%v), want approximately 15 minutes", expiresRaw, err)
	}

	firstOutput := stdout.String()
	if !strings.Contains(firstOutput, "Starter project ID (unowned): "+projectID+"\n") {
		t.Fatal("init omitted the reserved starter project ID")
	}
	stdout.Reset()
	if code := Run(context.Background(), []string{"doctor", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "Starter project ID (unowned): "+projectID+"\n") {
		t.Fatalf("doctor did not report the persisted starter: code=%d output=%q", code, stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(context.Background(), args, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("repeat init code = %d, stderr=%q", code, stderr.String())
	}
	afterConfig, _ := os.ReadFile(configPath)
	afterToken, _ := os.ReadFile(tokenPath)
	if !bytes.Equal(afterConfig, configContents) {
		t.Fatal("repeat init overwrote existing config")
	}
	if !bytes.Equal(afterToken, rawToken) {
		t.Fatal("repeat init replaced active enrollment token")
	}
	if stdout.String() != firstOutput {
		t.Fatalf("repeat init output = %q, want preserved path and expiry %q", stdout.String(), firstOutput)
	}
	db, err = nucleussqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	var projectCount, tokenCount int
	if err := db.QueryRow(`SELECT count(*) FROM projects`).Scan(&projectCount); err != nil {
		t.Fatalf("count projects: %v", err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM bootstrap_tokens`).Scan(&tokenCount); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if projectCount != 1 || tokenCount != 1 {
		t.Fatalf("repeat init counts = projects %d, tokens %d; want 1, 1", projectCount, tokenCount)
	}
}

func TestRunInitNeverOverwritesExistingConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nucleus.toml")
	original := []byte("operator content that is not valid TOML = [")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"init", "--config", path}, strings.NewReader(""), &stdout, &stderr); code != 1 {
		t.Fatalf("init invalid existing config code = %d, want 1", code)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("existing config = %q, want unchanged %q", got, original)
	}
}

func TestRunMigrateAndDoctor(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "nucleus.toml")
	if err := config.WriteDefaultFile(configPath); err != nil {
		t.Fatalf("WriteDefaultFile() error = %v", err)
	}
	for _, command := range []string{"migrate", "doctor"} {
		if command == "doctor" && runtime.GOOS != "windows" {
			dbPath := filepath.Join(root, "data", "nucleus.db")
			if err := os.Chmod(dbPath, 0o640); err != nil {
				t.Fatalf("Chmod(database) error = %v", err)
			}
		}
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), []string{command, "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("%s code = %d, stderr=%q", command, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "ok") {
			t.Fatalf("%s stdout = %q, want ok", command, stdout.String())
		}
		if command == "doctor" && runtime.GOOS != "windows" {
			info, err := os.Stat(filepath.Join(root, "data", "nucleus.db"))
			if err != nil {
				t.Fatalf("Stat(database) after doctor error = %v", err)
			}
			if got := info.Mode().Perm(); got != 0o640 {
				t.Fatalf("database permissions after doctor = %04o, want 0640", got)
			}
		}
	}
}

func TestRunMigratePlanIsReadOnlyAndListsPending(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "nucleus.toml")
	if err := config.WriteDefaultFile(configPath); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "data", "nucleus.db")
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"migrate", "plan", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("plan of missing database code=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plan created missing database: stat error=%v", err)
	}
	if !strings.Contains(stdout.String(), "database does not exist") {
		t.Fatalf("missing database plan output=%q", stdout.String())
	}
	if code := Run(context.Background(), []string{"init", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("init code=%d stderr=%q", code, stderr.String())
	}
	if code := Run(context.Background(), []string{"migrate", "plan", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("plan code=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "migrate plan: up to date (database=sqlite)") {
		t.Fatalf("migrated database plan output=%q", stdout.String())
	}
	db, err := nucleussqlite.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var latest int
	if err := db.QueryRowContext(context.Background(), "SELECT max(version) FROM schema_migrations").Scan(&latest); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	writable, err := nucleussqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writable.ExecContext(context.Background(), "DELETE FROM schema_migrations WHERE version=?", latest); err != nil {
		writable.Close()
		t.Fatal(err)
	}
	if err := writable.Close(); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := Run(context.Background(), []string{"migrate", "plan", "--config", configPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("pending plan code=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "migrate plan: 1 pending") || !strings.Contains(stdout.String(), "0031_storage_delete_recovery.sql") {
		t.Fatalf("pending plan output=%q", stdout.String())
	}
	db, err = nucleussqlite.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var afterPlan int
	if err := db.QueryRowContext(context.Background(), "SELECT max(version) FROM schema_migrations").Scan(&afterPlan); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if afterPlan != latest-1 {
		t.Fatalf("plan changed migration catalog max version from %d to %d", latest-1, afterPlan)
	}
}

func TestRunServeStopsCleanlyOnCancellation(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "nucleus.toml")
	var initStdout, initStderr bytes.Buffer
	if code := Run(context.Background(), []string{"init", "--config", configPath}, strings.NewReader(""), &initStdout, &initStderr); code != 0 {
		t.Fatalf("init code = %d, stderr=%q", code, initStderr.String())
	}
	contents, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	contents = bytes.Replace(contents, []byte(`listen = "127.0.0.1:8080"`), []byte(`listen = "127.0.0.1:0"`), 1)
	contents = bytes.Replace(contents, []byte(`grpc_listen = "127.0.0.1:9090"`), []byte(`grpc_listen = "127.0.0.1:0"`), 1)
	if err := os.WriteFile(configPath, contents, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr lockedBuffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"serve", "--config", configPath}, strings.NewReader(""), &stdout, &stderr)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(stdout.String(), "serve: listening on 127.0.0.1:") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(stdout.String(), "serve: listening on 127.0.0.1:") {
		t.Fatalf("serve did not start; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve cancellation code = %d, stderr=%q", code, stderr.String())
		}
	case <-time.After(7 * time.Second):
		t.Fatal("serve did not stop within bounded shutdown window")
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestDoctorRejectsCatalogAndReferenceDamage(t *testing.T) {
	for _, tc := range []struct{ name, damage, check string }{
		{"checksum", "UPDATE schema_migrations SET checksum=x'00' WHERE version=1", "SELECT count(*) FROM schema_migrations WHERE version=1 AND checksum=x'00'"},
		{"unknown", "UPDATE schema_migrations SET version=100 WHERE version=3", "SELECT count(*) FROM schema_migrations WHERE version=100"},
		{"pending", "DELETE FROM schema_migrations WHERE version=5", "SELECT count(*) FROM schema_migrations WHERE version=4 AND NOT EXISTS(SELECT 1 FROM schema_migrations WHERE version=5)"},
		{"reference", `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES('absent','r','r','[]',1)`, "SELECT count(*) FROM pragma_foreign_key_check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "nucleus.toml")
			if err := config.WriteDefaultFile(path); err != nil {
				t.Fatal(err)
			}
			db, err := nucleussqlite.Open(t.Context(), filepath.Join(root, "data", "nucleus.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := nucleussqlite.Migrate(t.Context(), db); err != nil {
				t.Fatal(err)
			}
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF"); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(t.Context(), tc.damage); err != nil {
				t.Fatal(err)
			}
			conn.Close()
			var stdout, stderr bytes.Buffer
			if code := Run(t.Context(), []string{"doctor", "--config", path}, nil, &stdout, &stderr); code != 1 || stderr.Len() == 0 {
				t.Errorf("doctor returned %d %q %q", code, stdout.String(), stderr.String())
			}
			var count int
			if err := db.QueryRow(tc.check).Scan(&count); err != nil || count != 1 {
				t.Fatalf("fixture damage after doctor: count %d, err %v", count, err)
			}
		})
	}
}

func TestConfigSelectsItsOwnTLSFiles(t *testing.T) {
	cwd, root := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	writePair := func(dir string, n int64) []byte {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(n), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		priv, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []struct {
			name, kind string
			data       []byte
		}{{"cert.pem", "CERTIFICATE", der}, {"key.pem", "PRIVATE KEY", priv}} {
			if err := os.WriteFile(filepath.Join(dir, f.name), pem.EncodeToMemory(&pem.Block{Type: f.kind, Bytes: f.data}), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return der
	}
	want := writePair(root, 1)
	path := filepath.Join(root, "server.toml")
	if err := os.WriteFile(path, []byte("[server]\ntls_cert_file='cert.pem'\ntls_key_file='key.pem'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := Run(t.Context(), []string{"migrate", "--config", path}, nil, nil, &stderr); code != 0 {
		t.Errorf("migrate: %s", stderr.String())
	}
	writePair(cwd, 2)
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := cfg.Server.ListenerTLS(cfg.Server.Listen)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, tlsCfg.Certificates[0].Certificate[0]) {
		t.Error("listener selected the cwd certificate")
	}
}

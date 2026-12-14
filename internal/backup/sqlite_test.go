package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	encryptedmanifest "github.com/k18labs/nucleus/internal/backup/cryptostream/manifest"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/local"
)

func TestSQLiteBackupVerifiesDatabaseAndObjects(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	databasePath := filepath.Join(root, "source.sqlite")
	db, err := sqlite.Open(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	projectID, bucketID := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, projectID, "backup-test", "Backup test", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES(?,?,?,1000,1,?)`, projectID, bucketID, "files", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	storageRoot := filepath.Join(root, "storage")
	blobs, err := local.New(storageRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()
	blobID := uuid.NewString()
	key := storage.BlobKey{ProjectID: projectID, ID: blobID}
	content := []byte("backup object bytes")
	staged, err := blobs.Stage(ctx, storage.BlobKey{ProjectID: projectID, ID: uuid.NewString()}, bytes.NewReader(content), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := blobs.Commit(ctx, staged, key); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	if _, err := db.ExecContext(ctx, `INSERT INTO objects(project_id,bucket_id,id,object_key,blob_id,size,digest,content_type,status,version,created_at) VALUES(?,?,?,?,?,?,?,'application/octet-stream','ready',1,?)`, projectID, bucketID, uuid.NewString(), "display-name", blobID, len(content), digest[:], time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "backup")
	if err := CreateSQLite(ctx, db, blobs, destination); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(root, "existing")
	if err := os.Mkdir(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(existing, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CreateSQLite(ctx, db, blobs, existing); err == nil {
		t.Fatal("CreateSQLite overwrote an existing destination")
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "preserve" {
		t.Fatalf("existing destination sentinel = %q, %v", got, err)
	}
	manifest, err := Verify(ctx, destination)
	if err != nil || manifest.Version != manifestVer || len(manifest.Objects) != 1 || manifest.Objects[0].BlobID != blobID || manifest.Objects[0].SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("Verify() = %+v, %v", manifest, err)
	}
	restoredRoot := filepath.Join(root, "restored")
	if err := RestoreSQLite(ctx, destination, restoredRoot); err != nil {
		t.Fatal("RestoreSQLite():", err)
	}
	if _, err := os.Stat(filepath.Join(restoredRoot, RestoreReceiptName)); err != nil {
		t.Fatal("restore completion receipt:", err)
	}
	restoredDB, err := sqlite.OpenReadOnly(ctx, filepath.Join(restoredRoot, DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	var restoredCount int
	if err := restoredDB.QueryRowContext(ctx, `SELECT count(*) FROM objects WHERE blob_id=?`, blobID).Scan(&restoredCount); err != nil || restoredCount != 1 {
		_ = restoredDB.Close()
		t.Fatalf("restored object rows=%d err=%v", restoredCount, err)
	}
	if err := restoredDB.Close(); err != nil {
		t.Fatal(err)
	}
	restoredBlobs, err := local.New(filepath.Join(restoredRoot, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := restoredBlobs.Open(ctx, key)
	if err != nil {
		_ = restoredBlobs.Close()
		t.Fatal(err)
	}
	restoredBytes, readErr := io.ReadAll(reader)
	closeReaderErr := reader.Close()
	closeStoreErr := restoredBlobs.Close()
	if err := errors.Join(readErr, closeReaderErr, closeStoreErr); err != nil || !bytes.Equal(restoredBytes, content) {
		t.Fatalf("restored object=%q err=%v", restoredBytes, err)
	}
	if err := RestoreSQLite(ctx, destination, restoredRoot); err == nil {
		t.Fatal("RestoreSQLite overwrote an existing installation directory")
	}
	if err := RestoreSQLite(ctx, destination, filepath.Join(destination, "nested-restore")); err == nil {
		t.Fatal("RestoreSQLite allowed output inside the backup bundle")
	}
	if _, err := os.Stat(databasePath); err != nil {
		t.Fatal("source database disappeared:", err)
	}
	if err := os.WriteFile(filepath.Join(destination, ObjectsDir, blobID), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest.Objects[0].Size = int64(len("tampered"))
	tamperedDigest := sha256.Sum256([]byte("tampered"))
	manifest.Objects[0].SHA256 = hex.EncodeToString(tamperedDigest[:])
	updatedManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, ManifestName), updatedManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(ctx, destination); err == nil || !strings.Contains(err.Error(), "metadata does not match") {
		t.Fatalf("Verify() = %v, want DB-to-manifest mismatch", err)
	}
	badRestore := filepath.Join(root, "bad-restore")
	if err := RestoreSQLite(ctx, destination, badRestore); err == nil {
		t.Fatal("RestoreSQLite accepted a bundle with altered object bytes")
	}
	if _, err := os.Lstat(badRestore); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed restore destination remains: %v", err)
	}
}

func TestReadBoundedRegularFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(path, []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readBoundedRegularFile(path, 4)
	if err != nil || string(got) != "1234" {
		t.Fatalf("read at limit = %q, %v", got, err)
	}
	got, err = readBoundedRegularFile(path, 3)
	if err == nil || got != nil {
		t.Fatalf("oversized file read = %q, %v", got, err)
	}

	link := filepath.Join(root, "manifest-link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if got, err := readBoundedRegularFile(link, 4); err == nil || got != nil {
		t.Fatalf("symlink read = %q, %v", got, err)
	}
	if got, err := readBoundedRegularFilePrefix(link, 4, 2); err == nil || got != nil {
		t.Fatalf("symlink prefix read = %q, %v", got, err)
	}
	got, err = readBoundedRegularFilePrefix(path, 4, 2)
	if err != nil || string(got) != "12" {
		t.Fatalf("bounded prefix read = %q, %v", got, err)
	}
}

func TestSQLiteBackupVerifierRejectsAmbiguousManifestJSON(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "source.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	blobs, err := local.New(filepath.Join(root, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()
	bundle := filepath.Join(root, "bundle")
	if err := CreateSQLite(ctx, db, blobs, bundle); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(bundle, ManifestName)
	original, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	for name, malformed := range map[string][]byte{
		"duplicate field": []byte(`{"version":1,"version":1,"database":{"blob_id":"","size":0,"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},"objects":[]}`),
		"trailing value":  append(bytes.Clone(original), []byte(` {}`)...),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(manifestPath, malformed, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Verify(ctx, bundle); err == nil {
				t.Fatal("Verify accepted ambiguous manifest JSON")
			}
		})
	}
	if err := os.WriteFile(manifestPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(ctx, bundle); err != nil {
		t.Fatalf("Verify rejected restored valid manifest: %v", err)
	}
}

func TestPruneVerifiedRetainsNewestAndRefusesUnverifiedEntries(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	databasePath := filepath.Join(root, "source.sqlite")
	db, err := sqlite.Open(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	storageRoot := filepath.Join(root, "storage")
	blobs, err := local.New(storageRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()
	retentionRoot := filepath.Join(root, "backups")
	if err := os.Mkdir(retentionRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, name := range []string{"backup-1", "backup-2", "backup-3"} {
		path := filepath.Join(retentionRoot, name)
		if err := CreateSQLite(ctx, db, blobs, path); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	base := time.Now().Add(-time.Hour)
	for index, path := range paths {
		stamp := base.Add(time.Duration(index) * time.Minute)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := PruneVerified(ctx, retentionRoot, 2)
	if err != nil || removed != 1 {
		t.Fatalf("PruneVerified removed=%d err=%v", removed, err)
	}
	if _, err := os.Stat(paths[0]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oldest backup still exists or stat failed unexpectedly: %v", err)
	}
	for _, path := range paths[1:] {
		if _, err := Verify(ctx, path); err != nil {
			t.Fatalf("retained backup %q is invalid: %v", path, err)
		}
	}
	manifestPath := filepath.Join(paths[1], ManifestName)
	if err := os.WriteFile(manifestPath, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := PruneVerified(ctx, retentionRoot, 1); err == nil || removed != 0 {
		t.Fatalf("prune with corrupt bundle removed=%d err=%v", removed, err)
	}
	if _, err := os.Stat(paths[2]); err != nil {
		t.Fatalf("prune with corrupt entry deleted another bundle: %v", err)
	}
	if err := os.RemoveAll(paths[1]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(retentionRoot, "unrelated.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := PruneVerified(ctx, retentionRoot, 1); err == nil || removed != 0 {
		t.Fatalf("prune with unrelated entry removed=%d err=%v", removed, err)
	}
}

func TestPruneVerifiedRefusesReplacedCandidateDirectory(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	retentionRoot := filepath.Join(root, "backups")
	if err := os.Mkdir(retentionRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old", "new"} {
		path := filepath.Join(retentionRoot, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	oldPath := filepath.Join(retentionRoot, "old")
	newPath := filepath.Join(retentionRoot, "new")
	if err := os.Chtimes(oldPath, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newPath, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneVerifiedWith(ctx, retentionRoot, 1, func(_ context.Context, path string) error {
		if path != oldPath {
			return nil
		}
		if err := os.RemoveAll(oldPath); err != nil {
			return err
		}
		if err := os.Mkdir(oldPath, 0o700); err != nil {
			return err
		}
		if err := os.Chtimes(oldPath, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour)); err != nil {
			return err
		}
		return nil
	})
	if err == nil || removed != 0 {
		t.Fatalf("prune removed=%d err=%v, want changed candidate refusal", removed, err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("replacement candidate was deleted: %v", err)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("retained candidate disappeared: %v", err)
	}
}

func TestPruneVerifiedRefusesReplacedRetentionRoot(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	retentionRoot := filepath.Join(parent, "backups")
	if err := os.Mkdir(retentionRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(retentionRoot, "old")
	newPath := filepath.Join(retentionRoot, "new")
	for _, path := range []string{oldPath, newPath} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(oldPath, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newPath, time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(parent, "replacement")
	if err := os.Mkdir(replacement, 0o700); err != nil {
		t.Fatal(err)
	}
	replacementOld := filepath.Join(replacement, "old")
	if err := os.Mkdir(replacementOld, 0o700); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneVerifiedWith(ctx, retentionRoot, 1, func(_ context.Context, path string) error {
		if path != oldPath {
			return nil
		}
		if err := os.Rename(retentionRoot, filepath.Join(parent, "original")); err != nil {
			return err
		}
		return os.Rename(replacement, retentionRoot)
	})
	if err == nil || removed != 0 {
		t.Fatalf("prune removed=%d err=%v, want replaced retention root refusal", removed, err)
	}
	if _, err := os.Stat(filepath.Join(retentionRoot, "old")); err != nil {
		t.Fatalf("entry under replacement root was removed: %v", err)
	}
}

func TestEncryptedSQLiteBackupRoundTripAndTamperRejection(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "source.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	projectID, bucketID, objectID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, projectID, "encrypted-test", "Encrypted test", createdAt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES(?,?,?,10000,1,?)`, projectID, bucketID, "files", createdAt); err != nil {
		t.Fatal(err)
	}
	storageRoot := filepath.Join(root, "storage")
	blobs, err := local.New(storageRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()
	plainObject := bytes.Repeat([]byte("private-object-payload-"), 4000)
	blobID := uuid.NewString()
	blobKey := storage.BlobKey{ProjectID: projectID, ID: blobID}
	staged, err := blobs.Stage(ctx, blobKey, bytes.NewReader(plainObject), int64(len(plainObject)))
	if err != nil {
		t.Fatal(err)
	}
	if err := blobs.Commit(ctx, staged, blobKey); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(plainObject)
	if _, err := db.ExecContext(ctx, `INSERT INTO objects(project_id,bucket_id,id,object_key,blob_id,size,digest,content_type,status,version,created_at) VALUES(?,?,?,?,?,?,?,'application/octet-stream','ready',1,?)`, projectID, bucketID, objectID, "private-name", blobID, len(plainObject), digest[:], createdAt); err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{0x59}, 32)
	destination := filepath.Join(root, "encrypted-backup")
	keyringPath := filepath.Join(root, "keys", "master.json")
	initialKeyring, err := secrets.EnsureKeyring(keyringPath, bytes.NewReader(bytes.Repeat([]byte{0x61}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	oldKeyID, err := secrets.AddInactiveKey(keyringPath, bytes.NewReader(bytes.Repeat([]byte{0x59}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	if err := CreateSQLiteEncrypted(ctx, db, blobs, destination, oldKeyID, key); err != nil {
		t.Fatal(err)
	}
	loadedKeyring, err := secrets.LoadKeyring(keyringPath)
	if err != nil {
		t.Fatal(err)
	}
	if loadedKeyring.ActiveKeyID != initialKeyring.ActiveKeyID {
		t.Fatalf("active key changed unexpectedly: got %q want %q", loadedKeyring.ActiveKeyID, initialKeyring.ActiveKeyID)
	}
	if got, gotKeyID, err := VerifyEncryptedWithKeyring(ctx, destination, loadedKeyring); err != nil || gotKeyID != oldKeyID || got.BundleID == "" {
		t.Fatalf("historical key lookup manifest=%+v keyID=%q err=%v", got, gotKeyID, err)
	}
	unknownKeyring, err := secrets.EnsureKeyring(filepath.Join(root, "unknown-keyring", "master.json"), bytes.NewReader(bytes.Repeat([]byte{0x37}, 44)))
	if err != nil {
		t.Fatal("create unrelated keyring:", err)
	}
	if _, keyID, err := VerifyEncryptedWithKeyring(ctx, destination, unknownKeyring); err == nil || keyID != "" {
		t.Fatalf("encrypted bundle with unknown key ID returned keyID=%q err=%v", keyID, err)
	}
	unknownKeyRestore := filepath.Join(root, "unknown-key-restore")
	if keyID, err := RestoreSQLiteEncryptedWithKeyring(ctx, destination, unknownKeyRestore, unknownKeyring); err == nil || keyID != "" {
		t.Fatalf("encrypted restore with unknown key ID returned keyID=%q err=%v", keyID, err)
	}
	if _, err := os.Lstat(unknownKeyRestore); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unknown-key restore created destination: %v", err)
	}
	for _, name := range []string{DatabaseName, filepath.Join(ObjectsDir, blobID)} {
		data, err := os.ReadFile(filepath.Join(destination, name))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("private-name")) || bytes.Contains(data, []byte("private-object-payload")) {
			t.Fatalf("encrypted payload %q contains source plaintext", name)
		}
	}
	manifestBytes, err := os.ReadFile(filepath.Join(destination, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	keyID, err := encryptedmanifest.KeyIDFromHeader(manifestBytes)
	if err != nil || keyID != oldKeyID {
		t.Fatalf("manifest key ID=%q err=%v", keyID, err)
	}
	manifest, err := VerifyEncrypted(ctx, destination, key)
	if err != nil || len(manifest.Objects) != 1 || manifest.BundleID == "" {
		t.Fatalf("VerifyEncrypted manifest=%+v err=%v", manifest, err)
	}
	restoredRoot := filepath.Join(root, "restored")
	if err := RestoreSQLiteEncrypted(ctx, destination, restoredRoot, key); err != nil {
		t.Fatalf("RestoreSQLiteEncrypted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(restoredRoot, RestoreReceiptName)); err != nil {
		t.Fatalf("encrypted restore receipt: %v", err)
	}
	restoredStore, err := local.New(filepath.Join(restoredRoot, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	restoredObject, err := restoredStore.Open(ctx, blobKey)
	if err != nil {
		_ = restoredStore.Close()
		t.Fatalf("open restored encrypted object: %v", err)
	}
	actualObject, err := io.ReadAll(restoredObject)
	closeObjectErr := restoredObject.Close()
	closeStoreErr := restoredStore.Close()
	if err := errors.Join(err, closeObjectErr, closeStoreErr); err != nil || !bytes.Equal(actualObject, plainObject) {
		t.Fatalf("restored object mismatch: read=%v equal=%v", err, bytes.Equal(actualObject, plainObject))
	}
	if _, err := VerifyEncrypted(ctx, destination, bytes.Repeat([]byte{0x58}, 32)); err == nil {
		t.Fatal("VerifyEncrypted accepted the wrong key")
	}
	manifestPath := filepath.Join(destination, ManifestName)
	originalManifest := bytes.Clone(manifestBytes)
	modifiedManifest := bytes.Clone(manifestBytes)
	modifiedManifest[len(modifiedManifest)-1] ^= 1
	if err := os.WriteFile(manifestPath, modifiedManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyEncrypted(ctx, destination, key); err == nil {
		t.Fatal("VerifyEncrypted accepted a modified authenticated manifest")
	}
	if err := os.WriteFile(manifestPath, originalManifest, 0o600); err != nil {
		t.Fatal(err)
	}
	payloadPath := filepath.Join(destination, ObjectsDir, blobID)
	payload, err := os.ReadFile(payloadPath)
	if err != nil {
		t.Fatal(err)
	}
	payload[len(payload)-1] ^= 1
	if err := os.WriteFile(payloadPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyEncrypted(ctx, destination, key); err == nil {
		t.Fatal("VerifyEncrypted accepted a modified payload")
	}
	failedDestination := filepath.Join(root, "failed-restore")
	if err := RestoreSQLiteEncrypted(ctx, destination, failedDestination, key); err == nil {
		t.Fatal("RestoreSQLiteEncrypted accepted modified payload")
	}
	if _, err := os.Lstat(failedDestination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed encrypted restore destination remains: %v", err)
	}
}

func TestEncryptedKeyringReadersRejectSymlinkedManifest(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "source.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	blobs, err := local.New(filepath.Join(root, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	key := bytes.Repeat([]byte{0x42}, 32)
	keyringPath := filepath.Join(root, "keys", "master.json")
	keyring, err := secrets.EnsureKeyring(keyringPath, bytes.NewReader(bytes.Repeat([]byte{0x31}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(root, "bundle")
	if err := CreateSQLiteEncrypted(ctx, db, blobs, bundle, keyring.ActiveKeyID, key); err != nil {
		t.Fatal(err)
	}

	manifestPath := filepath.Join(bundle, ManifestName)
	actualManifest := filepath.Join(bundle, "manifest.actual")
	if err := os.Rename(manifestPath, actualManifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actualManifest, manifestPath); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if _, _, err := EncryptedKeyID(bundle); err == nil {
		t.Fatal("format detector accepted symlinked manifest")
	}
	if _, _, err := VerifyEncryptedWithKeyring(ctx, bundle, keyring); err == nil {
		t.Fatal("keyring verifier accepted symlinked manifest")
	}
	restoreDestination := filepath.Join(root, "restore")
	if _, err := RestoreSQLiteEncryptedWithKeyring(ctx, bundle, restoreDestination, keyring); err == nil {
		t.Fatal("keyring restore accepted symlinked manifest")
	}
	if _, err := os.Lstat(restoreDestination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed restore created destination: %v", err)
	}
}

func TestEncryptedBackupRejectsInvalidKeyIDBeforeCreatingDestination(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "source.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	blobs, err := local.New(filepath.Join(root, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()
	for _, keyID := range []string{"", " has-space", "bad.id", strings.Repeat("x", encryptedmanifest.KeyIDMaxBytes+1)} {
		t.Run(strconv.Quote(keyID), func(t *testing.T) {
			destination := filepath.Join(root, "backup-"+uuid.NewString())
			err := CreateSQLiteEncrypted(ctx, db, blobs, destination, keyID, bytes.Repeat([]byte{0x4a}, 32))
			if err == nil {
				t.Fatal("CreateSQLiteEncrypted accepted invalid key ID")
			}
			if _, statErr := os.Lstat(destination); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("invalid key ID created bundle destination: %v", statErr)
			}
		})
	}
}

func TestRestoreSQLiteCancellationCleansPartialDestination(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "source.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	projectID, bucketID, blobID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, projectID, "restore-cancel", "Restore cancel", now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES(?,?,?,1000,1,?)`, projectID, bucketID, "files", now); err != nil {
		t.Fatal(err)
	}
	content := []byte("cancellation during staged restore")
	digest := sha256.Sum256(content)
	blobStore, err := local.New(filepath.Join(root, "source-storage"))
	if err != nil {
		t.Fatal(err)
	}
	key := storage.BlobKey{ProjectID: projectID, ID: blobID}
	staged, err := blobStore.Stage(ctx, key, bytes.NewReader(content), int64(len(content)))
	if err != nil {
		_ = blobStore.Close()
		t.Fatal(err)
	}
	if err := blobStore.Commit(ctx, staged, key); err != nil {
		_ = blobStore.Close()
		t.Fatal(err)
	}
	if err := blobStore.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO objects(project_id,bucket_id,id,object_key,blob_id,size,digest,content_type,status,version,created_at) VALUES(?,?,?,?,?,?,?,'application/octet-stream','ready',1,?)`, projectID, bucketID, uuid.NewString(), "display-name", blobID, len(content), digest[:], now); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(root, "backup")
	backupBlobs, err := local.New(filepath.Join(root, "source-storage"))
	if err != nil {
		t.Fatal(err)
	}
	if err := CreateSQLite(ctx, db, backupBlobs, backupPath); err != nil {
		_ = backupBlobs.Close()
		t.Fatal(err)
	}
	if err := backupBlobs.Close(); err != nil {
		t.Fatal(err)
	}

	destination := filepath.Join(root, "cancelled-restore")
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupt := cancelWhenStageExists{Context: cancelCtx, cancel: cancel, stageDir: filepath.Join(destination, "storage", "staging")}
	err = RestoreSQLite(interrupt, backupPath, destination)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RestoreSQLite() error = %v, want cancellation while staging an object", err)
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial restore destination remains after cancellation: %v", err)
	}
}

func TestRestoreSQLiteEncryptedCancellationCleansPartialDestination(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := sqlite.Open(ctx, filepath.Join(root, "source.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	projectID, bucketID, blobID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, projectID, "encrypted-restore-cancel", "Encrypted restore cancel", now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES(?,?,?,1000,1,?)`, projectID, bucketID, "files", now); err != nil {
		t.Fatal(err)
	}
	content := []byte("encrypted cancellation during staged restore")
	digest := sha256.Sum256(content)
	blobStore, err := local.New(filepath.Join(root, "source-storage"))
	if err != nil {
		t.Fatal(err)
	}
	key := storage.BlobKey{ProjectID: projectID, ID: blobID}
	staged, err := blobStore.Stage(ctx, key, bytes.NewReader(content), int64(len(content)))
	if err != nil {
		_ = blobStore.Close()
		t.Fatal(err)
	}
	if err := blobStore.Commit(ctx, staged, key); err != nil {
		_ = blobStore.Close()
		t.Fatal(err)
	}
	if err := blobStore.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO objects(project_id,bucket_id,id,object_key,blob_id,size,digest,content_type,status,version,created_at) VALUES(?,?,?,?,?,?,?,'application/octet-stream','ready',1,?)`, projectID, bucketID, uuid.NewString(), "display-name", blobID, len(content), digest[:], now); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(root, "encrypted-backup")
	backupBlobs, err := local.New(filepath.Join(root, "source-storage"))
	if err != nil {
		t.Fatal(err)
	}
	backupKey := bytes.Repeat([]byte{0x6b}, 32)
	if err := CreateSQLiteEncrypted(ctx, db, backupBlobs, backupPath, "test-key", backupKey); err != nil {
		_ = backupBlobs.Close()
		t.Fatal(err)
	}
	if err := backupBlobs.Close(); err != nil {
		t.Fatal(err)
	}

	destination := filepath.Join(root, "cancelled-encrypted-restore")
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupt := cancelWhenStageExists{Context: cancelCtx, cancel: cancel, stageDir: filepath.Join(destination, "storage", "staging")}
	err = RestoreSQLiteEncrypted(interrupt, backupPath, destination, backupKey)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RestoreSQLiteEncrypted() error = %v, want cancellation while staging an object", err)
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial encrypted restore destination remains after cancellation: %v", err)
	}
}

func TestRestoreSQLiteAbruptProcessExitLeavesNoCompletionReceipt(t *testing.T) {
	if os.Getenv("NUCLEUS_TEST_CRASH_RESTORE") == "1" {
		source := os.Getenv("NUCLEUS_TEST_CRASH_RESTORE_SOURCE")
		destination := os.Getenv("NUCLEUS_TEST_CRASH_RESTORE_DESTINATION")
		ctx := crashAfterRestoreDatabaseCreated{Context: context.Background(), databasePath: filepath.Join(destination, DatabaseName)}
		_ = RestoreSQLite(ctx, source, destination)
		os.Exit(87) // Reaching this means the injected crash point was not observed.
	}

	ctx := context.Background()
	root := t.TempDir()
	source, err := makeCrashTestBackup(ctx, root)
	if err != nil {
		t.Fatal("create source backup:", err)
	}
	destination := filepath.Join(root, "crashed-restore")
	command := exec.Command(os.Args[0], "-test.run=^TestRestoreSQLiteAbruptProcessExitLeavesNoCompletionReceipt$")
	command.Env = append(os.Environ(),
		"NUCLEUS_TEST_CRASH_RESTORE=1",
		"NUCLEUS_TEST_CRASH_RESTORE_SOURCE="+source,
		"NUCLEUS_TEST_CRASH_RESTORE_DESTINATION="+destination,
	)
	err = command.Run()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 86 {
		t.Fatalf("restore subprocess exit = %v, want injected abrupt exit 86", err)
	}
	if _, err := os.Stat(filepath.Join(destination, RestoreReceiptName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abrupt restore has completion receipt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destination, DatabaseName)); err != nil {
		t.Fatalf("expected crash to leave partial destination for inspection: %v", err)
	}
	if err := RestoreSQLite(ctx, source, destination); err == nil {
		t.Fatal("retry reused the incomplete destination; operator must select a new path")
	}
}

func TestRestoreSQLiteAbruptExitAfterReceiptHasVerifiedContents(t *testing.T) {
	if os.Getenv("NUCLEUS_TEST_CRASH_AFTER_RESTORE_RECEIPT") == "1" {
		source := os.Getenv("NUCLEUS_TEST_CRASH_AFTER_RESTORE_RECEIPT_SOURCE")
		destination := os.Getenv("NUCLEUS_TEST_CRASH_AFTER_RESTORE_RECEIPT_DESTINATION")
		ctx := crashAfterRestoreReceipt{Context: context.Background(), receiptPath: filepath.Join(destination, RestoreReceiptName)}
		_ = RestoreSQLite(ctx, source, destination)
		os.Exit(87) // Reaching this means the injected crash point was not observed.
	}

	ctx := context.Background()
	root := t.TempDir()
	source, err := makeCrashTestBackup(ctx, root)
	if err != nil {
		t.Fatal("create source backup:", err)
	}
	destination := filepath.Join(root, "receipt-crash-restore")
	command := exec.Command(os.Args[0], "-test.run=^TestRestoreSQLiteAbruptExitAfterReceiptHasVerifiedContents$")
	command.Env = append(os.Environ(),
		"NUCLEUS_TEST_CRASH_AFTER_RESTORE_RECEIPT=1",
		"NUCLEUS_TEST_CRASH_AFTER_RESTORE_RECEIPT_SOURCE="+source,
		"NUCLEUS_TEST_CRASH_AFTER_RESTORE_RECEIPT_DESTINATION="+destination,
	)
	err = command.Run()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 86 {
		t.Fatalf("restore subprocess exit = %v, want injected abrupt exit 86", err)
	}
	manifest, err := Verify(ctx, source)
	if err != nil {
		t.Fatal("verify source backup:", err)
	}
	if err := validateRestoredSQLite(ctx, filepath.Join(destination, DatabaseName), filepath.Join(destination, "storage"), manifest); err != nil {
		t.Fatalf("receipt exists but restored data did not verify: %v", err)
	}
	receiptBytes, err := os.ReadFile(filepath.Join(destination, RestoreReceiptName))
	if err != nil {
		t.Fatal("read completion receipt:", err)
	}
	var receipt RestoreReceipt
	if err := json.Unmarshal(receiptBytes, &receipt); err != nil {
		t.Fatal("decode completion receipt:", err)
	}
	if receipt.Version != manifestVer || receipt.DatabaseSHA != manifest.Database.SHA256 || receipt.ObjectCount != len(manifest.Objects) || receipt.VerifiedAt.IsZero() {
		t.Fatalf("completion receipt does not match verified restore: %+v", receipt)
	}
	if err := RestoreSQLite(ctx, source, destination); err == nil {
		t.Fatal("retry reused destination after receipt creation; operator must select a new path")
	}
}

func TestRestoreSQLiteAbruptExitAfterDirectorySyncIsComplete(t *testing.T) {
	if os.Getenv("NUCLEUS_TEST_CRASH_AFTER_RESTORE_SYNC") == "1" {
		source := os.Getenv("NUCLEUS_TEST_CRASH_AFTER_RESTORE_SYNC_SOURCE")
		destination := os.Getenv("NUCLEUS_TEST_CRASH_AFTER_RESTORE_SYNC_DESTINATION")
		ctx := &crashAfterRestoreDirectorySync{Context: context.Background(), receiptPath: filepath.Join(destination, RestoreReceiptName)}
		_ = RestoreSQLite(ctx, source, destination)
		os.Exit(87) // Reaching this means the injected crash point was not observed.
	}

	ctx := context.Background()
	root := t.TempDir()
	source, err := makeCrashTestBackup(ctx, root)
	if err != nil {
		t.Fatal("create source backup:", err)
	}
	destination := filepath.Join(root, "synced-crash-restore")
	command := exec.Command(os.Args[0], "-test.run=^TestRestoreSQLiteAbruptExitAfterDirectorySyncIsComplete$")
	command.Env = append(os.Environ(),
		"NUCLEUS_TEST_CRASH_AFTER_RESTORE_SYNC=1",
		"NUCLEUS_TEST_CRASH_AFTER_RESTORE_SYNC_SOURCE="+source,
		"NUCLEUS_TEST_CRASH_AFTER_RESTORE_SYNC_DESTINATION="+destination,
	)
	err = command.Run()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 86 {
		t.Fatalf("restore subprocess exit = %v, want injected abrupt exit 86", err)
	}
	manifest, err := Verify(ctx, source)
	if err != nil {
		t.Fatal("verify source backup:", err)
	}
	if err := validateRestoredSQLite(ctx, filepath.Join(destination, DatabaseName), filepath.Join(destination, "storage"), manifest); err != nil {
		t.Fatalf("restore after directory sync failed validation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destination, RestoreReceiptName)); err != nil {
		t.Fatalf("restore after directory sync lacks receipt: %v", err)
	}
}

type crashAfterRestoreDirectorySync struct {
	context.Context
	receiptPath string
	receiptSeen int
}

func (c *crashAfterRestoreDirectorySync) Err() error {
	if _, err := os.Stat(c.receiptPath); err == nil {
		c.receiptSeen++
		if c.receiptSeen == 2 {
			os.Exit(86)
		}
	}
	return c.Context.Err()
}

type crashAfterRestoreReceipt struct {
	context.Context
	receiptPath string
}

func (c crashAfterRestoreReceipt) Err() error {
	if _, err := os.Stat(c.receiptPath); err == nil {
		os.Exit(86)
	}
	return c.Context.Err()
}

func TestSQLiteBackupAbruptProcessExitLeavesUnverifiableBundle(t *testing.T) {
	if os.Getenv("NUCLEUS_TEST_CRASH_BACKUP") == "1" {
		databasePath := os.Getenv("NUCLEUS_TEST_CRASH_BACKUP_DATABASE")
		storagePath := os.Getenv("NUCLEUS_TEST_CRASH_BACKUP_STORAGE")
		destination := os.Getenv("NUCLEUS_TEST_CRASH_BACKUP_DESTINATION")
		database, err := sqlite.Open(context.Background(), databasePath)
		if err != nil {
			os.Exit(88)
		}
		blobs, err := local.New(storagePath)
		if err != nil {
			_ = database.Close()
			os.Exit(89)
		}
		ctx := crashAfterBackupManifestCreated{Context: context.Background(), manifestPath: filepath.Join(destination, ManifestName)}
		_ = CreateSQLite(ctx, database, blobs, destination)
		os.Exit(90) // Reaching this means the injected crash point was not observed.
	}

	ctx := context.Background()
	root := t.TempDir()
	source, err := makeCrashTestBackup(ctx, root)
	if err != nil {
		t.Fatal("create source backup:", err)
	}
	destination := filepath.Join(root, "crashed-backup")
	command := exec.Command(os.Args[0], "-test.run=^TestSQLiteBackupAbruptProcessExitLeavesUnverifiableBundle$")
	command.Env = append(os.Environ(),
		"NUCLEUS_TEST_CRASH_BACKUP=1",
		"NUCLEUS_TEST_CRASH_BACKUP_DATABASE="+filepath.Join(source, DatabaseName),
		"NUCLEUS_TEST_CRASH_BACKUP_STORAGE="+filepath.Join(root, "crash-source-storage"),
		"NUCLEUS_TEST_CRASH_BACKUP_DESTINATION="+destination,
	)
	err = command.Run()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 86 {
		t.Fatalf("backup subprocess exit = %v, want injected abrupt exit 86", err)
	}
	manifestPath := filepath.Join(destination, ManifestName)
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("expected crash to interrupt manifest creation: %v", err)
	}
	if _, err := Verify(ctx, destination); err == nil {
		t.Fatal("Verify accepted a backup interrupted during manifest creation")
	}
	retryDB, err := sqlite.Open(ctx, filepath.Join(source, DatabaseName))
	if err != nil {
		t.Fatal("open retry database:", err)
	}
	retryBlobs, err := local.New(filepath.Join(root, "crash-source-storage"))
	if err != nil {
		_ = retryDB.Close()
		t.Fatal("open retry object storage:", err)
	}
	retryErr := CreateSQLite(ctx, retryDB, retryBlobs, destination)
	closeErr := errors.Join(retryDB.Close(), retryBlobs.Close())
	if retryErr == nil {
		t.Fatal("CreateSQLite reused the incomplete destination; operator must select a new path")
	}
	if closeErr != nil {
		t.Fatal("close retry resources:", closeErr)
	}
}

func TestSQLiteBackupAbruptExitAfterDirectorySyncIsVerifiable(t *testing.T) {
	if os.Getenv("NUCLEUS_TEST_CRASH_AFTER_BACKUP_SYNC") == "1" {
		databasePath := os.Getenv("NUCLEUS_TEST_CRASH_AFTER_BACKUP_SYNC_DATABASE")
		storagePath := os.Getenv("NUCLEUS_TEST_CRASH_AFTER_BACKUP_SYNC_STORAGE")
		destination := os.Getenv("NUCLEUS_TEST_CRASH_AFTER_BACKUP_SYNC_DESTINATION")
		database, err := sqlite.Open(context.Background(), databasePath)
		if err != nil {
			os.Exit(88)
		}
		blobs, err := local.New(storagePath)
		if err != nil {
			_ = database.Close()
			os.Exit(89)
		}
		ctx := crashAfterBackupDirectorySync{Context: context.Background(), manifestPath: filepath.Join(destination, ManifestName)}
		_ = CreateSQLite(ctx, database, blobs, destination)
		os.Exit(90) // Reaching this means the injected crash point was not observed.
	}

	ctx := context.Background()
	root := t.TempDir()
	source, err := makeCrashTestBackup(ctx, root)
	if err != nil {
		t.Fatal("create source backup:", err)
	}
	destination := filepath.Join(root, "synced-crash-backup")
	command := exec.Command(os.Args[0], "-test.run=^TestSQLiteBackupAbruptExitAfterDirectorySyncIsVerifiable$")
	command.Env = append(os.Environ(),
		"NUCLEUS_TEST_CRASH_AFTER_BACKUP_SYNC=1",
		"NUCLEUS_TEST_CRASH_AFTER_BACKUP_SYNC_DATABASE="+filepath.Join(source, DatabaseName),
		"NUCLEUS_TEST_CRASH_AFTER_BACKUP_SYNC_STORAGE="+filepath.Join(root, "crash-source-storage"),
		"NUCLEUS_TEST_CRASH_AFTER_BACKUP_SYNC_DESTINATION="+destination,
	)
	err = command.Run()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 86 {
		t.Fatalf("backup subprocess exit = %v, want injected abrupt exit 86", err)
	}
	manifest, err := Verify(ctx, destination)
	if err != nil {
		t.Fatalf("backup after directory sync is not verifiable: %v", err)
	}
	if len(manifest.Objects) != 1 {
		t.Fatalf("verified backup contains %d objects; want 1", len(manifest.Objects))
	}
}

type crashAfterBackupDirectorySync struct {
	context.Context
	manifestPath string
}

func (c crashAfterBackupDirectorySync) Err() error {
	if info, err := os.Stat(c.manifestPath); err == nil && info.Size() > 0 {
		os.Exit(86)
	}
	return c.Context.Err()
}

func TestSQLiteBackupAbruptExitDuringObjectCopyLeavesNoManifest(t *testing.T) {
	if os.Getenv("NUCLEUS_TEST_CRASH_BACKUP_OBJECT") == "1" {
		databasePath := os.Getenv("NUCLEUS_TEST_CRASH_BACKUP_OBJECT_DATABASE")
		storagePath := os.Getenv("NUCLEUS_TEST_CRASH_BACKUP_OBJECT_STORAGE")
		destination := os.Getenv("NUCLEUS_TEST_CRASH_BACKUP_OBJECT_DESTINATION")
		database, err := sqlite.Open(context.Background(), databasePath)
		if err != nil {
			os.Exit(88)
		}
		blobs, err := local.New(storagePath)
		if err != nil {
			_ = database.Close()
			os.Exit(89)
		}
		crashingBlobs := crashDuringObjectCopy{BlobOpener: blobs}
		_ = CreateSQLite(context.Background(), database, crashingBlobs, destination)
		os.Exit(90) // Reaching this means the injected crash point was not observed.
	}

	ctx := context.Background()
	root := t.TempDir()
	source, err := makeCrashTestBackup(ctx, root)
	if err != nil {
		t.Fatal("create source backup:", err)
	}
	destination := filepath.Join(root, "object-crash-backup")
	command := exec.Command(os.Args[0], "-test.run=^TestSQLiteBackupAbruptExitDuringObjectCopyLeavesNoManifest$")
	command.Env = append(os.Environ(),
		"NUCLEUS_TEST_CRASH_BACKUP_OBJECT=1",
		"NUCLEUS_TEST_CRASH_BACKUP_OBJECT_DATABASE="+filepath.Join(source, DatabaseName),
		"NUCLEUS_TEST_CRASH_BACKUP_OBJECT_STORAGE="+filepath.Join(root, "crash-source-storage"),
		"NUCLEUS_TEST_CRASH_BACKUP_OBJECT_DESTINATION="+destination,
	)
	err = command.Run()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 86 {
		t.Fatalf("backup subprocess exit = %v, want injected abrupt exit 86", err)
	}
	manifestPath := filepath.Join(destination, ManifestName)
	if _, err := os.Stat(manifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted object copy unexpectedly left a manifest: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(destination, ObjectsDir))
	if err != nil || len(entries) != 1 {
		t.Fatalf("interrupted object directory entries = %d, %v; want one partial object", len(entries), err)
	}
	partialInfo, err := entries[0].Info()
	if err != nil || partialInfo.Size() <= 0 || partialInfo.Size() >= int64(len("crash injection object")) {
		t.Fatalf("interrupted object size = %v, %v; want a non-empty partial file", partialInfo, err)
	}
	if _, err := Verify(ctx, destination); err == nil {
		t.Fatal("Verify accepted a bundle without its manifest")
	}
}

func TestEncryptedSQLiteBackupAbruptExitKeepsPlaintextInsidePrivateIncompleteBundle(t *testing.T) {
	if os.Getenv("NUCLEUS_TEST_CRASH_ENCRYPTED_BACKUP") == "1" {
		databasePath := os.Getenv("NUCLEUS_TEST_CRASH_ENCRYPTED_BACKUP_DATABASE")
		storagePath := os.Getenv("NUCLEUS_TEST_CRASH_ENCRYPTED_BACKUP_STORAGE")
		destination := os.Getenv("NUCLEUS_TEST_CRASH_ENCRYPTED_BACKUP_DESTINATION")
		database, err := sqlite.Open(context.Background(), databasePath)
		if err != nil {
			os.Exit(88)
		}
		blobs, err := local.New(storagePath)
		if err != nil {
			_ = database.Close()
			os.Exit(89)
		}
		ctx := crashWhenPlainDatabaseStaged{Context: context.Background(), stagePath: filepath.Join(destination, ".staging", "database.sqlite")}
		_ = CreateSQLiteEncrypted(ctx, database, blobs, destination, "test-key", bytes.Repeat([]byte{0x59}, 32))
		os.Exit(90) // Reaching this means the injected abrupt exit was not observed.
	}

	ctx := context.Background()
	root := t.TempDir()
	source, err := makeCrashTestBackup(ctx, root)
	if err != nil {
		t.Fatal("create source backup:", err)
	}
	destination := filepath.Join(root, "crashed-encrypted-backup")
	command := exec.Command(os.Args[0], "-test.run=^TestEncryptedSQLiteBackupAbruptExitKeepsPlaintextInsidePrivateIncompleteBundle$")
	command.Env = append(os.Environ(),
		"NUCLEUS_TEST_CRASH_ENCRYPTED_BACKUP=1",
		"NUCLEUS_TEST_CRASH_ENCRYPTED_BACKUP_DATABASE="+filepath.Join(source, DatabaseName),
		"NUCLEUS_TEST_CRASH_ENCRYPTED_BACKUP_STORAGE="+filepath.Join(root, "crash-source-storage"),
		"NUCLEUS_TEST_CRASH_ENCRYPTED_BACKUP_DESTINATION="+destination,
	)
	err = command.Run()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 86 {
		t.Fatalf("encrypted backup subprocess exit = %v, want injected abrupt exit 86", err)
	}
	stageRoot := filepath.Join(destination, ".staging")
	stageInfo, err := os.Stat(stageRoot)
	if err != nil || (runtime.GOOS != "windows" && stageInfo.Mode().Perm()&0o077 != 0) {
		t.Fatalf("staging directory permissions = %v, %v; want owner-only", stageInfo, err)
	}
	plainPath := filepath.Join(stageRoot, "database.sqlite")
	plainInfo, err := os.Stat(plainPath)
	if err != nil || (runtime.GOOS != "windows" && plainInfo.Mode().Perm()&0o077 != 0) {
		t.Fatalf("interrupted plaintext snapshot permissions = %v, %v; want owner-only", plainInfo, err)
	}
	if _, err := VerifyEncrypted(ctx, destination, bytes.Repeat([]byte{0x59}, 32)); err == nil {
		t.Fatal("VerifyEncrypted accepted interrupted backup staging data")
	}
}

type crashWhenPlainDatabaseStaged struct {
	context.Context
	stagePath string
}

func (c crashWhenPlainDatabaseStaged) Err() error {
	if _, err := os.Stat(c.stagePath); err == nil {
		os.Exit(86)
	}
	return c.Context.Err()
}

type crashDuringObjectCopy struct {
	BlobOpener
}

func (c crashDuringObjectCopy) Open(ctx context.Context, key storage.BlobKey) (io.ReadCloser, error) {
	reader, err := c.BlobOpener.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	return &exitAfterPartialRead{ReadCloser: reader, limit: 8}, nil
}

type exitAfterPartialRead struct {
	io.ReadCloser
	limit int
	read  bool
}

func (r *exitAfterPartialRead) Read(p []byte) (int, error) {
	if r.read {
		os.Exit(86)
	}
	r.read = true
	if len(p) > r.limit {
		p = p[:r.limit]
	}
	return r.ReadCloser.Read(p)
}

func (c crashAfterBackupManifestCreated) Err() error {
	if _, err := os.Stat(c.manifestPath); err == nil {
		os.Exit(86)
	}
	return c.Context.Err()
}

type crashAfterBackupManifestCreated struct {
	context.Context
	manifestPath string
}

func makeCrashTestBackup(ctx context.Context, root string) (string, error) {
	database, err := sqlite.Open(ctx, filepath.Join(root, "crash-source.sqlite"))
	if err != nil {
		return "", err
	}
	defer database.Close()
	if err := sqlite.Migrate(ctx, database); err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	projectID, bucketID, blobID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := database.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, projectID, "crash-test", "Crash test", now); err != nil {
		return "", err
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES(?,?,?,1000,1,?)`, projectID, bucketID, "files", now); err != nil {
		return "", err
	}
	content := []byte("crash injection object")
	digest := sha256.Sum256(content)
	blobs, err := local.New(filepath.Join(root, "crash-source-storage"))
	if err != nil {
		return "", err
	}
	key := storage.BlobKey{ProjectID: projectID, ID: blobID}
	staged, err := blobs.Stage(ctx, key, bytes.NewReader(content), int64(len(content)))
	if err == nil {
		err = blobs.Commit(ctx, staged, key)
	}
	closeErr := blobs.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return "", err
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO objects(project_id,bucket_id,id,object_key,blob_id,size,digest,content_type,status,version,created_at) VALUES(?,?,?,?,?,?,?,'application/octet-stream','ready',1,?)`, projectID, bucketID, uuid.NewString(), "crash-object", blobID, len(content), digest[:], now); err != nil {
		return "", err
	}
	backupPath := filepath.Join(root, "crash-backup")
	blobs, err = local.New(filepath.Join(root, "crash-source-storage"))
	if err != nil {
		return "", err
	}
	backupErr := CreateSQLite(ctx, database, blobs, backupPath)
	return backupPath, errors.Join(backupErr, blobs.Close())
}

type crashAfterRestoreDatabaseCreated struct {
	context.Context
	databasePath string
}

func (c crashAfterRestoreDatabaseCreated) Err() error {
	if _, err := os.Stat(c.databasePath); err == nil {
		os.Exit(86)
	}
	return c.Context.Err()
}

// cancelWhenStageExists injects cancellation after restore has copied the
// database and created an object staging file, exercising rollback of partial
// installation state without timing-sensitive sleeps or large fixtures.
type cancelWhenStageExists struct {
	context.Context
	cancel   context.CancelFunc
	stageDir string
}

func (c cancelWhenStageExists) Err() error {
	if entries, err := os.ReadDir(c.stageDir); err == nil && len(entries) != 0 {
		c.cancel()
	}
	return c.Context.Err()
}

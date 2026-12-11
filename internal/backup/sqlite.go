// Package backup creates and verifies offline SQLite/local-storage bundles.
// PostgreSQL backups remain the responsibility of PostgreSQL backup tooling.
package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/backup/cryptostream"
	encryptedmanifest "github.com/k18labs/nucleus/internal/backup/cryptostream/manifest"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/local"
)

const (
	ManifestName       = "manifest.json"
	DatabaseName       = "database.sqlite"
	ObjectsDir         = "objects"
	RestoreReceiptName = "restore-verified.json"
	manifestVer        = 1
	copyBuffer         = 64 << 10
	maxObjects         = 100_000
	maxManifest        = 16 << 20
	maxObject          = 1 << 30
)

// readBoundedRegularFile reads a manifest only if the opened file is the same
// regular file inspected by Lstat, and never reads more than max+1 bytes.
func readBoundedRegularFile(path string, max int64) ([]byte, error) {
	if max < 0 || max == int64(^uint64(0)>>1) {
		return nil, errors.New("invalid file size limit")
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > max {
		return nil, errors.New("file is missing or invalid")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	opened, statErr := f.Stat()
	if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		_ = f.Close()
		return nil, errors.New("file changed while opening")
	}
	data, readErr := io.ReadAll(io.LimitReader(f, max+1))
	closeErr := f.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		clear(data)
		return nil, err
	}
	if int64(len(data)) > max || int64(len(data)) != before.Size() {
		clear(data)
		return nil, errors.New("file changed or exceeded its size limit while reading")
	}
	return data, nil
}

// readBoundedRegularFilePrefix reads at most prefix bytes after checking the
// opened descriptor still names the bounded regular file inspected by Lstat.
func readBoundedRegularFilePrefix(path string, max, prefix int64) ([]byte, error) {
	if max < 0 || max == int64(^uint64(0)>>1) || prefix < 0 || prefix > max {
		return nil, errors.New("invalid file size limit")
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > max {
		return nil, errors.New("file is missing or invalid")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	opened, statErr := f.Stat()
	if statErr != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) || opened.Size() != before.Size() {
		_ = f.Close()
		return nil, errors.New("file changed while opening")
	}
	limit := prefix
	if opened.Size() < limit {
		limit = opened.Size()
	}
	data, readErr := io.ReadAll(io.LimitReader(f, limit))
	after, afterErr := f.Stat()
	closeErr := f.Close()
	if err := errors.Join(readErr, afterErr, closeErr); err != nil {
		clear(data)
		return nil, err
	}
	if !os.SameFile(opened, after) || after.Size() != before.Size() || int64(len(data)) != limit {
		clear(data)
		return nil, errors.New("file changed while reading")
	}
	return data, nil
}

type Object struct {
	BlobID string `json:"blob_id"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	Version       int      `json:"version"`
	Database      Object   `json:"database"`
	Objects       []Object `json:"objects"`
	BundleID      string   `json:"bundle_id,omitempty"`
	EncryptionVer int      `json:"encryption_version,omitempty"`
}

type RestoreReceipt struct {
	Version     int       `json:"version"`
	DatabaseSHA string    `json:"database_sha256"`
	ObjectCount int       `json:"object_count"`
	VerifiedAt  time.Time `json:"verified_at"`
}

// BlobOpener provides safe, validated access to committed objects.
type BlobOpener interface {
	Open(context.Context, storage.BlobKey) (io.ReadCloser, error)
}

type SQLiteDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// CreateSQLite creates a private bundle in a new destination directory. The
// caller must hold nucleus's database and storage installation locks for the
// duration. The supplied database must be the SQLite database being backed up.
func CreateSQLite(ctx context.Context, db SQLiteDB, blobs BlobOpener, destination string) (err error) {
	return createSQLite(ctx, db, blobs, destination)
}

// CreateSQLiteEncrypted writes a version 2 encrypted SQLite/local-storage
// bundle. The caller must hold the installation locks for the operation.
func CreateSQLiteEncrypted(ctx context.Context, db SQLiteDB, blobs BlobOpener, destination string, keyID string, key []byte) (err error) {
	if ctx == nil || db == nil || blobs == nil || destination == "" || len(key) != 32 || !encryptedmanifest.ValidKeyID(keyID) {
		return errors.New("encrypted backup requires context, database, blob store, destination, and key")
	}
	bundleID := make([]byte, encryptedmanifest.BundleIDBytes)
	if _, err := io.ReadFull(rand.Reader, bundleID); err != nil {
		return fmt.Errorf("generate backup bundle ID: %w", err)
	}
	abs, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolve backup destination: %w", err)
	}
	parent := filepath.Dir(abs)
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() {
		return errors.New("backup destination parent must be an existing directory")
	}
	if _, err := os.Lstat(abs); err == nil {
		return errors.New("backup destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect backup destination: %w", err)
	}
	if err := mkdirPrivate(abs); err != nil {
		return fmt.Errorf("create backup destination: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			err = errors.Join(err, os.RemoveAll(abs))
		}
	}()
	objectsDir := filepath.Join(abs, ObjectsDir)
	if err := mkdirPrivate(objectsDir); err != nil {
		return fmt.Errorf("create backup objects directory: %w", err)
	}
	// Keep staging under the already private backup directory. If a process
	// crashes during encryption, the incomplete destination remains unusable
	// and cannot expose temporary plaintext to other local users.
	stageRoot := filepath.Join(abs, ".staging")
	if err := mkdirPrivate(stageRoot); err != nil {
		return fmt.Errorf("create private backup staging directory: %w", err)
	}
	if err := os.Chmod(stageRoot, 0o700); err != nil {
		return fmt.Errorf("secure backup staging directory: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(stageRoot)) }()
	databasePlain := filepath.Join(stageRoot, "database.sqlite")
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", databasePlain); err != nil {
		return fmt.Errorf("create consistent SQLite snapshot: %w", err)
	}
	if err := os.Chmod(databasePlain, 0o600); err != nil {
		return fmt.Errorf("secure SQLite snapshot: %w", err)
	}
	databaseRecord, err := hashFile(databasePlain)
	if err != nil {
		return fmt.Errorf("hash SQLite snapshot: %w", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT project_id, blob_id, size, digest FROM objects WHERE status='ready' ORDER BY blob_id`)
	if err != nil {
		return fmt.Errorf("list committed objects: %w", err)
	}
	objects := make([]Object, 0)
	for rows.Next() {
		var projectID, blobID string
		var size int64
		var digest []byte
		if err := rows.Scan(&projectID, &blobID, &size, &digest); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read committed object metadata: %w", err)
		}
		if len(objects) >= maxObjects || !(storage.BlobKey{ProjectID: projectID, ID: blobID}).Valid() || size < 0 || size > maxObject || len(digest) != sha256.Size {
			_ = rows.Close()
			return errors.New("database contains invalid or excessive committed object metadata")
		}
		if err := ctx.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		source, err := blobs.Open(ctx, storage.BlobKey{ProjectID: projectID, ID: blobID})
		if err != nil {
			_ = rows.Close()
			return errors.New("open committed object for backup")
		}
		plainPath := filepath.Join(stageRoot, blobID+".plain.tmp")
		plainFile, err := os.OpenFile(plainPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			_ = source.Close()
			_ = rows.Close()
			return fmt.Errorf("create temporary backup object: %w", err)
		}
		hasher := sha256.New()
		written, copyErr := io.CopyBuffer(io.MultiWriter(plainFile, hasher), io.LimitReader(source, size+1), make([]byte, copyBuffer))
		closeSourceErr := source.Close()
		syncErr := plainFile.Sync()
		closeFileErr := plainFile.Close()
		if err := errors.Join(copyErr, closeSourceErr, syncErr, closeFileErr); err != nil {
			_ = rows.Close()
			return fmt.Errorf("copy committed object: %w", err)
		}
		actualDigest := hasher.Sum(nil)
		if written != size || !equalBytes(actualDigest, digest) {
			_ = rows.Close()
			return errors.New("committed object bytes do not match database size and digest")
		}
		if err := encryptFile(ctx, filepath.Join(objectsDir, blobID), plainPath, key, bundleID, "objects/"+blobID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("encrypt committed object: %w", err)
		}
		if err := os.Remove(plainPath); err != nil {
			_ = rows.Close()
			return fmt.Errorf("remove temporary plaintext object: %w", err)
		}
		objects = append(objects, Object{BlobID: blobID, Size: size, SHA256: hex.EncodeToString(actualDigest)})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("finish committed object listing: %w", err)
	}
	if err := encryptFile(ctx, filepath.Join(abs, DatabaseName), databasePlain, key, bundleID, DatabaseName); err != nil {
		return fmt.Errorf("encrypt SQLite snapshot: %w", err)
	}
	if err := os.Remove(databasePlain); err != nil {
		return fmt.Errorf("remove temporary plaintext database: %w", err)
	}
	manifest := Manifest{Version: encryptedmanifest.Version, Database: databaseRecord, Objects: objects, BundleID: hex.EncodeToString(bundleID), EncryptionVer: encryptedmanifest.Version}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode encrypted backup manifest: %w", err)
	}
	manifestBytes, err := encryptedmanifest.SealJSON(manifestJSON, keyID, key, bundleID)
	clear(manifestJSON)
	if err != nil {
		return fmt.Errorf("encrypt backup manifest: %w", err)
	}
	if err := syncDirectory(objectsDir); err != nil {
		return fmt.Errorf("sync backup objects directory: %w", err)
	}
	if err := writeSyncedFile(filepath.Join(abs, ManifestName), manifestBytes); err != nil {
		return fmt.Errorf("write encrypted backup manifest: %w", err)
	}
	clear(manifestBytes)
	if err := syncDirectory(abs); err != nil {
		return fmt.Errorf("sync encrypted backup directory: %w", err)
	}
	if err := syncDirectory(parent); err != nil {
		return fmt.Errorf("sync backup parent directory: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("finalize encrypted backup: %w", err)
	}
	committed = true
	return nil
}

func createSQLite(ctx context.Context, db SQLiteDB, blobs BlobOpener, destination string) (err error) {
	if ctx == nil || db == nil || blobs == nil || destination == "" {
		return errors.New("backup requires context, database, blob store, and destination")
	}
	abs, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolve backup destination: %w", err)
	}
	parent := filepath.Dir(abs)
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() {
		return errors.New("backup destination parent must be an existing directory")
	}
	if _, err := os.Lstat(abs); err == nil {
		return errors.New("backup destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect backup destination: %w", err)
	}
	if err := mkdirPrivate(abs); err != nil {
		return fmt.Errorf("create backup destination: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			err = errors.Join(err, os.RemoveAll(abs))
		}
	}()
	if err := mkdirPrivate(filepath.Join(abs, ObjectsDir)); err != nil {
		return fmt.Errorf("create backup objects directory: %w", err)
	}
	databasePath := filepath.Join(abs, DatabaseName)
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", databasePath); err != nil {
		return fmt.Errorf("create consistent SQLite snapshot: %w", err)
	}
	if err := os.Chmod(databasePath, 0o600); err != nil {
		return fmt.Errorf("secure SQLite snapshot: %w", err)
	}
	if err := syncFile(databasePath); err != nil {
		return fmt.Errorf("sync SQLite snapshot: %w", err)
	}
	databaseRecord, err := hashFile(databasePath)
	if err != nil {
		return fmt.Errorf("hash SQLite snapshot: %w", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT project_id, blob_id, size, digest FROM objects WHERE status='ready' ORDER BY blob_id`)
	if err != nil {
		return fmt.Errorf("list committed objects: %w", err)
	}
	objects := make([]Object, 0)
	for rows.Next() {
		var projectID, blobID string
		var size int64
		var digest []byte
		if err := rows.Scan(&projectID, &blobID, &size, &digest); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read committed object metadata: %w", err)
		}
		if len(objects) >= maxObjects {
			_ = rows.Close()
			return fmt.Errorf("backup exceeds the %d-object manifest limit", maxObjects)
		}
		if err := ctx.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		key := storage.BlobKey{ProjectID: projectID, ID: blobID}
		if !key.Valid() || size < 0 || size > maxObject || len(digest) != sha256.Size {
			_ = rows.Close()
			return errors.New("database contains invalid committed object metadata")
		}
		source, err := blobs.Open(ctx, key)
		if err != nil {
			_ = rows.Close()
			return errors.New("open committed object for backup")
		}
		objectPath := filepath.Join(abs, ObjectsDir, blobID)
		file, err := os.OpenFile(objectPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			_ = source.Close()
			_ = rows.Close()
			return fmt.Errorf("create object backup: %w", err)
		}
		hasher := sha256.New()
		written, copyErr := io.CopyBuffer(io.MultiWriter(file, hasher), io.LimitReader(source, size+1), make([]byte, copyBuffer))
		closeSourceErr := source.Close()
		syncErr := file.Sync()
		closeFileErr := file.Close()
		if err := errors.Join(copyErr, closeSourceErr, syncErr, closeFileErr); err != nil {
			_ = rows.Close()
			return fmt.Errorf("copy committed object: %w", err)
		}
		actualDigest := hasher.Sum(nil)
		if written != size || !equalBytes(actualDigest, digest) {
			_ = rows.Close()
			return errors.New("committed object bytes do not match database size and digest")
		}
		objects = append(objects, Object{BlobID: blobID, Size: written, SHA256: hex.EncodeToString(actualDigest)})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("finish committed object listing: %w", err)
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].BlobID < objects[j].BlobID })
	manifest := Manifest{Version: manifestVer, Database: databaseRecord, Objects: objects}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("encode backup manifest: %w", err)
	}
	if len(data) > maxManifest {
		return fmt.Errorf("backup manifest exceeds the %d-byte limit", maxManifest)
	}
	if err := syncDirectory(filepath.Join(abs, ObjectsDir)); err != nil {
		return fmt.Errorf("sync backup object directory: %w", err)
	}
	manifestPath := filepath.Join(abs, ManifestName)
	file, err := os.OpenFile(manifestPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write backup manifest: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(fmt.Errorf("write backup manifest: %w", err), file.Close())
	}
	manifestData := append(data, '\n')
	_, writeErr := file.Write(manifestData)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("write backup manifest: %w", err)
	}
	if err := syncDirectory(abs); err != nil {
		return fmt.Errorf("sync backup directory: %w", err)
	}
	if err := syncDirectory(parent); err != nil {
		return fmt.Errorf("sync backup parent directory: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("finalize backup: %w", err)
	}
	committed = true
	return nil
}

// RestoreSQLite verifies a bundle, then copies its database and committed
// objects into a private new directory. The result uses database.sqlite and
// storage/ paths suitable for a manually reviewed SQLite/local configuration.
// It never replaces an existing installation directory.
func RestoreSQLite(ctx context.Context, source, destination string) (err error) {
	return restoreSQLite(ctx, source, destination)
}

// RestoreSQLiteEncrypted verifies and restores an encrypted bundle into a new
// private directory. The key must match the authenticated manifest key ID.
func RestoreSQLiteEncrypted(ctx context.Context, source, destination string, key []byte) error {
	if ctx == nil || source == "" || len(key) != 32 {
		return errors.New("encrypted restore requires context, source, and key")
	}
	absSource, err := filepath.Abs(source)
	if err != nil {
		return fmt.Errorf("resolve encrypted backup source: %w", err)
	}
	envelopeBytes, err := readBoundedRegularFile(filepath.Join(absSource, ManifestName), encryptedmanifest.PlainMaxBytes+128)
	if err != nil {
		return fmt.Errorf("read encrypted backup manifest: %w", err)
	}
	defer clear(envelopeBytes)
	return restoreSQLiteEncryptedEnvelope(ctx, absSource, destination, key, envelopeBytes)
}

func restoreSQLiteEncryptedEnvelope(ctx context.Context, absSource, destination string, key, envelopeBytes []byte) error {
	if ctx == nil || absSource == "" || destination == "" || len(key) != 32 {
		return errors.New("encrypted restore requires context, source, destination, and key")
	}
	manifest, err := verifyEncryptedEnvelope(ctx, absSource, key, envelopeBytes)
	if err != nil {
		return fmt.Errorf("verify encrypted backup before restore: %w", err)
	}
	absDestination, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolve encrypted restore destination: %w", err)
	}
	if pathsOverlap(absSource, absDestination) {
		return errors.New("restore destination must be separate from the backup bundle")
	}
	parent := filepath.Dir(absDestination)
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() {
		return errors.New("restore destination parent must be an existing directory")
	}
	if _, err := os.Lstat(absDestination); err == nil {
		return errors.New("restore destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect restore destination: %w", err)
	}
	if err := mkdirPrivate(absDestination); err != nil {
		return fmt.Errorf("create restore destination: %w", err)
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(absDestination)
		}
	}()
	bundleID, err := hex.DecodeString(manifest.BundleID)
	if err != nil || len(bundleID) != encryptedmanifest.BundleIDBytes {
		return errors.New("encrypted backup bundle ID is invalid")
	}
	databasePath := filepath.Join(absDestination, DatabaseName)
	databaseRecord, err := decryptFile(ctx, filepath.Join(absSource, DatabaseName), databasePath, key, bundleID, DatabaseName)
	if err != nil {
		return fmt.Errorf("restore encrypted SQLite database: %w", err)
	}
	if databaseRecord.Size != manifest.Database.Size || databaseRecord.SHA256 != manifest.Database.SHA256 {
		return errors.New("restored database does not match authenticated manifest")
	}
	storageRoot := filepath.Join(absDestination, "storage")
	blobs, err := local.New(storageRoot)
	if err != nil {
		return fmt.Errorf("initialize restored local storage: %w", err)
	}
	if err := restoreEncryptedObjects(ctx, filepath.Join(absSource, ObjectsDir), filepath.Join(absDestination, ".restore-objects"), databasePath, blobs, manifest, bundleID, key); err != nil {
		_ = blobs.Close()
		return fmt.Errorf("restore encrypted local objects: %w", err)
	}
	if err := blobs.Close(); err != nil {
		return fmt.Errorf("close restored local storage: %w", err)
	}
	if err := validateRestoredSQLite(ctx, databasePath, storageRoot, manifest); err != nil {
		return fmt.Errorf("verify restored installation: %w", err)
	}
	if err := syncDirectory(filepath.Join(storageRoot, ObjectsDir)); err != nil {
		return fmt.Errorf("sync restored objects: %w", err)
	}
	if err := syncDirectory(storageRoot); err != nil {
		return fmt.Errorf("sync restored storage: %w", err)
	}
	if err := syncDirectory(absDestination); err != nil {
		return fmt.Errorf("sync restore destination: %w", err)
	}
	receipt := RestoreReceipt{Version: encryptedmanifest.Version, DatabaseSHA: manifest.Database.SHA256, ObjectCount: len(manifest.Objects), VerifiedAt: time.Now().UTC()}
	receiptBytes, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return fmt.Errorf("encode restore verification receipt: %w", err)
	}
	if err := writeSyncedFile(filepath.Join(absDestination, RestoreReceiptName), append(receiptBytes, '\n')); err != nil {
		return fmt.Errorf("write restore verification receipt: %w", err)
	}
	if err := syncDirectory(absDestination); err != nil {
		return fmt.Errorf("sync restore destination: %w", err)
	}
	if err := syncDirectory(parent); err != nil {
		return fmt.Errorf("sync restore parent: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	complete = true
	return nil
}

// RestoreSQLiteEncryptedWithKeyring selects the historical key named by the
// bounded untrusted envelope header, then authenticates and restores the
// bundle. The selected key copy is cleared before return.
func RestoreSQLiteEncryptedWithKeyring(ctx context.Context, source, destination string, keyring *secrets.KeyringFile) (string, error) {
	if keyring == nil {
		return "", errors.New("encrypted backup keyring is unavailable")
	}
	absSource, err := filepath.Abs(source)
	if err != nil {
		return "", err
	}
	manifestPath := filepath.Join(absSource, ManifestName)
	data, err := readBoundedRegularFile(manifestPath, encryptedmanifest.PlainMaxBytes+128)
	if err != nil {
		return "", errors.New("read encrypted backup manifest")
	}
	defer clear(data)
	keyID, err := encryptedmanifest.KeyIDFromHeader(data)
	if err != nil {
		return "", err
	}
	key, ok := keyring.ByID(keyID)
	if !ok {
		return "", errors.New("encrypted backup key ID is not present in keyring")
	}
	defer clear(key.Bytes)
	absDestination, err := filepath.Abs(destination)
	if err != nil {
		return "", err
	}
	if err := restoreSQLiteEncryptedEnvelope(ctx, absSource, absDestination, key.Bytes, data); err != nil {
		return "", err
	}
	return keyID, nil
}

func restoreSQLite(ctx context.Context, source, destination string) (err error) {
	if ctx == nil || source == "" || destination == "" {
		return errors.New("restore requires context, backup source, and destination")
	}
	manifest, err := Verify(ctx, source)
	if err != nil {
		return fmt.Errorf("verify backup before restore: %w", err)
	}
	absSource, err := filepath.Abs(source)
	if err != nil {
		return fmt.Errorf("resolve backup source: %w", err)
	}
	absDestination, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolve restore destination: %w", err)
	}
	if pathsOverlap(absSource, absDestination) {
		return errors.New("restore destination must be separate from the backup bundle")
	}
	parent := filepath.Dir(absDestination)
	parentInfo, err := os.Stat(parent)
	if err != nil || !parentInfo.IsDir() {
		return errors.New("restore destination parent must be an existing directory")
	}
	if _, err := os.Lstat(absDestination); err == nil {
		return errors.New("restore destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect restore destination: %w", err)
	}
	if err := mkdirPrivate(absDestination); err != nil {
		return fmt.Errorf("create restore destination: %w", err)
	}
	complete := false
	defer func() {
		if !complete {
			err = errors.Join(err, os.RemoveAll(absDestination))
		}
	}()
	if err := copyVerifiedFile(ctx, filepath.Join(absSource, DatabaseName), filepath.Join(absDestination, DatabaseName), manifest.Database); err != nil {
		return fmt.Errorf("restore SQLite database: %w", err)
	}
	storageRoot := filepath.Join(absDestination, "storage")
	if err := mkdirPrivate(storageRoot); err != nil {
		return fmt.Errorf("create restored storage root: %w", err)
	}
	blobs, err := local.New(storageRoot)
	if err != nil {
		return fmt.Errorf("initialize restored local storage: %w", err)
	}
	if err := restoreObjects(ctx, filepath.Join(absDestination, DatabaseName), filepath.Join(absSource, ObjectsDir), blobs, manifest); err != nil {
		_ = blobs.Close()
		return fmt.Errorf("restore local objects: %w", err)
	}
	if err := blobs.Close(); err != nil {
		return fmt.Errorf("close restored local storage: %w", err)
	}
	if err := validateRestoredSQLite(ctx, filepath.Join(absDestination, DatabaseName), storageRoot, manifest); err != nil {
		return fmt.Errorf("verify restored installation: %w", err)
	}
	if err := syncDirectory(filepath.Join(storageRoot, ObjectsDir)); err != nil {
		return fmt.Errorf("sync restored objects: %w", err)
	}
	if err := syncDirectory(storageRoot); err != nil {
		return fmt.Errorf("sync restored storage: %w", err)
	}
	if err := syncDirectory(absDestination); err != nil {
		return fmt.Errorf("sync restore destination: %w", err)
	}
	receipt := RestoreReceipt{Version: manifestVer, DatabaseSHA: manifest.Database.SHA256, ObjectCount: len(manifest.Objects), VerifiedAt: time.Now().UTC()}
	receiptBytes, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return fmt.Errorf("encode restore receipt: %w", err)
	}
	if err := writeSyncedFile(filepath.Join(absDestination, RestoreReceiptName), append(receiptBytes, '\n')); err != nil {
		return fmt.Errorf("write restore verification receipt: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("finalize restore: %w", err)
	}
	if err := syncDirectory(absDestination); err != nil {
		return fmt.Errorf("sync restore destination: %w", err)
	}
	if err := syncDirectory(parent); err != nil {
		return fmt.Errorf("sync restore parent: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("finalize restore: %w", err)
	}
	complete = true
	return nil
}

// Verify checks the bundle's manifest, every listed checksum, SQLite database
// integrity, and foreign-key integrity before the bundle can be restored.
func Verify(ctx context.Context, directory string) (Manifest, error) {
	return verify(ctx, directory)
}

// VerifyEncrypted authenticates and verifies a version 2 encrypted bundle.
// The key must be selected from the protected keyring using the untrusted key
// ID returned by encryptedmanifest.KeyIDFromHeader, then validated by Open.
func VerifyEncrypted(ctx context.Context, directory string, key []byte) (Manifest, error) {
	if ctx == nil || directory == "" || len(key) != 32 {
		return Manifest{}, errors.New("encrypted backup verification requires context, directory, and key")
	}
	root, err := filepath.Abs(directory)
	if err != nil {
		return Manifest{}, fmt.Errorf("resolve encrypted backup directory: %w", err)
	}
	envelopeBytes, err := readBoundedRegularFile(filepath.Join(root, ManifestName), encryptedmanifest.PlainMaxBytes+128)
	if err != nil {
		return Manifest{}, fmt.Errorf("read encrypted backup manifest: %w", err)
	}
	defer clear(envelopeBytes)
	return verifyEncryptedEnvelope(ctx, root, key, envelopeBytes)
}

func verifyEncryptedEnvelope(ctx context.Context, root string, key, envelopeBytes []byte) (Manifest, error) {
	var manifest Manifest
	if ctx == nil || root == "" || len(key) != 32 {
		return manifest, errors.New("encrypted backup verification requires context, directory, and key")
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return manifest, errors.New("encrypted backup path must be a real directory")
	}
	envelope, decoded, err := encryptedmanifest.Open[Manifest](envelopeBytes, key)
	if err != nil {
		return manifest, err
	}
	defer clear(envelope.Plaintext)
	manifest = decoded
	if manifest.Version != encryptedmanifest.Version || manifest.EncryptionVer != encryptedmanifest.Version || manifest.BundleID != hex.EncodeToString(envelope.BundleID[:]) || !validDigest(manifest.Database.SHA256) || manifest.Database.Size < 0 || manifest.Objects == nil || len(manifest.Objects) > maxObjects {
		return Manifest{}, errors.New("encrypted backup manifest has unsupported or invalid fields")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 3 {
		return Manifest{}, errors.New("encrypted backup directory contains missing or unexpected entries")
	}
	allowed := map[string]struct{}{DatabaseName: {}, ManifestName: {}, ObjectsDir: {}}
	for _, entry := range entries {
		if _, ok := allowed[entry.Name()]; !ok {
			return Manifest{}, errors.New("encrypted backup directory contains missing or unexpected entries")
		}
	}
	objectsRoot := filepath.Join(root, ObjectsDir)
	objectsInfo, err := os.Lstat(objectsRoot)
	if err != nil || !objectsInfo.IsDir() || objectsInfo.Mode()&os.ModeSymlink != 0 {
		return Manifest{}, errors.New("encrypted backup objects path is invalid")
	}
	objectEntries, err := os.ReadDir(objectsRoot)
	if err != nil || len(objectEntries) != len(manifest.Objects) {
		return Manifest{}, errors.New("encrypted backup objects do not match the manifest")
	}
	seen := make(map[string]struct{}, len(manifest.Objects))
	for _, object := range manifest.Objects {
		if object.BlobID == "" || filepath.Base(object.BlobID) != object.BlobID || object.Size < 0 || object.Size > maxObject || !validDigest(object.SHA256) {
			return Manifest{}, errors.New("encrypted backup manifest contains invalid object metadata")
		}
		if _, duplicate := seen[object.BlobID]; duplicate {
			return Manifest{}, errors.New("encrypted backup manifest contains duplicate object IDs")
		}
		seen[object.BlobID] = struct{}{}
	}
	for _, entry := range objectEntries {
		if _, ok := seen[entry.Name()]; !ok || !entry.Type().IsRegular() {
			return Manifest{}, errors.New("encrypted backup objects do not match the manifest")
		}
	}
	tempRoot, err := os.MkdirTemp("", "nucleus-backup-verify-")
	if err != nil {
		return Manifest{}, fmt.Errorf("create encrypted backup verification workspace: %w", err)
	}
	defer os.RemoveAll(tempRoot)
	if err := os.Chmod(tempRoot, 0o700); err != nil {
		return Manifest{}, fmt.Errorf("secure encrypted backup verification workspace: %w", err)
	}
	plainDB := filepath.Join(tempRoot, DatabaseName)
	actualDB, err := decryptFile(ctx, filepath.Join(root, DatabaseName), plainDB, key, envelope.BundleID[:], DatabaseName)
	if err != nil {
		return Manifest{}, fmt.Errorf("decrypt encrypted backup database: %w", err)
	}
	if actualDB.Size != manifest.Database.Size || actualDB.SHA256 != manifest.Database.SHA256 {
		return Manifest{}, errors.New("decrypted database does not match authenticated manifest")
	}
	plainObjects := filepath.Join(tempRoot, ObjectsDir)
	if err := os.Mkdir(plainObjects, 0o700); err != nil {
		return Manifest{}, err
	}
	for _, object := range manifest.Objects {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		actual, err := decryptFile(ctx, filepath.Join(objectsRoot, object.BlobID), filepath.Join(plainObjects, object.BlobID), key, envelope.BundleID[:], "objects/"+object.BlobID)
		if err != nil {
			return Manifest{}, fmt.Errorf("decrypt encrypted backup object: %w", err)
		}
		if actual.Size != object.Size || actual.SHA256 != object.SHA256 {
			return Manifest{}, errors.New("decrypted object does not match authenticated manifest")
		}
	}
	if err := verifyPlainFiles(ctx, tempRoot, manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// VerifyEncryptedWithKeyring reads only the bounded envelope header to select
// a keyring entry, then authenticates before returning any manifest metadata.
func VerifyEncryptedWithKeyring(ctx context.Context, directory string, keyring *secrets.KeyringFile) (Manifest, string, error) {
	var manifest Manifest
	if keyring == nil {
		return manifest, "", errors.New("encrypted backup keyring is unavailable")
	}
	root, err := filepath.Abs(directory)
	if err != nil {
		return manifest, "", err
	}
	manifestPath := filepath.Join(root, ManifestName)
	data, err := readBoundedRegularFile(manifestPath, encryptedmanifest.PlainMaxBytes+128)
	if err != nil {
		return manifest, "", errors.New("encrypted backup manifest is missing or invalid")
	}
	defer clear(data)
	keyID, err := encryptedmanifest.KeyIDFromHeader(data)
	if err != nil {
		return manifest, "", err
	}
	key, ok := keyring.ByID(keyID)
	if !ok {
		return manifest, "", errors.New("encrypted backup key ID is not present in keyring")
	}
	defer clear(key.Bytes)
	manifest, err = verifyEncryptedEnvelope(ctx, root, key.Bytes, data)
	return manifest, keyID, err
}

// EncryptedKeyID reports whether a bundle has the version 2 manifest magic
// and returns its bounded key ID. The returned ID is untrusted until the
// bundle is authenticated by VerifyEncryptedWithKeyring.
func EncryptedKeyID(directory string) (string, bool, error) {
	manifestPath := filepath.Join(directory, ManifestName)
	header, err := readBoundedRegularFilePrefix(manifestPath, encryptedmanifest.PlainMaxBytes+128, 13+encryptedmanifest.KeyIDMaxBytes+encryptedmanifest.BundleIDBytes+12+4+1)
	if err != nil {
		return "", false, errors.New("backup manifest is missing or invalid")
	}
	defer clear(header)
	if len(header) >= 8 && string(header[:8]) != "NUCBK002" {
		return "", false, nil
	}
	keyID, err := encryptedmanifest.KeyIDFromHeader(header)
	if err != nil {
		return "", false, err
	}
	return keyID, true, nil
}

func verifyPlainFiles(ctx context.Context, root string, manifest Manifest) error {
	if err := verifyFile(filepath.Join(root, DatabaseName), manifest.Database); err != nil {
		return err
	}
	database, err := sqlite.OpenReadOnly(ctx, filepath.Join(root, DatabaseName))
	if err != nil {
		return fmt.Errorf("open SQLite backup for verification: %w", err)
	}
	defer database.Close()
	var integrity string
	if err := database.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return errors.New("SQLite backup integrity check failed")
	}
	rows, err := database.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return errors.New("SQLite backup foreign-key check failed")
	}
	if rows.Next() || rows.Err() != nil {
		_ = rows.Close()
		return errors.New("SQLite backup contains a foreign-key violation")
	}
	if err := rows.Close(); err != nil {
		return err
	}
	rows, err = database.QueryContext(ctx, `SELECT blob_id, size, digest FROM objects WHERE status='ready' ORDER BY blob_id`)
	if err != nil {
		return errors.New("SQLite backup object metadata check failed")
	}
	defer rows.Close()
	index := 0
	for rows.Next() {
		var blobID string
		var size int64
		var digest []byte
		if err := rows.Scan(&blobID, &size, &digest); err != nil || index >= len(manifest.Objects) {
			return errors.New("SQLite backup object metadata does not match its manifest")
		}
		object := manifest.Objects[index]
		if blobID != object.BlobID || size != object.Size || hex.EncodeToString(digest) != object.SHA256 {
			return errors.New("SQLite backup object metadata does not match its manifest")
		}
		if err := verifyFile(filepath.Join(root, ObjectsDir, blobID), object); err != nil {
			return err
		}
		index++
	}
	if err := rows.Err(); err != nil || index != len(manifest.Objects) {
		return errors.New("SQLite backup object metadata does not match its manifest")
	}
	return nil
}

func verify(ctx context.Context, directory string) (Manifest, error) {
	var manifest Manifest
	if ctx == nil || directory == "" {
		return manifest, errors.New("backup verification requires context and directory")
	}
	root, err := filepath.Abs(directory)
	if err != nil {
		return manifest, fmt.Errorf("resolve backup directory: %w", err)
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return manifest, errors.New("backup path must be a real directory")
	}
	manifestPath := filepath.Join(root, ManifestName)
	data, err := readBoundedRegularFile(manifestPath, maxManifest)
	if err != nil {
		return manifest, fmt.Errorf("read backup manifest: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := rejectDuplicateJSON(decoder, 0); err != nil {
		return manifest, errors.New("backup manifest is malformed")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return manifest, errors.New("backup manifest contains trailing data")
	}
	decoder = json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, errors.New("backup manifest is malformed")
	}
	if manifest.Version != manifestVer || !validDigest(manifest.Database.SHA256) || manifest.Database.Size < 0 || manifest.Objects == nil || len(manifest.Objects) > maxObjects {
		return Manifest{}, errors.New("backup manifest has unsupported or invalid fields")
	}
	if err := verifyFile(filepath.Join(root, DatabaseName), manifest.Database); err != nil {
		return Manifest{}, err
	}
	rootEntries, err := os.ReadDir(root)
	if err != nil || len(rootEntries) != 3 {
		return Manifest{}, errors.New("backup directory contains missing or unexpected entries")
	}
	rootNames := map[string]struct{}{DatabaseName: {}, ManifestName: {}, ObjectsDir: {}}
	for _, entry := range rootEntries {
		if _, ok := rootNames[entry.Name()]; !ok {
			return Manifest{}, errors.New("backup directory contains missing or unexpected entries")
		}
	}
	objectsInfo, err := os.Lstat(filepath.Join(root, ObjectsDir))
	if err != nil || !objectsInfo.IsDir() || objectsInfo.Mode()&os.ModeSymlink != 0 {
		return Manifest{}, errors.New("backup objects path must be a real directory")
	}
	seen := make(map[string]struct{}, len(manifest.Objects))
	for _, object := range manifest.Objects {
		if object.BlobID == "" || filepath.Base(object.BlobID) != object.BlobID || object.Size < 0 || object.Size > maxObject || !validDigest(object.SHA256) {
			return Manifest{}, errors.New("backup manifest contains invalid object metadata")
		}
		if _, ok := seen[object.BlobID]; ok {
			return Manifest{}, errors.New("backup manifest contains duplicate object IDs")
		}
		seen[object.BlobID] = struct{}{}
		if err := verifyFile(filepath.Join(root, ObjectsDir, object.BlobID), object); err != nil {
			return Manifest{}, err
		}
	}
	objectEntries, err := os.ReadDir(filepath.Join(root, ObjectsDir))
	if err != nil || len(objectEntries) != len(seen) {
		return Manifest{}, errors.New("backup objects directory does not match its manifest")
	}
	for _, entry := range objectEntries {
		if _, ok := seen[entry.Name()]; !ok || !entry.Type().IsRegular() {
			return Manifest{}, errors.New("backup objects directory does not match its manifest")
		}
	}
	database, err := sqlite.OpenReadOnly(ctx, filepath.Join(root, DatabaseName))
	if err != nil {
		return Manifest{}, fmt.Errorf("open SQLite backup for verification: %w", err)
	}
	defer database.Close()
	var integrity string
	if err := database.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return Manifest{}, errors.New("SQLite backup integrity check failed")
	}
	rows, err := database.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return Manifest{}, errors.New("SQLite backup foreign-key check failed")
	}
	defer rows.Close()
	if rows.Next() {
		return Manifest{}, errors.New("SQLite backup contains a foreign-key violation")
	}
	if err := rows.Err(); err != nil {
		return Manifest{}, errors.New("SQLite backup foreign-key check failed")
	}
	if err := rows.Close(); err != nil {
		return Manifest{}, errors.New("SQLite backup foreign-key check failed")
	}
	rows, err = database.QueryContext(ctx, `SELECT blob_id, size, digest FROM objects WHERE status='ready' ORDER BY blob_id`)
	if err != nil {
		return Manifest{}, errors.New("SQLite backup object metadata check failed")
	}
	defer rows.Close()
	objectIndex := 0
	for rows.Next() {
		var blobID string
		var size int64
		var digest []byte
		if err := rows.Scan(&blobID, &size, &digest); err != nil || objectIndex >= len(manifest.Objects) {
			return Manifest{}, errors.New("SQLite backup object metadata does not match its manifest")
		}
		object := manifest.Objects[objectIndex]
		if blobID != object.BlobID || size != object.Size || hex.EncodeToString(digest) != object.SHA256 {
			return Manifest{}, errors.New("SQLite backup object metadata does not match its manifest")
		}
		objectIndex++
	}
	if err := rows.Err(); err != nil || objectIndex != len(manifest.Objects) {
		return Manifest{}, errors.New("SQLite backup object metadata does not match its manifest")
	}
	return manifest, nil
}

// PruneVerified removes verified backup bundles from a dedicated backup
// directory, retaining the newest keep bundles by modification time. Entries
// must be real child directories; symlinks and any bundle that fails full
// verification cause the operation to stop without deleting that entry.
func PruneVerified(ctx context.Context, root string, keep int) (int, error) {
	return PruneVerifiedWith(ctx, root, keep, func(ctx context.Context, path string) error {
		_, err := Verify(ctx, path)
		return err
	})
}

// PruneVerifiedWith applies retention after every direct child has passed the
// supplied full-bundle verifier. Encrypted bundle callers must authenticate
// with the matching keyring before this function removes anything.
func PruneVerifiedWith(ctx context.Context, root string, keep int, verifyBundle func(context.Context, string) error) (int, error) {
	if ctx == nil || strings.TrimSpace(root) == "" || keep < 1 || keep > 10000 || verifyBundle == nil {
		return 0, errors.New("backup prune requires a directory and keep count between 1 and 10000")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return 0, fmt.Errorf("resolve backup retention directory: %w", err)
	}
	info, err := os.Lstat(absRoot)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return 0, errors.New("backup retention path must be a real directory")
	}
	rootInfo := info
	entries, err := os.ReadDir(absRoot)
	if err != nil {
		return 0, fmt.Errorf("list backup retention directory: %w", err)
	}
	type candidate struct {
		path string
		name string
		mod  time.Time
		info os.FileInfo
	}
	verified := make([]candidate, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		path := filepath.Join(absRoot, entry.Name())
		entryInfo, err := os.Lstat(path)
		if err != nil || !entryInfo.IsDir() || entryInfo.Mode()&os.ModeSymlink != 0 {
			return 0, fmt.Errorf("backup retention directory contains a non-bundle entry %q", entry.Name())
		}
		if err := verifyBundle(ctx, path); err != nil {
			return 0, fmt.Errorf("refuse to prune unverified entry %q", entry.Name())
		}
		verified = append(verified, candidate{path: path, name: entry.Name(), mod: entryInfo.ModTime(), info: entryInfo})
	}
	sort.Slice(verified, func(i, j int) bool {
		if verified[i].mod.Equal(verified[j].mod) {
			return verified[i].name > verified[j].name
		}
		return verified[i].mod.After(verified[j].mod)
	})
	removed := 0
	for _, old := range verified[min(keep, len(verified)):] {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		currentRoot, err := os.Lstat(absRoot)
		if err != nil || !currentRoot.IsDir() || currentRoot.Mode()&os.ModeSymlink != 0 || !os.SameFile(rootInfo, currentRoot) {
			return removed, errors.New("refuse to prune after backup retention directory changed")
		}
		current, err := os.Lstat(old.path)
		if err != nil || !current.IsDir() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(old.info, current) || !current.ModTime().Equal(old.mod) {
			return removed, fmt.Errorf("refuse to remove backup entry %q after directory changed", old.name)
		}
		// Recheck the parent after checking the child so a replacement between
		// those path lookups cannot redirect RemoveAll into another directory.
		currentRoot, err = os.Lstat(absRoot)
		if err != nil || !currentRoot.IsDir() || currentRoot.Mode()&os.ModeSymlink != 0 || !os.SameFile(rootInfo, currentRoot) {
			return removed, errors.New("refuse to prune after backup retention directory changed")
		}
		if err := os.RemoveAll(old.path); err != nil {
			return removed, fmt.Errorf("remove expired verified backup %q: %w", old.name, err)
		}
		removed++
	}
	if removed > 0 {
		if err := syncDirectory(absRoot); err != nil {
			return removed, fmt.Errorf("sync backup retention directory: %w", err)
		}
	}
	return removed, nil
}

func rejectDuplicateJSON(decoder *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("backup manifest nesting exceeds limit")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("invalid object key")
			}
			if _, exists := seen[key]; exists {
				return errors.New("duplicate object key")
			}
			seen[key] = struct{}{}
			if err := rejectDuplicateJSON(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	case '[':
		for decoder.More() {
			if err := rejectDuplicateJSON(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	default:
		return errors.New("unexpected JSON delimiter")
	}
}

func pathsOverlap(source, destination string) bool {
	realSource, err := filepath.EvalSymlinks(source)
	if err != nil {
		return true
	}
	absDestination, err := filepath.Abs(destination)
	if err != nil {
		return true
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absDestination))
	if err != nil {
		return true
	}
	realDestination := filepath.Join(parent, filepath.Base(absDestination))
	return pathWithin(realSource, realDestination) || pathWithin(realDestination, realSource)
}

func pathWithin(root, candidate string) bool {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	return relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func copyVerifiedFile(ctx context.Context, sourcePath, destinationPath string, expected Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sourceInfo, err := os.Lstat(sourcePath)
	if err != nil || !sourceInfo.Mode().IsRegular() {
		return errors.New("source file is missing or not regular")
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	destination, err := os.OpenFile(destinationPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = source.Close()
		return err
	}
	hasher := sha256.New()
	reader := contextReader{ctx: ctx, reader: io.LimitReader(source, expected.Size+1)}
	written, copyErr := io.CopyBuffer(io.MultiWriter(destination, hasher), reader, make([]byte, copyBuffer))
	syncErr := destination.Sync()
	closeSourceErr := source.Close()
	closeDestinationErr := destination.Close()
	if err := errors.Join(copyErr, syncErr, closeSourceErr, closeDestinationErr); err != nil {
		return err
	}
	if written != expected.Size || hex.EncodeToString(hasher.Sum(nil)) != expected.SHA256 {
		return errors.New("copied file does not match its verified checksum and size")
	}
	return nil
}

func encryptFile(ctx context.Context, destinationPath, sourcePath string, key, bundleID []byte, logicalPath string) (err error) {
	sourceInfo, err := os.Lstat(sourcePath)
	if err != nil || !sourceInfo.Mode().IsRegular() {
		return errors.New("plaintext backup source is missing or not regular")
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	destination, err := os.OpenFile(destinationPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = source.Close()
		return err
	}
	complete := false
	defer func() {
		if !complete {
			err = errors.Join(err, os.Remove(destinationPath))
		}
	}()
	if err = cryptostream.Encrypt(ctx, destination, source, key, bundleID, logicalPath); err != nil {
		return err
	}
	if err = errors.Join(source.Close(), destination.Sync(), destination.Close()); err != nil {
		return err
	}
	complete = true
	return nil
}

func decryptFile(ctx context.Context, sourcePath, destinationPath string, key, bundleID []byte, logicalPath string) (record Object, err error) {
	sourceInfo, err := os.Lstat(sourcePath)
	if err != nil || !sourceInfo.Mode().IsRegular() {
		return Object{}, errors.New("encrypted backup payload is missing or not regular")
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return Object{}, err
	}
	destination, err := os.OpenFile(destinationPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = source.Close()
		return Object{}, err
	}
	complete := false
	defer func() {
		if !complete {
			err = errors.Join(err, os.Remove(destinationPath))
		}
	}()
	hasher := sha256.New()
	written, decryptErr := cryptostream.Decrypt(ctx, io.MultiWriter(destination, hasher), source, key, bundleID, logicalPath)
	closeErr := source.Close()
	syncErr := destination.Sync()
	closeDestinationErr := destination.Close()
	if err := errors.Join(decryptErr, closeErr, syncErr, closeDestinationErr); err != nil {
		return Object{}, err
	}
	complete = true
	return Object{Size: written, SHA256: hex.EncodeToString(hasher.Sum(nil))}, nil
}

func restoreObjects(ctx context.Context, databasePath, sourceObjects string, blobs *local.Adapter, manifest Manifest) error {
	database, err := sqlite.OpenReadOnly(ctx, databasePath)
	if err != nil {
		return err
	}
	defer database.Close()
	want := make(map[string]Object, len(manifest.Objects))
	for _, object := range manifest.Objects {
		want[object.BlobID] = object
	}
	rows, err := database.QueryContext(ctx, `SELECT project_id, blob_id, size, digest FROM objects WHERE status='ready' ORDER BY blob_id`)
	if err != nil {
		return err
	}
	count := 0
	for rows.Next() {
		var projectID, blobID string
		var size int64
		var digest []byte
		if err := rows.Scan(&projectID, &blobID, &size, &digest); err != nil {
			_ = rows.Close()
			return err
		}
		object, ok := want[blobID]
		if !ok || object.Size != size || object.SHA256 != hex.EncodeToString(digest) {
			_ = rows.Close()
			return errors.New("restored object metadata does not match the backup manifest")
		}
		if err := ctx.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		sourcePath := filepath.Join(sourceObjects, blobID)
		info, err := os.Lstat(sourcePath)
		if err != nil || !info.Mode().IsRegular() || info.Size() != size {
			_ = rows.Close()
			return errors.New("backup object source is missing or invalid")
		}
		source, err := os.Open(sourcePath)
		if err != nil {
			_ = rows.Close()
			return errors.New("open backup object source")
		}
		key := storage.BlobKey{ProjectID: projectID, ID: blobID}
		staged, stageErr := blobs.Stage(ctx, key, source, size)
		closeErr := source.Close()
		if err := errors.Join(stageErr, closeErr); err != nil {
			_ = rows.Close()
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return errors.New("stage backup object")
		}
		stagedDigest := staged.Digest()
		if staged.Size() != size || hex.EncodeToString(stagedDigest[:]) != object.SHA256 {
			_ = blobs.Discard(ctx, staged)
			_ = rows.Close()
			return errors.New("backup object changed during restore")
		}
		if err := blobs.Commit(ctx, staged, key); err != nil {
			_ = blobs.Discard(ctx, staged)
			_ = rows.Close()
			return errors.New("commit restored object")
		}
		count++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if count != len(manifest.Objects) {
		return errors.New("restored object count does not match the backup manifest")
	}
	return nil
}

func restoreEncryptedObjects(ctx context.Context, sourceObjects, temporaryObjects, databasePath string, blobs *local.Adapter, manifest Manifest, bundleID, key []byte) error {
	database, err := sqlite.OpenReadOnly(ctx, databasePath)
	if err != nil {
		return err
	}
	defer database.Close()
	if err := os.Mkdir(temporaryObjects, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(temporaryObjects)
	want := make(map[string]Object, len(manifest.Objects))
	for _, object := range manifest.Objects {
		want[object.BlobID] = object
	}
	rows, err := database.QueryContext(ctx, `SELECT project_id, blob_id, size, digest FROM objects WHERE status='ready' ORDER BY blob_id`)
	if err != nil {
		return err
	}
	count := 0
	for rows.Next() {
		var projectID, blobID string
		var size int64
		var digest []byte
		if err := rows.Scan(&projectID, &blobID, &size, &digest); err != nil {
			_ = rows.Close()
			return err
		}
		object, ok := want[blobID]
		if !ok || object.Size != size || object.SHA256 != hex.EncodeToString(digest) {
			_ = rows.Close()
			return errors.New("restored object metadata does not match authenticated manifest")
		}
		sourcePath := filepath.Join(sourceObjects, blobID)
		info, err := os.Lstat(sourcePath)
		if err != nil || !info.Mode().IsRegular() {
			_ = rows.Close()
			return errors.New("encrypted backup object is missing or invalid")
		}
		source, err := os.Open(sourcePath)
		if err != nil {
			_ = rows.Close()
			return err
		}
		plainPath := filepath.Join(temporaryObjects, blobID)
		plainRecord, decryptErr := decryptFile(ctx, sourcePath, plainPath, key, bundleID, "objects/"+blobID)
		closeErr := source.Close()
		if err := errors.Join(decryptErr, closeErr); err != nil {
			_ = rows.Close()
			return err
		}
		if plainRecord.Size != size || plainRecord.SHA256 != object.SHA256 {
			_ = rows.Close()
			return errors.New("decrypted object does not match authenticated manifest")
		}
		plain, err := os.Open(plainPath)
		if err != nil {
			_ = rows.Close()
			return err
		}
		objectKey := storage.BlobKey{ProjectID: projectID, ID: blobID}
		staged, stageErr := blobs.Stage(ctx, objectKey, plain, size)
		stageCloseErr := plain.Close()
		if err := errors.Join(stageErr, stageCloseErr); err != nil {
			_ = rows.Close()
			return err
		}
		stagedDigest := staged.Digest()
		if staged.Size() != size || hex.EncodeToString(stagedDigest[:]) != object.SHA256 {
			_ = blobs.Discard(ctx, staged)
			_ = rows.Close()
			return errors.New("decrypted object does not match authenticated manifest")
		}
		if err := blobs.Commit(ctx, staged, objectKey); err != nil {
			_ = blobs.Discard(ctx, staged)
			_ = rows.Close()
			return err
		}
		count++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if count != len(manifest.Objects) {
		return errors.New("restored object count does not match authenticated manifest")
	}
	return nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(data)
}

func writeSyncedFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	return errors.Join(writeErr, syncErr, closeErr)
}

func validateRestoredSQLite(ctx context.Context, databasePath, storageRoot string, manifest Manifest) error {
	database, err := sqlite.OpenReadOnly(ctx, databasePath)
	if err != nil {
		return err
	}
	defer database.Close()
	var integrity string
	if err := database.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return errors.New("restored SQLite integrity check failed")
	}
	fkRows, err := database.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return errors.New("restored SQLite foreign-key check failed")
	}
	if fkRows.Next() || fkRows.Err() != nil {
		_ = fkRows.Close()
		return errors.New("restored SQLite contains a foreign-key violation")
	}
	if err := fkRows.Close(); err != nil {
		return err
	}
	want := make(map[string]Object, len(manifest.Objects))
	for _, object := range manifest.Objects {
		want[object.BlobID] = object
	}
	blobs, err := local.New(storageRoot)
	if err != nil {
		return err
	}
	defer blobs.Close()
	rows, err := database.QueryContext(ctx, `SELECT project_id, blob_id, size, digest FROM objects WHERE status='ready' ORDER BY blob_id`)
	if err != nil {
		return err
	}
	count := 0
	for rows.Next() {
		var projectID, blobID string
		var size int64
		var digest []byte
		if err := rows.Scan(&projectID, &blobID, &size, &digest); err != nil {
			_ = rows.Close()
			return err
		}
		object, ok := want[blobID]
		if !ok || object.Size != size || object.SHA256 != hex.EncodeToString(digest) {
			_ = rows.Close()
			return errors.New("restored object metadata does not match the backup manifest")
		}
		file, err := blobs.Open(ctx, storage.BlobKey{ProjectID: projectID, ID: blobID})
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("restored object is missing: %w", err)
		}
		hasher := sha256.New()
		actualSize, copyErr := io.CopyBuffer(hasher, contextReader{ctx: ctx, reader: file}, make([]byte, copyBuffer))
		closeErr := file.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			_ = rows.Close()
			return err
		}
		if actualSize != size || hex.EncodeToString(hasher.Sum(nil)) != object.SHA256 {
			_ = rows.Close()
			return errors.New("restored object checksum does not match the backup manifest")
		}
		count++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if count != len(manifest.Objects) {
		return errors.New("restored object count does not match the backup manifest")
	}
	return nil
}

func hashFile(path string) (Object, error) {
	file, err := os.Open(path)
	if err != nil {
		return Object{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return Object{}, errors.New("backup file is not regular")
	}
	hasher := sha256.New()
	size, err := io.CopyBuffer(hasher, file, make([]byte, copyBuffer))
	if err != nil {
		return Object{}, err
	}
	return Object{Size: size, SHA256: hex.EncodeToString(hasher.Sum(nil))}, nil
}

func syncFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

func verifyFile(path string, expected Object) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != expected.Size {
		return errors.New("backup file is missing or its size does not match the manifest")
	}
	actual, err := hashFile(path)
	if err != nil || actual.SHA256 != expected.SHA256 {
		return errors.New("backup file checksum does not match the manifest")
	}
	return nil
}

func validDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var mismatch byte
	for i := range a {
		mismatch |= a[i] ^ b[i]
	}
	return mismatch == 0
}

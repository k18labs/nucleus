// Package backup creates, verifies, and restores offline SQLite/local-storage
// bundles.
//
// CreateSQLite and RestoreSQLite flush file contents and request directory
// metadata flushes where the platform exposes the operation. Call
// DirectorySyncSupported to check whether that directory flush is requested.
// On Windows it returns false because the documented Win32 APIs do not provide
// a supported user-mode directory-handle flush contract. Successful completion
// on Windows therefore does not guarantee that newly created directory entries
// survive sudden power loss. Filesystem and storage hardware can also affect
// durability on platforms where directory flushes are requested.
package backup

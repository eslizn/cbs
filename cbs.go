// Package cbs is a pure-Go database/sql driver for SQLite databases.
//
// Importing this package for side effects registers the "sqlite"
// driver with database/sql:
//
//	import (
//	    "database/sql"
//	    _ "github.com/eslizn/cbs"
//	)
//
//	db, err := sql.Open("sqlite",
//	    "s3:///path/to/container?db=app.db&mode=rwc")    // CBS container (FS, create if missing)
//	db, err := sql.Open("sqlite",
//	    "s3://key:secret@s3.us-east-1.amazonaws.com/bucket?db=app.db") // CBS (S3)
//	db, err := sql.Open("sqlite",
//	    "tcb://secret-id:secret-key@endpoint/bucket/app.db")           // CBS (CloudBase)
//	db, err := sql.Open("sqlite",
//	    "gcs://bucket?db=app.db&access_token=...")                     // CBS (GCS)
//	db, err := sql.Open("sqlite",
//	    "azure://account/container?db=app.db&account_key=...")         // CBS (Azure)
//	db, err := sql.Open("sqlite", "file:/path/to/file.db?mode=rwc")    // local SQLite URI (create if missing)
//	db, err := sql.Open("sqlite", "/path/to/file.db")                  // local SQLite file (default rwc)
//	db, err := sql.Open("sqlite", ":memory:")                          // in-memory
//
//	rows, err := db.Query("SELECT a FROM t WHERE a > ? LIMIT 10", 5)
//
// The driver auto-detects the backend from the DSN:
// s3://, tcb://, gcs://, and azure:// select CBS container backends;
// file:, plain paths, and :memory: open local or in-memory SQLite databases.
package cbs

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/eslizn/cbs/driver"
)

func init() {
	driver.Register("sqlite")
}

// CleanupOptions tunes a Cleanup pass.
type CleanupOptions = driver.CleanupOptions

// CleanupStats summarises a Cleanup pass.
type CleanupStats = driver.CleanupStats

// ErrCleanupRunning is returned by Cleanup when another runner holds cleanup.lock.
var ErrCleanupRunning = driver.ErrCleanupRunning

// ContainerConfig configures a newly created Cloud Backed SQLite container.
type ContainerConfig = driver.ContainerConfig

// DatabaseInfo describes an active database inside a CBS container manifest.
type DatabaseInfo = driver.DatabaseInfo

// Cleanup runs the CBS garbage-collection protocol against dsn.
func Cleanup(ctx context.Context, dsn string, opts CleanupOptions) (*CleanupStats, error) {
	return driver.Cleanup(ctx, dsn, opts)
}

// CreateContainer initializes a new standard-compliant CBS container.
func CreateContainer(ctx context.Context, dsn string, cfg ContainerConfig) error {
	return driver.CreateContainer(ctx, dsn, cfg)
}

// DestroyContainer deletes every object in the CBS container addressed by dsn.
func DestroyContainer(ctx context.Context, dsn string) error {
	return driver.DestroyContainer(ctx, dsn)
}

// ListDatabases lists active databases in the CBS container addressed by dsn.
func ListDatabases(ctx context.Context, dsn string) ([]DatabaseInfo, error) {
	return driver.ListDatabases(ctx, dsn)
}

// UploadDatabase uploads a local SQLite database file into the container as remoteDB.
func UploadDatabase(ctx context.Context, dsn, localPath, remoteDB string) error {
	return driver.UploadDatabase(ctx, dsn, localPath, remoteDB)
}

// DownloadDatabase downloads remoteDB from the container to localPath.
func DownloadDatabase(ctx context.Context, dsn, remoteDB, localPath string) error {
	return driver.DownloadDatabase(ctx, dsn, remoteDB, localPath)
}

// CopyDatabase performs a zero-block-copy instant clone of srcDB to dstDB.
func CopyDatabase(ctx context.Context, dsn, srcDB, dstDB string) error {
	return driver.CopyDatabase(ctx, dsn, srcDB, dstDB)
}

// DeleteDatabase deletes dbName from the manifest and schedules unshared blocks for GC.
func DeleteDatabase(ctx context.Context, dsn, dbName string) error {
	return driver.DeleteDatabase(ctx, dsn, dbName)
}

func withDriverConn(conn *sql.Conn, fn func(*driver.Conn) error) error {
	if conn == nil {
		return fmt.Errorf("cbs: nil *sql.Conn")
	}
	return conn.Raw(func(driverConn any) error {
		c, ok := driverConn.(*driver.Conn)
		if !ok {
			return fmt.Errorf("cbs: unexpected driver connection type %T", driverConn)
		}
		return fn(c)
	})
}

// Poll refreshes a CBS connection's manifest snapshot immediately.
func Poll(ctx context.Context, conn *sql.Conn) error {
	return withDriverConn(conn, func(c *driver.Conn) error { return c.Poll(ctx) })
}

// Upload drains committed local WAL frames and dirty CBS blocks to the container.
func Upload(ctx context.Context, conn *sql.Conn) error {
	return withDriverConn(conn, func(c *driver.Conn) error { return c.Upload(ctx) })
}

// Prefetch warms the local block cache for every block of the open CBS database.
func Prefetch(ctx context.Context, conn *sql.Conn) error {
	return withDriverConn(conn, func(c *driver.Conn) error { return c.Prefetch(ctx) })
}

// Revert discards un-uploaded local modifications on a CBS connection.
func Revert(ctx context.Context, conn *sql.Conn) error {
	return withDriverConn(conn, func(c *driver.Conn) error { return c.Revert(ctx) })
}

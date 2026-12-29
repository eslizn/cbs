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
	"github.com/eslizn/cbs/driver"
)

func init() {
	driver.Register("sqlite")
}

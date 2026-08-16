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
//	    "s3:///path/to/container?db=app.db&mode=rw")     // CBS container (FS)
//	db, err := sql.Open("sqlite",
//	    "s3://key:secret@s3.us-east-1.amazonaws.com/bucket?db=app.db")  // CBS (S3)
//	db, err := sql.Open("sqlite", "/path/to/file.db")    // local SQLite file
//	db, err := sql.Open("sqlite", ":memory:")             // in-memory
//
//	rows, err := db.Query("SELECT a FROM t WHERE a > ? LIMIT 10", 5)
//
// The driver auto-detects the backend from the DSN:
// s3:// prefix → CBS container protocol (FS or S3 backend);
// everything else → local SQLite file or :memory:.
package cbs

import (
	"github.com/eslizn/cbs/driver"
)

func init() {
	driver.Register("sqlite")
}

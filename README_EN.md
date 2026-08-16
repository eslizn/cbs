# CBS — Cloud Backed SQLite

[![Go Reference](https://pkg.go.dev/badge/github.com/eslizn/cbs.svg)](https://pkg.go.dev/github.com/eslizn/cbs)

> [中文版](README.md) | **English**

CBS is a pure-Go Cloud Backed SQLite implementation with a standard `database/sql` driver. It supports local files, in-memory databases, and S3/filesystem containers while preserving SQLite file-format compatibility.

## Quick Start

```go
import (
	"database/sql"
	_ "github.com/eslizn/cbs"
)

db, err := sql.Open("sqlite", ":memory:")
if err != nil {
	panic(err)
}
defer db.Close()

_, err = db.Exec("CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT)")
_, err = db.Exec("INSERT INTO users(name) VALUES(?)", "alice")
```

Common DSNs:

```text
/path/to/file.db                                      local SQLite file
:memory:                                               in-memory database
s3:///path/to/container?db=name&mode=rw               local filesystem container
s3://key:secret@s3.region.amazonaws.com/bkt?db=name   S3 container
```

See the [usage guide](docs/usage.md) for the complete DSN reference and examples.

## Documentation

- [Features](docs/features.md)
- [Performance and benchmarks](docs/performance.md)
- [Development and release](docs/development.md)
- [SQLite compatibility audit](docs/sqlite-compatibility.md)

## Build and Test

```bash
go build ./...
go test ./... -count=1
go vet ./...
```

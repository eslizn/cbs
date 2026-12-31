package cbs_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"testing"

	"github.com/eslizn/cbs"
)

type foreignDriver struct{}
type foreignConn struct{}

func (foreignDriver) Open(string) (driver.Conn, error)  { return foreignConn{}, nil }
func (foreignConn) Prepare(string) (driver.Stmt, error) { return nil, nil }
func (foreignConn) Close() error                        { return nil }
func (foreignConn) Begin() (driver.Tx, error)           { return nil, nil }

func init() {
	sql.Register("cbs_test_foreign", foreignDriver{})
}

func TestContainer_RootExportsAndSQLConnHelpers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	contDir := filepath.Join(dir, "root-cont")
	contDSN := "s3://" + contDir

	if err := cbs.CreateContainer(ctx, contDSN, cbs.ContainerConfig{BlockSize: 65536, NameBytes: 24}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", contDSN+"?db=app.db&mode=rwc&autoupload=0")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO t VALUES(1, 'hello')"); err != nil {
		t.Fatal(err)
	}
	if err := cbs.Upload(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := cbs.Prefetch(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := cbs.Poll(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO t VALUES(2, 'discard-me')"); err != nil {
		t.Fatal(err)
	}
	if err := cbs.Revert(ctx, conn); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&count); err != nil || count != 1 {
		t.Fatalf("count after Revert = %d, err=%v (want 1)", count, err)
	}

	if err := cbs.CopyDatabase(ctx, contDSN, "app.db", "app-clone.db"); err != nil {
		t.Fatal(err)
	}
	dlPath := filepath.Join(dir, "dl.db")
	if err := cbs.DownloadDatabase(ctx, contDSN, "app-clone.db", dlPath); err != nil {
		t.Fatal(err)
	}
	if err := cbs.UploadDatabase(ctx, contDSN, dlPath, "app-uploaded.db"); err != nil {
		t.Fatal(err)
	}
	if err := cbs.DeleteDatabase(ctx, contDSN, "app-uploaded.db"); err != nil {
		t.Fatal(err)
	}

	dbs, err := cbs.ListDatabases(ctx, contDSN)
	if err != nil || len(dbs) != 2 {
		t.Fatalf("ListDatabases = %#v, err=%v", dbs, err)
	}
	if _, err := cbs.Cleanup(ctx, contDSN, cbs.CleanupOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := cbs.DestroyContainer(ctx, contDSN); err != nil {
		t.Fatal(err)
	}

	if err := cbs.Poll(ctx, nil); err == nil {
		t.Fatal("expected error for nil *sql.Conn")
	}
	fdb, err := sql.Open("cbs_test_foreign", "")
	if err != nil {
		t.Fatal(err)
	}
	defer fdb.Close()
	fconn, err := fdb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer fconn.Close()
	if err := cbs.Poll(ctx, fconn); err == nil {
		t.Fatal("expected error for foreign driver conn")
	}
}

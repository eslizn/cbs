package driver

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/backend/fault"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/internal/daemon/server"
	"github.com/eslizn/cbs/internal/daemon/service"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vfs"
	cbsvfs "github.com/eslizn/cbs/vfs/cbs"
	"github.com/eslizn/cbs/vfs/membuf"
	"github.com/eslizn/cbs/vtab"
)

func openBatch4MemDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openBatch4MemConn(t *testing.T) *Conn {
	t.Helper()
	c, err := openConn(context.Background(), &DSN{Path: ":memory:", Mode: "rw", Memory: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func queryAllRows(t *testing.T, db *sql.DB, query string) [][]any {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("query %q failed: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out [][]any
	for rows.Next() {
		dest := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range dest {
			ptrs[i] = &dest[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, dest)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err %q: %v", query, err)
	}
	return out
}

func TestBatch4ChainedUsingJoins(t *testing.T) {
	db := openBatch4MemDB(t)
	stmts := []string{
		"CREATE TABLE t(k INT, a INT)",
		"CREATE TABLE u(k INT, b INT)",
		"CREATE TABLE v(k INT, c INT)",
		"INSERT INTO t VALUES (1, 10)",
		"INSERT INTO u VALUES (2, 20)",
		"INSERT INTO v VALUES (1, 100), (2, 200), (3, 300)",
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	got := queryAllRows(t, db, "SELECT k, a, b, c FROM t FULL OUTER JOIN u USING(k) FULL OUTER JOIN v USING(k) ORDER BY k")
	want := [][]any{
		{int64(1), int64(10), nil, int64(100)},
		{int64(2), nil, int64(20), int64(200)},
		{int64(3), nil, nil, int64(300)},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("chained FULL OUTER JOIN USING = %v, want %v", got, want)
	}

	gotLI := queryAllRows(t, db, "SELECT k, a, b, c FROM t LEFT JOIN u USING(k) INNER JOIN v USING(k)")
	wantLI := [][]any{{int64(1), int64(10), nil, int64(100)}}
	if fmt.Sprint(gotLI) != fmt.Sprint(wantLI) {
		t.Fatalf("LEFT+INNER JOIN USING = %v, want %v", gotLI, wantLI)
	}
}

func TestBatch4ParseDSNAndExternalContentLayout(t *testing.T) {
	// file: URIs and query escapes.
	for _, dsn := range []string{
		"file:///tmp/cbs_b4.db?mode=ro",
		"file://localhost/tmp/cbs_b4.db?mode=rw",
		"file:rel_b4.db",
		"file:/tmp/a%20b.db",
		"file::memory:",
		"/tmp/path%20space.db?mode=rw",
	} {
		parsed, err := ParseDSN(dsn)
		if err != nil {
			t.Fatalf("ParseDSN(%q) unexpected error: %v", dsn, err)
		}
		if dsn == "file::memory:" && !parsed.Memory {
			t.Fatalf("expected memory DSN for %q", dsn)
		}
	}
	for _, bad := range []string{
		"file://badhost/tmp/cbs_b4.db",
		"file:/tmp/%ZZ.db",
		"gcs://bucket?db=app.db&mode=rw&daemon=/tmp/d&auth=tok",
		"azure://acct/cont?db=app.db&mode=rw&daemon=/tmp/d&auth=tok",
		"unknown://host/path",
	} {
		if _, err := ParseDSN(bad); err == nil {
			t.Fatalf("ParseDSN(%q) expected error", bad)
		}
	}

	// GCS/Azure daemon= defaults to mode=ro and allows auth= fallback.
	gcsDSN, err := ParseDSN("gcs://bucket/pfx?db=app.db&daemon=/tmp/d&auth=tok")
	if err != nil || gcsDSN.Mode != "ro" || gcsDSN.DaemonAuth != "tok" {
		t.Fatalf("gcs daemon DSN = %+v, err=%v", gcsDSN, err)
	}
	azDSN, err := ParseDSN("azure://acct/cont/pfx?db=app.db&daemon=/tmp/d&auth=tok")
	if err != nil || azDSN.Mode != "ro" || azDSN.DaemonAuth != "tok" {
		t.Fatalf("azure daemon DSN = %+v, err=%v", azDSN, err)
	}

	// ExternalContentLayout: nil/virtual, virtual generated col, explicit rowidCol, rowid alias, missing col.
	c := openBatch4MemConn(t)
	ctx := context.Background()
	if _, err := c.ExecContext(ctx, "CREATE TABLE ext(id INTEGER PRIMARY KEY, g INT GENERATED ALWAYS AS (1) VIRTUAL, body TEXT)", nil); err != nil {
		t.Fatal(err)
	}
	store := c.vtabShadowStore().(connVtabStore)
	if _, _, _, ok := store.ExternalContentLayout("nope", []string{"a"}, ""); ok {
		t.Fatal("expected missing table to return ok=false")
	}
	root, colIdxs, rowidIdx, ok := store.ExternalContentLayout("ext", []string{"id", "g", "body", "rowid", "missing"}, "id")
	if !ok || root == 0 || rowidIdx != -1 {
		t.Fatalf("layout = root:%d rowidIdx:%d ok:%v", root, rowidIdx, ok)
	}
	wantIdxs := []int{-1, -2, 1, -1, -2}
	if fmt.Sprint(colIdxs) != fmt.Sprint(wantIdxs) {
		t.Fatalf("colIdxs = %v, want %v", colIdxs, wantIdxs)
	}
	_, _, rowidIdx2, ok := store.ExternalContentLayout("ext", []string{"body"}, "body")
	if !ok || rowidIdx2 != 1 {
		t.Fatalf("explicit rowidCol body -> %d, ok=%v", rowidIdx2, ok)
	}
}

func startBatch4MockDaemon(t *testing.T, bk backend.Backend) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cacheDir := t.TempDir()
	svc, err := service.New(ctx, cacheDir, 4096, 4096, daemonTestDB, func(context.Context, string, string, string, string) (backend.Backend, error) {
		return bk, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown() })
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if err := os.WriteFile(filepath.Join(cacheDir, "portnumber.bcv"), []byte(ln.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() { _ = (&server.Server{Listener: ln, Handler: svc}).Serve(ctx) }()
	return cacheDir
}

func TestBatch4CBSAndDaemonPaths(t *testing.T) {
	ctx := context.Background()
	remoteDir := t.TempDir()
	remote, err := fsbk.New(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	id := manifest.BlockID(strings.Repeat("a", 16))
	page := daemonTestPage()
	if _, err := remote.Put(ctx, id.Filename(), bytes.NewReader(page), backend.PutOptions{ContentLength: int64(len(page))}); err != nil {
		t.Fatal(err)
	}
	man := &manifest.Manifest{Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 1, DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app.db", BlocksOrig: []manifest.BlockID{id}}}}
	enc, err := man.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Put(ctx, manifest.ManifestFile, bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))}); err != nil {
		t.Fatal(err)
	}

	daemonDir := startBatch4MockDaemon(t, remote)

	// GCS & Azure daemon delegation with auth fallback and defaultDaemonAlias.
	for _, tc := range []*DSN{
		{IsCBS: true, DB: "app.db", Mode: "ro", DaemonDir: daemonDir, GCSBucket: "b", DaemonAuth: "fallback"},
		{IsCBS: true, DB: "app.db", Mode: "ro", DaemonDir: daemonDir, GCSBucket: "b", GCSAccessToken: "tok"},
		{IsCBS: true, DB: "app.db", Mode: "ro", DaemonDir: daemonDir, AzureAccountName: "a", AzureContainer: "c", DaemonAuth: "fallback"},
		{IsCBS: true, DB: "app.db", Mode: "ro", DaemonDir: daemonDir, AzureAccountName: "a", AzureContainer: "c", AzureAccountKey: "key"},
	} {
		var conn *Conn
		if tc.GCSBucket != "" {
			conn, err = openCBSGCS(ctx, tc)
		} else {
			conn, err = openCBSAzure(ctx, tc)
		}
		if err != nil {
			t.Fatalf("open daemon (%+v): %v", tc, err)
		}
		// Read-only daemon BeginTx Commit & Rollback + queryPager lock acquire/release.
		tx, err := conn.BeginTx(ctx, driver.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		tx, err = conn.BeginTx(ctx, driver.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		st, err := conn.PrepareContext(ctx, "SELECT 1")
		if err != nil {
			t.Fatal(err)
		}
		_, rel, err := st.(*Stmt).queryPager(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rel()
		// Cancelled context fails daemon read lock acquire in BeginTx, queryPager, and acquireDaemonReadLockLocked.
		cancelCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := conn.BeginTx(cancelCtx, driver.TxOptions{ReadOnly: true}); err == nil {
			t.Fatal("expected cancelled daemon BeginTx error")
		}
		if _, _, err := st.(*Stmt).queryPager(cancelCtx); err == nil {
			t.Fatal("expected cancelled daemon queryPager error")
		}
		// Direct acquire/release guard on zero count.
		conn.releaseDaemonReadLockLocked()
		// Non-daemon acquireDaemonReadLockLocked early return covered via memory conn below.
		_ = st.Close()
		_ = conn.Close()
	}

	// Non-daemon acquireDaemonReadLockLocked / releaseDaemonReadLockLocked no-op.
	mc := openBatch4MemConn(t)
	if err := mc.acquireDaemonReadLockLocked(ctx); err != nil {
		t.Fatal(err)
	}
	mc.releaseDaemonReadLockLocked()

	// applyCBSSnapshot: DB removed, SwapSnapshot error (active lock), lazy kv.Open, and maybeReloadIfStale errors in Query/Exec.
	cbsDir := t.TempDir()
	cbsBk, err := fsbk.New(cbsDir)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()
	dsnRW := &DSN{IsCBS: true, DB: "test.db", Mode: "rwc", CacheDir: cacheDir}
	wconn, err := openCBSContainer(ctx, dsnRW, cbsBk, filepath.Join(cacheDir, "state"), filepath.Join(cacheDir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wconn.ExecContext(ctx, "CREATE TABLE kv_t(id INTEGER PRIMARY KEY, v TEXT)", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := wconn.ExecContext(ctx, "PRAGMA bcv_upload", nil); err != nil {
		t.Fatal(err)
	}
	if rows, err := wconn.QueryContext(ctx, "PRAGMA bcv_upload", nil); err != nil {
		t.Fatal(err)
	} else {
		_ = rows.Close()
	}
	if rows, err := wconn.QueryContext(ctx, "PRAGMA bcv_poll", nil); err != nil {
		t.Fatal(err)
	} else {
		_ = rows.Close()
	}
	if _, err := wconn.ExecContext(ctx, "PRAGMA bcv_poll", nil); err != nil {
		t.Fatal(err)
	}
	// Test drainWALToCBS error paths via fault.Backend (Sync conflict & WriteAt error).
	_ = wconn.Close()

	// Re-open with fault backend wrapping cbsBk to exercise drainWALToCBS abortDrain on Sync conflict.
	rwState := filepath.Join(cacheDir, "state2")
	rwWAL := filepath.Join(cacheDir, "wal2")
	fb2 := fault.New(cbsBk)
	wconn2, err := openCBSContainer(ctx, &DSN{IsCBS: true, DB: "test.db", Mode: "rw", CacheDir: cacheDir}, fb2, rwState, rwWAL)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := wconn2.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wconn2.ExecContext(ctx, "INSERT INTO kv_t VALUES (1, 'one')", nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Trigger ConflictFail autocommit drain on CBS.
	if _, err := wconn2.ExecContext(ctx, "CREATE TABLE cf(id INTEGER PRIMARY KEY UNIQUE)", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := wconn2.ExecContext(ctx, "INSERT INTO cf VALUES (1)", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := wconn2.ExecContext(ctx, "INSERT OR FAIL INTO cf VALUES (2), (1)", nil); err == nil {
		t.Fatal("expected UNIQUE constraint error")
	}
	// Explicit tx with DDL reloads catalog cleanly on rollback.
	tx2, err := wconn2.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wconn2.ExecContext(ctx, "CREATE TABLE txddl(a INT)", nil); err != nil {
		t.Fatal(err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatal(err)
	}
	_ = wconn2.Close()

	// Fresh read-only CBS conn to test applyCBSSnapshot + maybeReloadIfStale errors.
	roCache := t.TempDir()
	roConn, err := openCBSContainer(ctx, &DSN{IsCBS: true, DB: "test.db", Mode: "ro", CacheDir: roCache}, cbsBk, filepath.Join(roCache, "state"), filepath.Join(roCache, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = roConn.Close() }()
	// Clear kvStore so applyCBSSnapshot exercises lazy kv.Open.
	roConn.cbs.kvStore = nil
	curSnap := roConn.cbs.cbsFile.CurrentSnapshot()
	if err := roConn.applyCBSSnapshot(ctx, curSnap.Manifest); err != nil {
		t.Fatal(err)
	}
	// Prepare statement first, then remove DB from cloud manifest so maybeReloadIfStale fails in both QueryContext and ExecContext.
	qStmt, err := roConn.PrepareContext(ctx, "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	emptyMan := &manifest.Manifest{Version: manifest.Version, BlockSize: curSnap.Manifest.BlockSize, NameBytes: curSnap.Manifest.NameBytes, MaxDbID: curSnap.Manifest.MaxDbID}
	emptyEnc, err := emptyMan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cbsBk.Put(ctx, manifest.ManifestFile, bytes.NewReader(emptyEnc), backend.PutOptions{ContentLength: int64(len(emptyEnc))}); err != nil {
		t.Fatal(err)
	}
	if _, err := qStmt.(*Stmt).QueryContext(ctx, nil); err == nil {
		t.Fatal("expected maybeReloadIfStale error in QueryContext")
	}
	if _, err := qStmt.(*Stmt).ExecContext(ctx, nil); err == nil {
		t.Fatal("expected maybeReloadIfStale error in ExecContext")
	}
	_ = qStmt.Close()

	// SwapSnapshot failure on closed cbsFile.
	_ = roConn.cbs.cbsFile.Close()
	if err := roConn.applyCBSSnapshot(ctx, curSnap.Manifest); err == nil {
		t.Fatal("expected SwapSnapshot error on closed file")
	}

	// lockAndReadDaemonHeader error paths (cancelled ctx, truncated header, bad header).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := lockAndReadDaemonHeader(cancelCtx, roConn.cbs.cbsFile); err == nil {
		t.Fatal("expected cancelled lock error")
	}
	shortMem := &batch4StaticCache{data: []byte("short")}
	shortMan := &manifest.Manifest{Version: manifest.Version, BlockSize: 50, NameBytes: 16, MaxDbID: 1, DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "s.db", BlocksOrig: []manifest.BlockID{id}}}}
	shortFile, err := cbsvfs.OpenReadOnly(&cbsvfs.Snapshot{Manifest: shortMan, DB: &shortMan.DBs[0], Cache: shortMem})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockAndReadDaemonHeader(ctx, shortFile); err == nil {
		t.Fatal("expected truncated header error")
	}
	_ = shortFile.Close()
	badMem := &batch4StaticCache{data: make([]byte, 200)}
	badFile, err := cbsvfs.OpenReadOnly(&cbsvfs.Snapshot{Manifest: shortMan, DB: &shortMan.DBs[0], Cache: badMem})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockAndReadDaemonHeader(ctx, badFile); err == nil {
		t.Fatal("expected invalid header error")
	}
	_ = badFile.Close()
	readErrFile, err := cbsvfs.OpenReadOnly(&cbsvfs.Snapshot{Manifest: shortMan, DB: &shortMan.DBs[0], Cache: &batch4StaticCache{err: errors.New("read boom")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockAndReadDaemonHeader(ctx, readErrFile); err == nil {
		t.Fatal("expected read error")
	}
	_ = readErrFile.Close()

	_ = upload.FetchManifest
	_ = cache.Provider(nil)
	_ = cbsvfs.OpenReadOnly
	_ = wal.Open
	_ = pager.PageNo(1)
}

type batch4StaticCache struct {
	data []byte
	err  error
}

func (c *batch4StaticCache) GetBlock(context.Context, manifest.BlockID, bool) (cache.BlockRef, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c, nil
}
func (c *batch4StaticCache) Data() []byte { return c.data }
func (c *batch4StaticCache) Release()     {}

type batch4SwitchBackend struct {
	backend.Backend
	putIfMatchErr error
}

func (b *batch4SwitchBackend) PutIfMatch(ctx context.Context, key string, data io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if b.putIfMatchErr != nil {
		return "", b.putIfMatchErr
	}
	return b.Backend.PutIfMatch(ctx, key, data, opts, ifMatch)
}

func TestBatch4DrainAbortAndExecErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	bk, err := fsbk.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sb := &batch4SwitchBackend{Backend: bk}
	cacheDir := t.TempDir()
	conn, err := openCBSContainer(ctx, &DSN{IsCBS: true, DB: "d.db", Mode: "rwc", CacheDir: cacheDir}, sb, filepath.Join(cacheDir, "s"), filepath.Join(cacheDir, "w"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY UNIQUE, v TEXT)", nil); err != nil {
		t.Fatal(err)
	}
	// Inject upload.ErrSnapshotConflict on PutIfMatch to exercise abortDrain conflict refresh without retry backoff.
	sb.putIfMatchErr = upload.ErrSnapshotConflict
	if _, err := conn.ExecContext(ctx, "INSERT INTO t VALUES (1, 'a')", nil); err == nil {
		t.Fatal("expected precondition failure from drainWALToCBS")
	}
	// ConflictFail autocommit drain error path: trigger ConflictFail with failing PutIfMatch.
	sb.putIfMatchErr = nil
	if _, err := conn.ExecContext(ctx, "INSERT INTO t VALUES (2, 'b')", nil); err != nil {
		t.Fatal(err)
	}
	sb.putIfMatchErr = errors.New("sync boom")
	if _, err := conn.ExecContext(ctx, "INSERT OR FAIL INTO t VALUES (3, 'c'), (2, 'dup')", nil); err == nil {
		t.Fatal("expected error")
	}
	sb.putIfMatchErr = nil
	_ = fault.New(bk)

	// Closed cbsFile causes drainWALToCBS WriteAt error.
	// Prepare a dirty WAL frame without draining yet.
	tx, err := conn.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		t.Fatal(err)
	}
	pg, err := tx.DirtyPage(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = pg
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	_ = conn.cbs.cbsFile.Close()
	if err := conn.drainWALToCBS(ctx); err == nil {
		t.Fatal("expected WriteAt abortDrain error on closed cbsFile")
	}

	// execCreateVirtualTable guardDDL error (schema locked).
	mc := openBatch4MemConn(t)
	mc.inPrepare.Store(1)
	if _, err := mc.ExecContext(ctx, "CREATE VIRTUAL TABLE v_locked USING fts5(x)", nil); err == nil {
		t.Fatal("expected guardDDL error on locked schema")
	}
	mc.inPrepare.Store(0)
	// exec_maintenance BuildIndexKeyRecord error via expression index / indexStatString.
	mc2 := openBatch4MemConn(t)
	if _, err := mc2.ExecContext(ctx, "CREATE TABLE em(id INTEGER PRIMARY KEY, x TEXT)", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mc2.ExecContext(ctx, "INSERT INTO em VALUES (1, 'notjson')", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mc2.ExecContext(ctx, "CREATE INDEX em_j ON em(json(x))", nil); err == nil {
		t.Fatal("expected BuildIndexKeyRecord error in populateIndex")
	}
	// Call indexStatString directly with bad expression index to cover its BuildIndexKeyRecord error skip.
	badIdx := &analyzer.Index{Name: "bad_j", Table: "em", Keys: []ast.IndexKey{{Expr: &ast.FuncCall{Name: "json", Args: []ast.Expr{&ast.ColumnRef{Column: "x", Resolved: &ast.ResolvedColumn{SlotIndex: 1}}}}}}}
	if _, err := indexStatString(ctx, mc2.pager, mc2.catalog.Lookup("em"), badIdx); err != nil {
		t.Fatal(err)
	}
	_ = io.EOF
}

func TestBatch4ReturningUpsertAndPlanPaths(t *testing.T) {
	db := openBatch4MemDB(t)
	// UPSERT generated column rejection, upsertTargetMatches edge cases, RETURNING rowid / WITHOUT ROWID / UPSERT RETURNING.
	for _, s := range []string{
		"CREATE TABLE ug(a INT PRIMARY KEY, b INT, g INT GENERATED ALWAYS AS (a+1) VIRTUAL)",
		"CREATE UNIQUE INDEX ug_ab ON ug(a, b)",
		"CREATE UNIQUE INDEX ug_p ON ug(b) WHERE b > 0",
		"INSERT INTO ug(a, b) VALUES (1, 10)",
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, err := db.Exec("INSERT INTO ug(a, b) VALUES (1, 20) ON CONFLICT(a) DO UPDATE SET g = 9"); err == nil {
		t.Fatal("expected generated column upsert error")
	}
	if _, err := db.Exec("INSERT INTO ug(a, b) VALUES (1, 20) ON CONFLICT(b) DO UPDATE SET b = 20"); err == nil {
		t.Fatal("expected partial index target rejection")
	}
	if _, err := db.Exec("CREATE TABLE ug2(a INT, b INT, v INT, UNIQUE(a, b))"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ug2 VALUES (1, 10, 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO ug2 VALUES (1, 10, 2) ON CONFLICT(b, a) DO UPDATE SET v = 20"); err != nil {
		t.Fatalf("reordered composite target failed: %v", err)
	}
	if _, err := db.Exec("INSERT INTO ug2 VALUES (1, 10, 3) ON CONFLICT(a, a) DO UPDATE SET v = 30"); err == nil {
		t.Fatal("expected duplicate target rejection")
	}

	// RETURNING rowid/oid/_rowid_ and UPSERT ... RETURNING.
	rows := queryAllRows(t, db, "INSERT INTO ug(a, b) VALUES (1, 99) ON CONFLICT(a) DO UPDATE SET b = excluded.b RETURNING a, b, rowid, oid, _rowid_")
	if len(rows) != 1 || rows[0][1] != int64(99) {
		t.Fatalf("upsert returning = %v", rows)
	}
	// evalReturningRows error and short values padding + isRowIDAliasName.
	if !isRowIDAliasName("rowid") || !isRowIDAliasName("oid") || !isRowIDAliasName("_rowid_") || isRowIDAliasName("x") {
		t.Fatal("isRowIDAliasName mismatch")
	}
	tbl := &analyzer.Table{Name: "r", RootPage: 2, Columns: []analyzer.Column{{Name: "a"}, {Name: "b"}}}
	if _, err := evalReturningRows(tbl, []string{"c0"}, []int{-1}, []exec.Eval{func(*exec.Row, *exec.EvalContext) (format.Value, error) {
		return format.Value{}, errors.New("ret err")
	}}, []returningRow{{rowID: 1, values: []format.Value{{Kind: format.ValueInt, Int: 1}}}}, nil); err == nil {
		t.Fatal("expected evalReturningRows error")
	}
	// execReturningInsert error path on constraint violation.
	if _, err := db.Query("INSERT INTO ug(a, b) VALUES (1, 5) RETURNING a"); err == nil {
		t.Fatal("expected returning insert constraint error")
	}
	// WITHOUT ROWID RETURNING.
	if _, err := db.Exec("CREATE TABLE wr(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	wrRows := queryAllRows(t, db, "INSERT INTO wr VALUES ('a', 1) RETURNING k, v")
	if fmt.Sprint(wrRows) != "[[a 1]]" {
		t.Fatalf("wr insert returning = %v", wrRows)
	}

	// Recursive CTE terminal ORDER BY / LIMIT / OFFSET, NOCASE dedup, and LIMIT error.
	rcRows := queryAllRows(t, db, "WITH RECURSIVE r(n, s) AS (SELECT 1 AS n, 'a' AS s UNION ALL SELECT n+1, s FROM r WHERE n < 4 ORDER BY n DESC LIMIT 2 OFFSET 1) SELECT n FROM r")
	if fmt.Sprint(rcRows) != "[[3] [2]]" {
		t.Fatalf("recursive CTE order/limit/offset = %v", rcRows)
	}
	if _, err := db.Query("WITH RECURSIVE r(n) AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM r WHERE n < 3 LIMIT nosuch_col) SELECT n FROM r"); err == nil {
		t.Fatal("expected recursive CTE LIMIT error")
	}
	if _, err := db.Query("WITH RECURSIVE r(n) AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM r WHERE n < 3 ORDER BY n LIMIT 1 OFFSET nosuch_col) SELECT n FROM r"); err == nil {
		t.Fatal("expected recursive CTE OFFSET error")
	}
	if _, err := evalIntExpr(&ast.FuncCall{Name: "unknown_fn"}, nil); err == nil {
		t.Fatal("expected evalIntExpr runtime error")
	}
	if _, err := evalIntExpr(&ast.ColumnRef{Column: "unresolved"}, nil); err == nil {
		t.Fatal("expected evalIntExpr compile error")
	}

	// Compound UNION LIMIT 1 with INTERSECT/EXCEPT and collations.
	uRows := queryAllRows(t, db, "SELECT 'a' COLLATE NOCASE INTERSECT SELECT 'A' LIMIT 1")
	if len(uRows) != 1 {
		t.Fatalf("intersect limit 1 = %v", uRows)
	}

	// Virtual table in single scan error & JOIN with FTS5 MATCH.
	if _, err := db.Exec("CREATE VIRTUAL TABLE docs USING fts5(body)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO docs(rowid, body) VALUES (1, 'hello world'), (2, 'goodbye')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE tag(id INT, label TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO tag VALUES (1, 't1'), (3, 't3')"); err != nil {
		t.Fatal(err)
	}
	mRows := queryAllRows(t, db, "SELECT tag.label, docs.body FROM tag INNER JOIN docs ON tag.id = docs.rowid WHERE docs MATCH 'hello'")
	if len(mRows) != 1 {
		t.Fatalf("fts join match = %v", mRows)
	}
	// buildPlan vtab BestIndex error check via buildVtabIterator directly.
	badVTbl := &analyzer.Table{Name: "badv", Virtual: true, VirtualTbl: &errBestIndexVTab{}}
	if _, err := buildPlan(nil, nil, &analyzer.Analyzed{Source: badVTbl, Sources: []*analyzer.Table{badVTbl}, Stmt: &ast.SelectStmt{Where: &ast.Literal{Kind: ast.LitTrue}}}, nil, nil); err == nil {
		t.Fatal("expected vtab BestIndex error in buildPlan")
	}

	// collectWindowCalls & rewriteWindowExpr over all AST node types.
	winCall := &ast.FuncCall{Name: "row_number", Over: &ast.OverClause{}}
	astExprs := []ast.Expr{
		winCall,
		&ast.FuncCall{Name: "abs", Args: []ast.Expr{winCall}, Filter: winCall},
		&ast.UnaryOp{Op: "-", Expr: winCall},
		&ast.BinaryOp{Op: "+", Left: winCall, Right: winCall},
		&ast.IsNullExpr{Expr: winCall},
		&ast.IsDistinctFromExpr{Left: winCall, Right: winCall},
		&ast.InListExpr{Expr: winCall, Values: []ast.Expr{winCall}},
		&ast.BetweenExpr{Expr: winCall, Lower: winCall, Upper: winCall},
		&ast.LikeExpr{Expr: winCall, Pattern: winCall, Escape: winCall},
		&ast.MatchExpr{Expr: winCall, Pattern: winCall},
		&ast.CaseExpr{CaseExpr: winCall, Whens: []ast.CaseWhen{{When: winCall, Then: winCall}}, Else: winCall},
		&ast.CollateExpr{Expr: winCall, Name: "NOCASE"},
		&ast.RowExpr{Values: []ast.Expr{winCall}},
		&ast.ParenExpr{Expr: winCall},
		&ast.Literal{Kind: ast.LitInt, Int: 1},
	}
	slotMap := map[*ast.FuncCall]int{winCall: 3}
	for _, ex := range astExprs {
		var found []*ast.FuncCall
		seen := make(map[*ast.FuncCall]bool)
		collectWindowCalls(ex, seen, &found)
		rw := rewriteWindowExpr(ex, slotMap)
		if rw == nil {
			t.Fatalf("rewriteWindowExpr(%T) returned nil", ex)
		}
	}
	// buildPlan projection compile error on window query (unresolved col in output).
	tblStub := &analyzer.Table{Name: "t", RootPage: 2, Columns: []analyzer.Column{{Name: "x"}}}
	if _, err := buildPlan(nil, nil, &analyzer.Analyzed{
		Source:     tblStub,
		Sources:    []*analyzer.Table{tblStub},
		Stmt:       &ast.SelectStmt{},
		OutputCols: []ast.ResultCol{{Expr: winCall}, {Expr: &ast.ColumnRef{Column: "bad"}}},
	}, nil, nil); err == nil {
		t.Fatal("expected projection compile error")
	}

	// exprStructurallyEqual for Outer/non-zero TableIndex and UnaryOp/BinaryOp.
	c0 := &ast.ColumnRef{Column: "x", Resolved: &ast.ResolvedColumn{TableIndex: 0}}
	c1 := &ast.ColumnRef{Column: "x", Resolved: &ast.ResolvedColumn{TableIndex: 1}}
	cOut := &ast.ColumnRef{Column: "x", Resolved: &ast.ResolvedColumn{Outer: true}}
	if exprStructurallyEqual(c0, c1) || exprStructurallyEqual(c0, cOut) {
		t.Fatal("expected TableIndex/Outer mismatch")
	}
	c0b := &ast.ColumnRef{Column: "y", Resolved: &ast.ResolvedColumn{TableIndex: 0}}
	b1 := &ast.BinaryOp{Op: "=", Left: c0, Right: c0b}
	b2 := &ast.BinaryOp{Op: "=", Left: c0b, Right: c0}
	if !exprStructurallyEqual(b1, b2) || exprStructurallyEqual(b1, &ast.BinaryOp{Op: "<", Left: c0, Right: c0b}) {
		t.Fatal("BinaryOp equality mismatch")
	}
	if !exprStructurallyEqual(&ast.UnaryOp{Op: "-", Expr: c0}, &ast.UnaryOp{Op: "-", Expr: c0}) {
		t.Fatal("UnaryOp equality mismatch")
	}

	// constWhereBool LitTrue/LitFalse/NaN + exprIsPureForFold.
	if b, ok := constWhereBool(&ast.Literal{Kind: ast.LitTrue}); !ok || !b {
		t.Fatal("LitTrue failed")
	}
	if b, ok := constWhereBool(&ast.Literal{Kind: ast.LitFalse}); !ok || b {
		t.Fatal("LitFalse failed")
	}
	if _, ok := constWhereBool(&ast.Literal{Kind: ast.LitFloat, Float: math.NaN()}); !ok {
		// NaN evaluates false, ok=true
		t.Fatal("NaN expected ok=true")
	}
	if !exprIsPureForFold(&ast.IsNullExpr{Expr: &ast.BinaryOp{Op: "+", Left: &ast.Literal{Kind: ast.LitInt, Int: 1}, Right: &ast.UnaryOp{Op: "-", Expr: &ast.ParenExpr{Expr: &ast.Param{Index: 1}}}}}) {
		t.Fatal("expected pure expr")
	}
	if exprIsPureForFold(&ast.FuncCall{Name: "random"}) {
		t.Fatal("expected FuncCall impure")
	}

	// Cover MergeJoin affinity sort key path by calling hashJoinFitsMemory on disk pager (false on huge mock not needed; test directly via helper).
	if !isRegularTable(&analyzer.Table{RootPage: 2}) || isRegularTable(&analyzer.Table{Virtual: true, RootPage: 2}) {
		t.Fatal("isRegularTable mismatch")
	}
	_ = sqlparser.Parse
}

type errBestIndexVTab struct{}

func (*errBestIndexVTab) Schema() *vtab.Schema                                { return &vtab.Schema{Names: []string{"a"}} }
func (*errBestIndexVTab) Open(context.Context) (vtab.Cursor, error)           { return nil, nil }
func (*errBestIndexVTab) Insert(context.Context, []format.Value) error        { return nil }
func (*errBestIndexVTab) Delete(context.Context, int64) error                 { return nil }
func (*errBestIndexVTab) Update(context.Context, int64, []format.Value) error { return nil }
func (*errBestIndexVTab) BestIndex(*vtab.IndexInfo) error                     { return errors.New("bi boom") }

type batch4BigPager struct {
	pages pager.PageNo
}

func (p *batch4BigPager) PageSize() int                                   { return 4096 }
func (p *batch4BigPager) UsableSize() int                                 { return 4096 }
func (p *batch4BigPager) PageCount(context.Context) (pager.PageNo, error) { return p.pages, nil }
func (p *batch4BigPager) ReadPage(context.Context, pager.PageNo) ([]byte, error) {
	return make([]byte, 4096), nil
}
func (p *batch4BigPager) DataVersion(context.Context) (int64, error) { return 1, nil }
func (p *batch4BigPager) Close(context.Context) error                { return nil }

type batch4FailFile struct {
	vfs.File
	failRead bool
	failSync bool
}

func (f *batch4FailFile) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.failRead {
		return 0, errors.New("wal read boom")
	}
	return f.File.ReadAt(ctx, p, off)
}

func (f *batch4FailFile) Sync(ctx context.Context, flags vfs.SyncFlags) error {
	if f.failSync {
		return errors.New("wal sync boom")
	}
	return f.File.Sync(ctx, flags)
}

func TestBatch4FinalDriverCoverage(t *testing.T) {
	ctx := context.Background()

	// driver/exec_pragma.go:42,162 and driver/driver.go:1952-1953 (bcv_upload error via Exec & Query, plus bcv_blocksize via Exec).
	dir := t.TempDir()
	bk, err := fsbk.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	sb := &batch4SwitchBackend{Backend: bk}
	cacheDir := t.TempDir()
	conn, err := openCBSContainer(ctx, &DSN{IsCBS: true, DB: "p.db", Mode: "rwc", CacheDir: cacheDir}, sb, filepath.Join(cacheDir, "s"), filepath.Join(cacheDir, "w"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "PRAGMA bcv_blocksize", nil); err != nil {
		t.Fatal(err)
	}
	// Write a committed frame directly to WAL without draining so bcv_upload attempts PutIfMatch.
	tx, err := conn.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.DirtyPage(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	sb.putIfMatchErr = errors.New("upload boom")
	if _, err := conn.ExecContext(ctx, "PRAGMA bcv_upload", nil); err == nil {
		t.Fatal("expected PRAGMA bcv_upload Exec error")
	}
	// Re-dirty page 1 so Query PRAGMA bcv_upload also attempts drain.
	tx, err = conn.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.DirtyPage(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	sb.putIfMatchErr = errors.New("upload query boom")
	if _, err := conn.QueryContext(ctx, "PRAGMA bcv_upload", nil); err == nil {
		t.Fatal("expected PRAGMA bcv_upload Query error")
	}
	sb.putIfMatchErr = nil

	// driver/cbs.go:647 (c.wal.Read error inside drainWALToCBS).
	dbFile := membuf.NewRW(4096)
	walInner := membuf.NewRW(0)
	wf := &batch4FailFile{File: walInner}
	w, err := wal.Open(ctx, wf, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendFrame(ctx, 1, make([]byte, 4096), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	origWal := conn.wal
	conn.wal = w
	wf.failRead = true
	if err := conn.drainWALToCBS(ctx); err == nil {
		t.Fatal("expected wal.Read abortDrain error")
	}
	conn.wal = origWal
	_ = w.Close()
	_ = dbFile.Close()

	// driver/exec.go:302-303 and 329-330 (withTx commit errors on ConflictFail and normal path).
	mc := openBatch4MemConn(t)
	if _, err := mc.ExecContext(ctx, "CREATE TABLE cf2(id INTEGER PRIMARY KEY UNIQUE)", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mc.ExecContext(ctx, "INSERT INTO cf2 VALUES (1)", nil); err != nil {
		t.Fatal(err)
	}
	walBase := membuf.NewRW(0)
	walFail := &batch4FailFile{File: walBase}
	w2, err := wal.Open(ctx, walFail, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w2.Close() }()
	wpFail, err := pager.NewWithWAL(membuf.NewRW(4096), 4096, 0, pager.WriteOpts{WAL: w2})
	if err != nil {
		t.Fatal(err)
	}
	fc := &Conn{hdr: mc.hdr, pager: wpFail, wpager: wpFail, catalog: mc.catalog, runtime: exec.NewRuntime()}
	fs := &Stmt{conn: fc, catalog: mc.catalog}
	// Normal commit error path (329-330).
	_, err = fs.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		if _, err := tx.DirtyPage(ctx, 1); err != nil {
			return nil, false, err
		}
		walFail.failSync = true
		return &ExecResult{}, false, nil
	})
	if err == nil {
		t.Fatal("expected normal withTx commit error")
	}
	walFail.failSync = false
	// ConflictFail commit error path (302-303).
	_, err = fs.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		if _, err := tx.DirtyPage(ctx, 1); err != nil {
			return nil, false, err
		}
		walFail.failSync = true
		return &ExecResult{}, false, &exec.ConflictError{Action: exec.ConflictFail, Err: errs.New(errs.ConstraintUnique, "dup")}
	})
	if err == nil {
		t.Fatal("expected ConflictFail withTx commit error")
	}

	// driver/exec_maintenance.go:386-387 (rebuildIndex BuildIndexKeyRecord error).
	mc2 := openBatch4MemConn(t)
	if _, err := mc2.ExecContext(ctx, "CREATE TABLE ri(id INTEGER PRIMARY KEY, x TEXT)", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mc2.ExecContext(ctx, "INSERT INTO ri VALUES (1, 'bad')", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := mc2.ExecContext(ctx, "CREATE INDEX ri_idx ON ri(x)", nil); err != nil {
		t.Fatal(err)
	}
	riTbl := mc2.catalog.Lookup("ri")
	riBad := *riTbl.Indexes[0]
	riBad.Keys = []ast.IndexKey{{Expr: &ast.FuncCall{Name: "json", Args: []ast.Expr{&ast.ColumnRef{Column: "x", Resolved: &ast.ResolvedColumn{SlotIndex: 1}}}}}}
	rtx, err := mc2.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		t.Fatal(err)
	}
	if err := rebuildIndex(ctx, rtx, riTbl, &riBad, mc2.hdr.PageSize, uint32(mc2.hdr.ReservedPerPage)); err == nil {
		t.Fatal("expected rebuildIndex BuildIndexKeyRecord error")
	}
	_ = rtx.Rollback()

	// driver/plan.go:294 (window projection compile error), 529-530 (recursive CTE ORDER BY + LIMIT error),
	// 559 (evalIntExpr runtime error), 648-649 (evalVtabMatches error), 760-761 (rewriteWindowExpr nil),
	// 917-918 & 921-922 (buildCompoundPlan LIMIT compile/runtime errors),
	// 1194-1206 (MergeJoin path), 1248-1249 (columnValueEvalWithAffinity non-none affinity).
	tblStub := &analyzer.Table{Name: "t", RootPage: 2, Columns: []analyzer.Column{{Name: "x"}}}
	winCall := &ast.FuncCall{Name: "row_number", Over: &ast.OverClause{}}
	if _, err := buildPlan(mc2.pager, nil, &analyzer.Analyzed{
		Source:     tblStub,
		Sources:    []*analyzer.Table{tblStub},
		HasWindow:  true,
		Stmt:       &ast.SelectStmt{},
		OutputCols: []ast.ResultCol{{Expr: winCall}, {Expr: &ast.ColumnRef{Column: "bad"}}},
	}, nil, nil); err == nil {
		t.Fatal("expected window projection compile error")
	}
	db := openBatch4MemDB(t)
	if _, err := db.Query("WITH RECURSIVE r(n) AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM r WHERE n < 3 ORDER BY n LIMIT nosuch_col) SELECT n FROM r"); err == nil {
		t.Fatal("expected recursive CTE ordered LIMIT error")
	}
	if _, err := evalIntExpr(&ast.FuncCall{Name: "json", Args: []ast.Expr{&ast.Literal{Kind: ast.LitString, Str: "{"}}}, nil); err == nil {
		t.Fatal("expected evalIntExpr runtime error")
	}
	badVTbl := &analyzer.Table{Name: "badv", Virtual: true, VirtualTbl: &errBestIndexVTab{}}
	badMatchWhere := &ast.MatchExpr{
		Expr:    &ast.ColumnRef{Column: "a", Resolved: &ast.ResolvedColumn{TableIndex: 0, ColIndex: 0, SlotIndex: 0}},
		Pattern: &ast.FuncCall{Name: "json", Args: []ast.Expr{&ast.Literal{Kind: ast.LitString, Str: "{"}}},
	}
	if _, err := buildPlan(nil, nil, &analyzer.Analyzed{Source: badVTbl, Sources: []*analyzer.Table{badVTbl}, Stmt: &ast.SelectStmt{Where: badMatchWhere}}, nil, nil); err == nil {
		t.Fatal("expected evalVtabMatches error")
	}
	if rewriteWindowExpr(nil, nil) != nil {
		t.Fatal("expected nil rewriteWindowExpr")
	}
	if _, err := db.Query("SELECT 1 UNION SELECT 2 LIMIT nosuch_col"); err == nil {
		t.Fatal("expected compound LIMIT compile error")
	}
	if _, err := db.Query("SELECT 1 UNION SELECT 2 LIMIT json('{')"); err == nil {
		t.Fatal("expected compound LIMIT runtime error")
	}
	bigPgr := &batch4BigPager{pages: 3000}
	tL := &analyzer.Table{Name: "l", RootPage: 2, Columns: []analyzer.Column{{Name: "k", Affinity: analyzer.AffinityInteger}}}
	tR := &analyzer.Table{Name: "r", RootPage: 3, Columns: []analyzer.Column{{Name: "k", Affinity: analyzer.AffinityInteger}}}
	joinTree := &ast.JoinExpr{
		Type:  ast.JoinInner,
		Left:  &ast.TableRef{Name: "l"},
		Right: &ast.TableRef{Name: "r"},
		On: &ast.BinaryOp{
			Op:    "=",
			Left:  &ast.ColumnRef{Column: "k", Resolved: &ast.ResolvedColumn{TableIndex: 0, ColIndex: 0, SlotIndex: 0, Affinity: uint8(analyzer.AffinityInteger)}},
			Right: &ast.ColumnRef{Column: "k", Resolved: &ast.ResolvedColumn{TableIndex: 1, ColIndex: 0, SlotIndex: 1, Affinity: uint8(analyzer.AffinityInteger)}},
		},
	}
	idx0 := 0
	mj, err := buildFromItem(bigPgr, nil, joinTree, []*analyzer.Table{tL, tR}, []int{0, 1}, &idx0, nil, nil, false, nil)
	if err != nil {
		t.Fatalf("MergeJoin buildFromItem failed: %v", err)
	}
	if _, ok := mj.(*exec.MergeJoin); !ok {
		t.Fatalf("expected *exec.MergeJoin, got %T", mj)
	}
	evAff := columnValueEvalWithAffinity(0, value.AffinityInteger)
	v, err := evAff(&exec.Row{Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("42")}}}, nil)
	if err != nil || v.Kind != format.ValueInt || v.Int != 42 {
		t.Fatalf("columnValueEvalWithAffinity = %v, err=%v", v, err)
	}
}

func TestBatch4StrictModeContract(t *testing.T) {
	ctx := context.Background()

	// ParseDSN preserves explicit rw vs rwc, defaults omitted mode to rwc (ro for daemon),
	// and rejects both mode=rw and mode=rwc with daemon=.
	cases := []struct {
		dsn  string
		want string
	}{
		{"/tmp/strict_a.db", "rwc"},
		{"/tmp/strict_a.db?mode=rw", "rw"},
		{"/tmp/strict_a.db?mode=rwc", "rwc"},
		{"/tmp/strict_a.db?mode=ro", "ro"},
		{":memory:", "rwc"},
		{"s3:///tmp/cont?db=app.db", "rwc"},
		{"s3:///tmp/cont?db=app.db&mode=rw", "rw"},
		{"s3:///tmp/cont?db=app.db&mode=rwc", "rwc"},
		{"s3:///tmp/cont?db=app.db&daemon=/tmp/d", "ro"},
		{"s3://k:s@s3.us-east-1.amazonaws.com/b?db=app.db", "rwc"},
		{"s3://k:s@s3.us-east-1.amazonaws.com/b?db=app.db&mode=rw", "rw"},
		{"s3://k:s@s3.us-east-1.amazonaws.com/b?db=app.db&mode=rwc", "rwc"},
		{"gcs://b/p?db=app.db&access_token=t", "rwc"},
		{"gcs://b/p?db=app.db&access_token=t&mode=rw", "rw"},
		{"gcs://b/p?db=app.db&access_token=t&mode=rwc", "rwc"},
		{"gcs://b/p?db=app.db&daemon=/tmp/d&auth=tok", "ro"},
		{"azure://a/c/p?db=app.db&account_key=k", "rwc"},
		{"azure://a/c/p?db=app.db&account_key=k&mode=rw", "rw"},
		{"azure://a/c/p?db=app.db&account_key=k&mode=rwc", "rwc"},
		{"azure://a/c/p?db=app.db&daemon=/tmp/d&auth=tok", "ro"},
		{"tcb://:tok@env1/b/app.db", "rwc"},
		{"tcb://:tok@env1/b/app.db?mode=rw", "rw"},
		{"tcb://:tok@env1/b/app.db?mode=rwc", "rwc"},
	}
	for _, tc := range cases {
		d, err := ParseDSN(tc.dsn)
		if err != nil {
			t.Fatalf("ParseDSN(%q) unexpected error: %v", tc.dsn, err)
		}
		if d.Mode != tc.want {
			t.Fatalf("ParseDSN(%q).Mode = %q, want %q", tc.dsn, d.Mode, tc.want)
		}
	}
	for _, bad := range []string{
		"s3:///tmp/cont?db=app.db&mode=rw&daemon=/tmp/d",
		"s3:///tmp/cont?db=app.db&mode=rwc&daemon=/tmp/d",
		"gcs://b/p?db=app.db&daemon=/tmp/d&auth=tok&mode=rwc",
		"azure://a/c/p?db=app.db&daemon=/tmp/d&auth=tok&mode=rwc",
	} {
		if _, err := ParseDSN(bad); !errors.Is(err, ErrInvalidDSN) {
			t.Fatalf("ParseDSN(%q) = %v, want ErrInvalidDSN", bad, err)
		}
	}

	// Local file contract.
	localDir := t.TempDir()
	missingLocal := filepath.Join(localDir, "missing.db")
	if _, err := OpenLocalFile(ctx, missingLocal, "invalid"); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("OpenLocalFile invalid mode = %v, want ErrInvalidDSN", err)
	}
	if _, err := OpenLocalFile(ctx, missingLocal, "rw"); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("OpenLocalFile missing rw = %v, want vfs.ErrNotFound", err)
	}
	if _, err := os.Stat(missingLocal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing mode=rw created %s: %v", missingLocal, err)
	}
	if _, err := os.Stat(missingLocal + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing mode=rw created WAL %s-wal: %v", missingLocal, err)
	}
	if _, err := OpenLocalFile(ctx, missingLocal, "ro"); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("OpenLocalFile missing ro = %v, want vfs.ErrNotFound", err)
	}

	// Omitted mode on openConn defaults to rwc and creates the file.
	omittedLocal := filepath.Join(localDir, "omitted.db")
	cOmit, err := openConn(ctx, &DSN{Path: omittedLocal})
	if err != nil {
		t.Fatalf("openConn omitted mode failed: %v", err)
	}
	_ = cOmit.Close()

	// mode=rwc creates; mode=rw opens existing and writes.
	dbPath := filepath.Join(localDir, "app.db")
	cCreate, err := OpenLocalFile(ctx, dbPath, "rwc")
	if err != nil {
		t.Fatalf("OpenLocalFile rwc failed: %v", err)
	}
	if _, err := cCreate.ExecContext(ctx, "CREATE TABLE t(a INT)", nil); err != nil {
		t.Fatal(err)
	}
	_ = cCreate.Close()

	cRW, err := OpenLocalFile(ctx, dbPath, "rw")
	if err != nil {
		t.Fatalf("OpenLocalFile existing rw failed: %v", err)
	}
	if _, err := cRW.ExecContext(ctx, "INSERT INTO t VALUES (7)", nil); err != nil {
		t.Fatal(err)
	}
	_ = cRW.Close()

	// Existing 0-byte local file opened with mode=rw initializes like SQLite.
	zeroLocal := filepath.Join(localDir, "zero.db")
	if err := os.WriteFile(zeroLocal, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cZero, err := OpenLocalFile(ctx, zeroLocal, "rw")
	if err != nil {
		t.Fatalf("OpenLocalFile zero-byte rw failed: %v", err)
	}
	_ = cZero.Close()

	// CBS FS container contract.
	emptyCont := t.TempDir()
	bkEmpty, err := fsbk.New(emptyCont)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openCBSFs(ctx, &DSN{Path: emptyCont, DB: "app.db", Mode: "bad"}); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("openCBSFs bad mode = %v, want ErrInvalidDSN", err)
	}
	if _, err := openCBSContainer(ctx, &DSN{Path: emptyCont, DB: "app.db", Mode: "rw"}, bkEmpty, t.TempDir(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "mode=rwc") {
		t.Fatalf("CBS mode=rw on empty container = %v, want mode=rwc error", err)
	}
	if _, err := os.Stat(filepath.Join(emptyCont, manifest.ManifestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("CBS mode=rw created manifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(emptyCont, manifest.KVFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("CBS mode=rw created kv file: %v", err)
	}

	// Create container via mode=rwc, then verify mode=rw rejects missing DB name without altering manifest.
	cCBS, err := openCBSFs(ctx, &DSN{Path: emptyCont, DB: "app.db", Mode: "rwc"})
	if err != nil {
		t.Fatalf("openCBSFs rwc failed: %v", err)
	}
	if _, err := cCBS.ExecContext(ctx, "CREATE TABLE t(a INT)", nil); err != nil {
		t.Fatal(err)
	}
	_ = cCBS.Close()

	if _, err := openCBSFs(ctx, &DSN{Path: emptyCont, DB: "other.db", Mode: "rw"}); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("openCBSFs missing db mode=rw = %v, want ErrInvalidDSN", err)
	}
	manObj, err := bkEmpty.Get(ctx, manifest.ManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	manBuf, err := io.ReadAll(manObj.Body)
	_ = manObj.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	man, err := manifest.Decode(manBuf)
	if err != nil {
		t.Fatal(err)
	}
	if man.FindActiveDBByName("other.db") != nil {
		t.Fatal("CBS mode=rw unexpectedly added missing db to manifest")
	}

	// Existing DB in container opens and writes under mode=rw.
	cCBSRW, err := openCBSFs(ctx, &DSN{Path: emptyCont, DB: "app.db", Mode: "rw"})
	if err != nil {
		t.Fatalf("openCBSFs existing db mode=rw failed: %v", err)
	}
	if _, err := cCBSRW.ExecContext(ctx, "INSERT INTO t VALUES (1)", nil); err != nil {
		t.Fatal(err)
	}
	_ = cCBSRW.Close()

	// Existing empty DB entry (len(BlocksOrig)==0) initializes under mode=rw.
	emptyDBCont := t.TempDir()
	bkEmptyDB, err := fsbk.New(emptyDBCont)
	if err != nil {
		t.Fatal(err)
	}
	emptyMan := &manifest.Manifest{
		Version:   manifest.Version,
		BlockSize: manifest.DefaultBlockSize,
		NameBytes: manifest.DefaultNameBytes,
		MaxDbID:   1,
		DBs:       []manifest.DB{{DbID: 1, Version: 1, Name: "zero.db"}},
	}
	enc, err := emptyMan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bkEmptyDB.Put(ctx, manifest.ManifestFile, bytes.NewReader(enc), backend.PutOptions{ContentLength: int64(len(enc))}); err != nil {
		t.Fatal(err)
	}
	cCBZero, err := openCBSFs(ctx, &DSN{Path: emptyDBCont, DB: "zero.db", Mode: "rw"})
	if err != nil {
		t.Fatalf("openCBSFs empty db entry mode=rw failed: %v", err)
	}
	_ = cCBZero.Close()

	// Verify openCBSFs omitted-mode path via ParseDSN.
	dsnOmit, err := ParseDSN("s3:///" + strings.TrimLeft(filepath.ToSlash(t.TempDir()), "/") + "?db=auto.db")
	if err != nil {
		t.Fatal(err)
	}
	cAuto, err := openConn(ctx, dsnOmit)
	if err != nil {
		t.Fatalf("openConn CBS omitted mode failed: %v", err)
	}
	_ = cAuto.Close()
}

func TestBatch4MultiPageSqliteSchema(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "bigschema.db")
	db, err := sql.Open("sqlite", dbPath+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA auto_vacuum = FULL"); err != nil {
		t.Fatal(err)
	}
	const tableCount = 80
	for i := 0; i < tableCount; i++ {
		ddl := fmt.Sprintf(
			"CREATE TABLE schema_tbl_%02d (id INTEGER PRIMARY KEY, alpha_col_%02d TEXT, beta_col_%02d INTEGER, gamma_col_%02d REAL, delta_col_%02d BLOB)",
			i, i, i, i, i,
		)
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("create table %d: %v", i, err)
		}
	}
	if _, err := db.ExecContext(ctx, "CREATE INDEX idx_schema_00 ON schema_tbl_00(alpha_col_00)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "CREATE VIEW v_schema_last AS SELECT id FROM schema_tbl_79"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO schema_tbl_00(id, alpha_col_00) VALUES (1, 'first')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO schema_tbl_79(id, alpha_col_79) VALUES (99, 'last')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify Page 1 actually grew into an InteriorTable (reading through WAL).
	checkConn, err := OpenLocalFile(ctx, dbPath, "ro")
	if err != nil {
		t.Fatal(err)
	}
	p1, err := checkConn.pager.ReadPage(ctx, 1)
	if err != nil {
		_ = checkConn.Close()
		t.Fatal(err)
	}
	p1Type := p1[format.HeaderSize]
	_ = checkConn.Close()
	if p1Type != byte(format.InteriorTable) {
		t.Fatalf("expected page 1 to be InteriorTable (0x%02x), got 0x%02x", byte(format.InteriorTable), p1Type)
	}

	// Reopen with strict mode=rw and verify catalog, rows, drop, and integrity_check.
	db2, err := sql.Open("sqlite", dbPath+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	db2.SetMaxOpenConns(1)
	var tblCnt int64
	if err := db2.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&tblCnt); err != nil {
		t.Fatal(err)
	}
	if tblCnt != tableCount {
		t.Fatalf("table count = %d, want %d", tblCnt, tableCount)
	}
	var sFirst, sLast string
	if err := db2.QueryRowContext(ctx, "SELECT alpha_col_00 FROM schema_tbl_00 WHERE id = 1").Scan(&sFirst); err != nil || sFirst != "first" {
		t.Fatalf("schema_tbl_00 = %q, err=%v", sFirst, err)
	}
	if err := db2.QueryRowContext(ctx, "SELECT alpha_col_79 FROM schema_tbl_79 WHERE id = 99").Scan(&sLast); err != nil || sLast != "last" {
		t.Fatalf("schema_tbl_79 = %q, err=%v", sLast, err)
	}
	for i := 1; i <= 40; i++ {
		if _, err := db2.ExecContext(ctx, fmt.Sprintf("DROP TABLE schema_tbl_%02d", i)); err != nil {
			t.Fatalf("drop table %d: %v", i, err)
		}
	}
	var ic string
	if err := db2.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&ic); err != nil || ic != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, err=%v", ic, err)
	}
	if _, err := db2.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := db2.Close(); err != nil {
		t.Fatal(err)
	}

	// Cross-check with real sqlite3 CLI when available.
	sqlite3Bin, _ := osexec.LookPath("sqlite3")
	if sqlite3Bin == "" {
		if _, statErr := os.Stat("/opt/android-sdk/platform-tools/sqlite3"); statErr == nil {
			sqlite3Bin = "/opt/android-sdk/platform-tools/sqlite3"
		}
	}
	if sqlite3Bin != "" {
		out, err := osexec.Command(sqlite3Bin, dbPath, "PRAGMA integrity_check;").CombinedOutput()
		if err != nil {
			t.Fatalf("sqlite3 integrity_check failed: %v (%s)", err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != "ok" {
			t.Fatalf("sqlite3 integrity_check = %q, want ok", got)
		}
	}
}

func TestBatch4CompoundInsertAndCTAS(t *testing.T) {
	ctx := context.Background()
	db := openBatch4MemDB(t)

	for _, stmt := range []string{
		"CREATE TABLE t(a INTEGER UNIQUE)",
		"CREATE TABLE src(x INTEGER, y TEXT, z REAL)",
		"CREATE TABLE log(v INTEGER)",
		"INSERT INTO src VALUES (10, 'hi', 1.5)",
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	// Compound INSERT with params, ORDER BY, LIMIT, ON CONFLICT, RETURNING.
	rows, err := db.QueryContext(ctx, "INSERT INTO t SELECT ? UNION SELECT ? ORDER BY 1 LIMIT 2 ON CONFLICT(a) DO NOTHING RETURNING a", 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		got = append(got, v)
	}
	_ = rows.Close()
	if fmt.Sprint(got) != "[1 2]" {
		t.Fatalf("compound INSERT RETURNING = %v, want [1 2]", got)
	}

	// Outer WITH and inner WITH on compound INSERT.
	if _, err := db.ExecContext(ctx, "WITH c(v) AS (SELECT 10) INSERT INTO t SELECT v FROM c UNION ALL SELECT 20"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO t WITH c(v) AS (SELECT 30) SELECT v FROM c UNION SELECT 40"); err != nil {
		t.Fatal(err)
	}
	var cnt int64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&cnt); err != nil || cnt != 6 {
		t.Fatalf("count(*) from t = %d, err=%v", cnt, err)
	}

	// Compound CTAS column affinities match SQLite 3.50.6.
	if _, err := db.ExecContext(ctx, "CREATE TABLE t1 AS SELECT x, y, z FROM src UNION SELECT 1, 'a', 2.5"); err != nil {
		t.Fatal(err)
	}
	var sql1 string
	if err := db.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name = 't1'").Scan(&sql1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql1, "x INT") || !strings.Contains(sql1, "y TEXT") || !strings.Contains(sql1, "z REAL") {
		t.Fatalf("unexpected t1 schema SQL: %q", sql1)
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE t2 AS SELECT 1 AS a, 'hi' AS b UNION SELECT 2, 'yo'"); err != nil {
		t.Fatal(err)
	}
	var sql2 string
	if err := db.QueryRowContext(ctx, "SELECT sql FROM sqlite_schema WHERE name = 't2'").Scan(&sql2); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToUpper(sql2), "INT") || strings.Contains(strings.ToUpper(sql2), "TEXT") {
		t.Fatalf("expected untyped columns for literal CTAS, got %q", sql2)
	}

	// Parameterized CTAS + ensureCurrent re-prepare after schemaVersion bump.
	ctasStmt, err := db.PrepareContext(ctx, "CREATE TABLE t3 AS WITH c(v) AS (SELECT ?) SELECT v FROM c UNION SELECT ? ORDER BY 1")
	if err != nil {
		t.Fatal(err)
	}
	defer ctasStmt.Close()
	if _, err := db.ExecContext(ctx, "CREATE TABLE bump_ver(id INT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := ctasStmt.ExecContext(ctx, 100, 200); err != nil {
		t.Fatal(err)
	}
	var sum3 int64
	if err := db.QueryRowContext(ctx, "SELECT sum(v) FROM t3").Scan(&sum3); err != nil || sum3 != 300 {
		t.Fatalf("sum(v) from t3 = %d, err=%v", sum3, err)
	}

	// Virtual table compound INSERT...SELECT.
	if _, err := db.ExecContext(ctx, "CREATE VIRTUAL TABLE vdocs USING fts5(body)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO vdocs SELECT 'alpha' UNION SELECT 'beta'"); err != nil {
		t.Fatal(err)
	}
	var matchCnt int64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM vdocs WHERE vdocs MATCH 'beta'").Scan(&matchCnt); err != nil || matchCnt != 1 {
		t.Fatalf("vdocs MATCH 'beta' count = %d, err=%v", matchCnt, err)
	}

	// Trigger compound INSERT...SELECT (exercises substQuery and EvalTriggerSelect with ast.Query).
	if _, err := db.ExecContext(ctx, "CREATE TRIGGER tr AFTER INSERT ON src BEGIN INSERT INTO log SELECT NEW.x UNION SELECT NEW.x + 100; END"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO src VALUES (5, 'five', 5.0)"); err != nil {
		t.Fatal(err)
	}
	var logSum int64
	if err := db.QueryRowContext(ctx, "SELECT sum(v) FROM log").Scan(&logSum); err != nil || logSum != 110 {
		t.Fatalf("sum(v) from log = %d, err=%v", logSum, err)
	}

	// EXPLAIN QUERY PLAN for compound INSERT...SELECT and error path.
	planRows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN INSERT INTO t SELECT 1 UNION SELECT 2")
	if err != nil {
		t.Fatal(err)
	}
	_ = planRows.Close()
	if _, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN WITH c AS (SELECT 1), c AS (SELECT 2) INSERT INTO t SELECT * FROM c"); err == nil {
		t.Fatal("expected duplicate CTE error in EXPLAIN INSERT")
	}
	if _, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN INSERT INTO t SELECT no_such_col FROM src"); err == nil {
		t.Fatal("expected analyze error in EXPLAIN INSERT")
	}

	// Inner WITH error paths in queryCatalog and nil queryWithClause.
	if _, err := db.ExecContext(ctx, "INSERT INTO t WITH c AS (SELECT 1), c AS (SELECT 2) SELECT * FROM c"); err == nil {
		t.Fatal("expected duplicate CTE error in INSERT inner WITH")
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE t_bad AS WITH c AS (SELECT 1), c AS (SELECT 2) SELECT * FROM c"); err == nil {
		t.Fatal("expected duplicate CTE error in CTAS inner WITH")
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO vdocs WITH c AS (SELECT 1), c AS (SELECT 2) SELECT * FROM c"); err == nil {
		t.Fatal("expected duplicate CTE error in vtab INSERT inner WITH")
	}
	if queryWithClause(nil) != nil {
		t.Fatal("expected queryWithClause(nil) == nil")
	}
}

func TestBatch4BTreeEmptyLeafSqlite3Interop(t *testing.T) {
	ctx := context.Background()
	sqlite3Bin, _ := osexec.LookPath("sqlite3")
	if sqlite3Bin == "" {
		if _, statErr := os.Stat("/opt/android-sdk/platform-tools/sqlite3"); statErr == nil {
			sqlite3Bin = "/opt/android-sdk/platform-tools/sqlite3"
		}
	}
	checkDB := func(t *testing.T, db *sql.DB, dbPath string, phase string) {
		t.Helper()
		var ic string
		if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&ic); err != nil || ic != "ok" {
			t.Fatalf("%s: CBS PRAGMA integrity_check = %q, err=%v", phase, ic, err)
		}
		if sqlite3Bin != "" {
			out, err := osexec.Command(sqlite3Bin, dbPath, "PRAGMA integrity_check;").CombinedOutput()
			if err != nil {
				t.Fatalf("%s: sqlite3 integrity_check failed: %v (%s)", phase, err, string(out))
			}
			if got := strings.TrimSpace(string(out)); got != "ok" {
				t.Fatalf("%s: sqlite3 integrity_check = %q, want ok", phase, got)
			}
		}
	}

	for _, autoVacuum := range []string{"NONE", "FULL"} {
		t.Run("auto_vacuum_"+autoVacuum, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "empty_leaf.db")
			open := func() *sql.DB {
				db, err := sql.Open("sqlite", dbPath+"?mode=rwc")
				if err != nil {
					t.Fatal(err)
				}
				return db
			}
			db := open()
			if _, err := db.ExecContext(ctx, "PRAGMA auto_vacuum = "+autoVacuum); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, pad TEXT)"); err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			// 1900-byte inline rows fit 2 per 4096-byte leaf; 1150 rows yield > 510 leaves (depth >= 3).
			pad := strings.Repeat("p", 1900)
			for i := 1; i <= 1150; i++ {
				if _, err := tx.ExecContext(ctx, "INSERT INTO t VALUES (?, ?)", i, pad); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			// Delete partial ranges (middle + tail) to empty non-root leaves.
			if _, err := db.ExecContext(ctx, "DELETE FROM t WHERE id BETWEEN 200 AND 700"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, "DELETE FROM t WHERE id >= 1000"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = open()
			checkDB(t, db, dbPath, "partial_delete")

			// Delete remaining rows so multi-level tree collapses back to an empty root leaf.
			if _, err := db.ExecContext(ctx, "DELETE FROM t"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = open()
			checkDB(t, db, dbPath, "full_delete")
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

package driver

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vfs"
	cbsvfs "github.com/eslizn/cbs/vfs/cbs"
	osvfs "github.com/eslizn/cbs/vfs/os"
	"github.com/eslizn/cbs/vtab"
)

type failBeginVTab struct {
	vtab.Table
	err error
}

func (f failBeginVTab) Begin() error    { return f.err }
func (f failBeginVTab) Commit() error   { return nil }
func (f failBeginVTab) Rollback() error { return nil }

type errReadCloser struct {
	err error
}

func (e errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e errReadCloser) Close() error             { return nil }

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

type stubProvider struct {
	cache.Provider
	pollErr     error
	prefetchErr error
	polled      atomic.Int32
	prefetched  atomic.Int32
}

func (s *stubProvider) Poll(context.Context) error {
	s.polled.Add(1)
	return s.pollErr
}

func (s *stubProvider) Prefetch(context.Context) error {
	s.prefetched.Add(1)
	return s.prefetchErr
}

type hookVFS struct {
	vfs.VFS
	openErr  error
	wrapFile func(vfs.File) vfs.File
}

func (h *hookVFS) Open(ctx context.Context, path string, flags vfs.OpenFlags) (vfs.File, error) {
	if h.openErr != nil {
		return nil, h.openErr
	}
	f, err := h.VFS.Open(ctx, path, flags)
	if err != nil {
		return nil, err
	}
	if h.wrapFile != nil {
		return h.wrapFile(f), nil
	}
	return f, nil
}

type hookFile struct {
	vfs.File
	readErr       error
	failReadAfter int32
	readCount     atomic.Int32
	writeErr      error
	truncateErr   error
	syncErr       error
	closeErr      error
}

func (f *hookFile) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	n := f.readCount.Add(1)
	if f.readErr != nil && (f.failReadAfter == 0 || n > f.failReadAfter) {
		return 0, f.readErr
	}
	return f.File.ReadAt(ctx, p, off)
}

func (f *hookFile) WriteAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return f.File.WriteAt(ctx, p, off)
}

func (f *hookFile) Truncate(ctx context.Context, size int64) error {
	if f.truncateErr != nil {
		return f.truncateErr
	}
	return f.File.Truncate(ctx, size)
}

func (f *hookFile) Sync(ctx context.Context, flags vfs.SyncFlags) error {
	if f.syncErr != nil {
		return f.syncErr
	}
	return f.File.Sync(ctx, flags)
}

func (f *hookFile) Close() error {
	err := f.File.Close()
	if f.closeErr != nil {
		return f.closeErr
	}
	return err
}

type faultBackend struct {
	inner backend.Backend

	listErr           error
	listKeys          []string
	getErr            error
	getBlockErr       error
	getIfNoneErr      error
	getBodyErr        error
	putErr            error
	putKeyErr         map[string]error
	putBlockErr       error
	putIfMatchErr     error
	putIfMatchOnce412 atomic.Int32
	putIfMatch412All  bool
	deleteErr         error
	deleteKeyErr      map[string]error
	deleteIfMatchErr  error
	deleteBatchErr    error
	batchCalls        atomic.Int32
	deleteCalls       atomic.Int32
}

func (f *faultBackend) List(ctx context.Context, prefix string) iter.Seq2[backend.ObjectInfo, error] {
	if f.listErr != nil {
		return func(yield func(backend.ObjectInfo, error) bool) {
			yield(backend.ObjectInfo{}, f.listErr)
		}
	}
	if len(f.listKeys) > 0 {
		return func(yield func(backend.ObjectInfo, error) bool) {
			for _, k := range f.listKeys {
				if !yield(backend.ObjectInfo{Key: k}, nil) {
					return
				}
			}
		}
	}
	return f.inner.List(ctx, prefix)
}

func (f *faultBackend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.getBlockErr != nil && key != manifest.ManifestFile {
		return nil, f.getBlockErr
	}
	if f.getBodyErr != nil && key != manifest.ManifestFile {
		return &backend.Object{ObjectInfo: backend.ObjectInfo{ETag: "bad"}, Body: errReadCloser{err: f.getBodyErr}}, nil
	}
	return f.inner.Get(ctx, key)
}

func (f *faultBackend) GetIfNoneMatch(ctx context.Context, key string, etag backend.ETag) (*backend.Object, error) {
	if f.getIfNoneErr != nil {
		return nil, f.getIfNoneErr
	}
	return f.inner.GetIfNoneMatch(ctx, key, etag)
}

func (f *faultBackend) Put(ctx context.Context, key string, data io.Reader, opts backend.PutOptions) (backend.ETag, error) {
	if f.putErr != nil {
		return "", f.putErr
	}
	if err, ok := f.putKeyErr[key]; ok {
		return "", err
	}
	if f.putBlockErr != nil && key != manifest.ManifestFile && key != manifest.KVFile {
		return "", f.putBlockErr
	}
	return f.inner.Put(ctx, key, data, opts)
}

func (f *faultBackend) PutIfMatch(ctx context.Context, key string, data io.Reader, opts backend.PutOptions, ifMatch backend.ETag) (backend.ETag, error) {
	if f.putIfMatch412All {
		return "", backend.ErrPreconditionFailed
	}
	if f.putIfMatchOnce412.Load() > 0 && f.putIfMatchOnce412.Add(-1) >= 0 {
		return "", backend.ErrPreconditionFailed
	}
	if f.putIfMatchErr != nil {
		return "", f.putIfMatchErr
	}
	return f.inner.PutIfMatch(ctx, key, data, opts, ifMatch)
}

func (f *faultBackend) Delete(ctx context.Context, key string) error {
	f.deleteCalls.Add(1)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if err, ok := f.deleteKeyErr[key]; ok {
		return err
	}
	return f.inner.Delete(ctx, key)
}

func (f *faultBackend) DeleteIfMatch(ctx context.Context, key string, ifMatch backend.ETag) error {
	if f.deleteIfMatchErr != nil {
		return f.deleteIfMatchErr
	}
	return f.inner.DeleteIfMatch(ctx, key, ifMatch)
}

func (f *faultBackend) Capabilities() backend.Capabilities {
	return f.inner.Capabilities()
}

type faultBatchBackend struct {
	*faultBackend
}

func (f *faultBatchBackend) DeleteBatch(ctx context.Context, keys []string) error {
	f.batchCalls.Add(1)
	if f.deleteBatchErr != nil {
		return f.deleteBatchErr
	}
	for _, k := range keys {
		if err := f.inner.Delete(ctx, k); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return err
		}
	}
	return nil
}

var (
	_ backend.Backend      = (*faultBackend)(nil)
	_ backend.BatchDeleter = (*faultBatchBackend)(nil)
)

func TestCoverage_HTTPLogAndObservingBackend(t *testing.T) {
	ctx := context.Background()
	if got := bcvClientFromContext(nil); got != "" {
		t.Fatalf("nil ctx client = %q", got)
	}
	var nilBuf *httpLogBuffer
	nilBuf.record("GET", "c", "u", time.Now(), time.Now(), nil)
	if got := nilBuf.snapshot(time.Now()); got != nil {
		t.Fatalf("nil buffer snapshot = %#v", got)
	}
	if got := wrapObservingBackend(nil, nil); got != nil {
		t.Fatalf("wrapObservingBackend(nil, nil) = %#v", got)
	}

	buf := newHTTPLogBuffer(0, 0)
	if buf.max != defaultHTTPLogMaxEntries || buf.timeout != defaultHTTPLogTimeout {
		t.Fatalf("defaults = (%d, %v)", buf.max, buf.timeout)
	}
	lim := newHTTPLogBuffer(2, 50*time.Millisecond)
	now := time.Now()
	lim.record("GET", "c1", "old", now.Add(-time.Second), now.Add(-time.Second), nil)
	lim.record("GET", "c1", "k1", now, now, backend.ErrNotModified)
	lim.record("GET", "c1", "k2", now, now, backend.ErrNotFound)
	lim.record("PUT", "c1", "k3", now, now, backend.ErrPreconditionFailed)
	lim.record("PUT", "c1", "k4", now, now, errors.New("boom"))
	entries := lim.snapshot(now)
	if len(entries) != 2 || entries[0].httpcode != 412 || entries[1].httpcode != 500 {
		t.Fatalf("entries = %#v", entries)
	}

	fs, err := fsbk.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fb := &faultBackend{inner: fs}
	ob := wrapObservingBackend(fb, buf)
	_, _ = ob.Put(withBCVClient(ctx, "cli"), "a.bin", bytes.NewReader([]byte("1")), backend.PutOptions{ContentLength: 1})
	_, _ = ob.Put(ctx, "b.bin", bytes.NewReader([]byte("2")), backend.PutOptions{ContentLength: 1})
	for _, err := range ob.List(ctx, "") {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	fb.listErr = errors.New("list fail")
	for range ob.List(ctx, "") {
	}
	fb.listErr = nil
	_ = ob.Delete(ctx, "a.bin")
	_ = ob.DeleteIfMatch(ctx, "b.bin", "bad")
	_ = ob.Capabilities()

	fbb := &faultBatchBackend{faultBackend: fb}
	obb := wrapObservingBackend(fbb, buf).(backend.BatchDeleter)
	_ = obb.DeleteBatch(ctx, nil)
	_ = obb.DeleteBatch(ctx, []string{"x"})
	_ = obb.DeleteBatch(ctx, []string{"x", "y"})
	if snap := buf.snapshot(time.Now()); len(snap) == 0 {
		t.Fatal("expected recorded http log entries")
	}
}

func TestCoverage_DSNOptionsAndCBSWrappers(t *testing.T) {
	ctx := context.Background()
	for _, bad := range []string{
		"s3:///tmp/c?db=app.db&cache_slots=0",
		"s3:///tmp/c?db=app.db&cache_size=abc",
		"s3:///tmp/c?db=app.db&nrequest=-1",
		"s3:///tmp/c?db=app.db&poll_interval=-1s",
		"s3:///tmp/c?db=app.db&poll_interval=nope",
		"s3:///tmp/c?db=app.db&autoupload=maybe",
		"s3:///tmp/c?db=app.db&http_timeout=nope",
		"gcs://b?db=app.db&access_token=tok&cache_slots=bad",
		"azure://acct/cont?db=app.db&account_key=a2V5&cache_slots=bad",
		"tcb://id:key@ep/bucket/app.db?cache_slots=bad",
		"s3://key:secret@s3.us-east-1.amazonaws.com/bucket?db=app.db&cache_slots=bad",
	} {
		if _, err := ParseDSN(bad); err == nil {
			t.Fatalf("expected ParseDSN error for %q", bad)
		}
	}

	d, err := ParseDSN("s3:///tmp/c?db=app.db&cache_size=100&nrequest=99&poll_interval=250&http_timeout=5&autoupload=0")
	if err != nil {
		t.Fatal(err)
	}
	if d.NRequest != 32 || d.PollInterval != 250*time.Millisecond || d.HTTPTimeout != 5*time.Second || d.AutoUpload {
		t.Fatalf("parsed options = %+v", d)
	}
	if got := resolveCacheSlots(d, 4096); got != 1 {
		t.Fatalf("resolveCacheSlots small = %d, want 1", got)
	}
	d.CacheSize = 16384
	if got := resolveCacheSlots(d, 4096); got != 4 {
		t.Fatalf("resolveCacheSlots exact = %d, want 4", got)
	}

	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fs, err := fsbk.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	var sc sharedBlockCache
	c1 := sc.getOrCreate(fs, 4)
	c2 := sc.getOrCreate(fs, 4)
	if c1 != c2 {
		t.Fatal("expected shared cache reuse")
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	for _, remoteDSN := range []string{
		"tcb://id:key@localhost:1/bucket/app.db",
		"gcs://bucket?db=app.db&access_token=tok",
		"azure://acct/cont?db=app.db&account_key=a2V5",
		"s3://key:secret@127.0.0.1:1/bucket?db=app.db",
	} {
		parsed, pErr := ParseDSN(remoteDSN)
		if pErr != nil {
			t.Fatalf("parse %q: %v", remoteDSN, pErr)
		}
		_, _ = openConnWithConnector(cctx, parsed, nil)
	}

	conn := openTestCBSConn(t, "s3://"+dir+"?db=app.db&mode=rwc&autoupload=0")
	defer conn.Close()
	execAll(t, conn, "PRAGMA bcv_client = 'cli-tx'", "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)")
	// Cover SAVEPOINT startedTx activeTx branch on CBS connection.
	execAll(t, conn, "SAVEPOINT sp1", "RELEASE sp1")

	tx, err := conn.BeginTx(ctx, driver.TxOptions{ReadOnly: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA bcv_poll", nil); err == nil {
		t.Fatal("expected bcv_poll error inside tx")
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA bcv_upload", nil); err == nil {
		t.Fatal("expected bcv_upload error inside tx")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	execAll(t, conn, "INSERT INTO t VALUES(1, 'dirty-wal')")
	if _, err := conn.ExecContext(ctx, "PRAGMA bcv_poll", nil); err == nil {
		t.Fatal("expected bcv_poll error with dirty local WAL")
	}
	execAll(t, conn, "PRAGMA bcv_upload")

	origBk := conn.cbs.backend
	conn.cbs.backend = &faultBackend{inner: origBk, getErr: errors.New("poll boom"), getIfNoneErr: errors.New("poll boom")}
	conn.mu.Lock()
	if err := conn.reloadIfStaleOpts(ctx, true); err == nil {
		conn.mu.Unlock()
		t.Fatal("expected force reload error")
	}
	if err := conn.reloadIfStaleOpts(ctx, false); err != nil {
		conn.mu.Unlock()
		t.Fatalf("expected stale-tolerant implicit reload, got %v", err)
	}
	conn.mu.Unlock()
	conn.cbs.backend = origBk

	conn.mu.Lock()
	wtx, err := conn.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		conn.mu.Unlock()
		t.Fatal(err)
	}
	conn.openTx = wtx
	conn.cbs.activeTx.Store(1)
	conn.runtime.PushTransaction("transaction")
	_ = wtx.Rollback()
	if err := conn.finishWriteCommit(ctx, wtx, 0, "test"); err == nil {
		conn.mu.Unlock()
		t.Fatal("expected finishWriteCommit error on rolled-back tx")
	}
	conn.mu.Unlock()

	conn.catalog.AddTable(&analyzer.Table{
		Name:       "vt_fail_begin",
		Virtual:    true,
		VirtualTbl: failBeginVTab{err: errors.New("begin boom")},
	})
	if _, err := conn.ExecContext(ctx, "BEGIN", nil); err == nil {
		t.Fatal("expected BEGIN failure from vtab")
	}
}

func TestCoverage_ReindexAndVacuumEdges(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "maint.db")
	conn, err := OpenLocalFile(ctx, dbPath, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	execAll(t, conn,
		"CREATE TABLE t(id INTEGER PRIMARY KEY, k TEXT COLLATE NOCASE)",
		"CREATE INDEX idx_k ON t(k)",
		"INSERT INTO t VALUES(1, 'a')",
	)
	attPath := filepath.Join(dir, "att.db")
	attConn, err := OpenLocalFile(ctx, attPath, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, attConn, "CREATE TABLE a(id INT PRIMARY KEY, x INT)", "CREATE INDEX idx_ax ON a(x)")
	_ = attConn.Close()
	execAll(t, conn, fmt.Sprintf("ATTACH DATABASE '%s' AS aux", attPath))

	st := &Stmt{conn: conn, catalog: conn.catalog}
	if _, err := st.execReindex(ctx, &ast.ReindexStmt{Schema: "temp"}); err != nil {
		t.Fatalf("REINDEX temp: %v", err)
	}
	if _, err := st.execReindex(ctx, &ast.ReindexStmt{Schema: "aux"}); err == nil {
		t.Fatal("expected read-only error for REINDEX aux")
	}
	if _, err := st.execReindex(ctx, &ast.ReindexStmt{Schema: "nosuch"}); err == nil {
		t.Fatal("expected unknown database error")
	}
	dupIdx := &analyzer.Index{Name: "dup", Table: "t", RootPage: conn.catalog.Lookup("t").Indexes[0].RootPage, Columns: []int{1}}
	tbl := conn.catalog.Lookup("t")
	tbl.Indexes = append(tbl.Indexes, dupIdx, dupIdx)
	if _, err := st.execReindex(ctx, &ast.ReindexStmt{Name: "t"}); err != nil {
		t.Fatalf("REINDEX t with duplicate index ptr: %v", err)
	}
	if indexIsExprOrPartial(dupIdx) {
		t.Fatal("expected false for plain index")
	}
	if !indexUsesCollation(tbl, dupIdx, "NOCASE") {
		t.Fatal("expected column-level NOCASE fallback")
	}
	plainColTbl := &analyzer.Table{Columns: []analyzer.Column{{Name: "a"}}}
	if !indexUsesCollation(plainColTbl, &analyzer.Index{Columns: []int{0}}, "BINARY") {
		t.Fatal("expected BINARY default fallback")
	}

	// parseVacuumTarget error, opaque relative URI, and localhost path URI.
	for _, bad := range []string{
		"file://%zz",
		"file://remotehost/tmp/a.db",
		"file:%zz",
		"file:?reserve=0",
	} {
		if _, _, err := parseVacuumTarget(bad, 0); err == nil {
			t.Fatalf("expected parseVacuumTarget error for %q", bad)
		}
	}
	gotRel, gotRes, err := parseVacuumTarget("file:rel.db?reserve=16", 0)
	if err != nil || gotRel != "rel.db" || gotRes != 16 {
		t.Fatalf("parseVacuumTarget opaque = (%q, %d, %v)", gotRel, gotRes, err)
	}
	gotAbs, gotRes2, err := parseVacuumTarget("file://localhost/tmp/ok.db?reserve=16", 0)
	if err != nil || gotAbs != "/tmp/ok.db" || gotRes2 != 16 {
		t.Fatalf("parseVacuumTarget localhost = (%q, %d, %v)", gotAbs, gotRes2, err)
	}
	if err := vacuumCopy(ctx, conn, filepath.Join(dir, "vcopy.db")); err != nil {
		t.Fatal(err)
	}
	if err := vacuumCopyWithReserve(ctx, conn, filepath.Join(dir, "no-such-dir", "x.db"), 0); err == nil {
		t.Fatal("expected CantOpen on missing dir")
	}
	// Local-file in-place VACUUM error path cleans up temp files.
	conn.catalog.AddTable(&analyzer.Table{Name: "bad_local_vac", SQL: "INVALID SQL"})
	if _, err := st.execVacuum(ctx, &ast.VacuumStmt{}); err == nil {
		t.Fatal("expected local-file VACUUM error")
	}
	conn.mu.Lock()
	if err := conn.reloadCatalog(ctx, conn.pager, false); err != nil {
		conn.mu.Unlock()
		t.Fatal(err)
	}
	conn.mu.Unlock()
	st.catalog = conn.catalog

	// :memory: VACUUM error paths (canceled ctx and bad table DDL).
	mem, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	execAll(t, mem, "CREATE TABLE mt(id INT PRIMARY KEY)")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	memStmt := &Stmt{conn: mem, catalog: mem.catalog}
	if _, err := memStmt.execVacuum(cctx, &ast.VacuumStmt{}); err == nil {
		t.Fatal("expected canceled ctx error on :memory: VACUUM")
	}
	mem.catalog.AddTable(&analyzer.Table{Name: "bad_vac", SQL: "INVALID SQL"})
	if _, err := memStmt.execVacuum(ctx, &ast.VacuumStmt{}); err == nil {
		t.Fatal("expected vacuumCopyToConn error on :memory: VACUUM")
	}

	// CBS VACUUM error paths.
	cdir := filepath.Join(dir, "cbs-vac-err")
	if err := os.MkdirAll(cdir, 0o755); err != nil {
		t.Fatal(err)
	}
	cc := openTestCBSConn(t, "s3://"+cdir+"?db=app.db&mode=rwc&autoupload=1")
	defer cc.Close()
	execAll(t, cc, "CREATE TABLE t(id INT PRIMARY KEY, v TEXT)", "INSERT INTO t VALUES(1, 'ok')")
	ccStmt := &Stmt{conn: cc, catalog: cc.catalog}
	if _, err := ccStmt.execVacuum(cctx, &ast.VacuumStmt{}); err == nil {
		t.Fatal("expected canceled ctx error on CBS VACUUM")
	}
	cc.catalog.AddTable(&analyzer.Table{Name: "bad_vac", SQL: "INVALID SQL"})
	if _, err := ccStmt.execVacuum(ctx, &ast.VacuumStmt{}); err == nil {
		t.Fatal("expected vacuumCopyToConn error on CBS VACUUM")
	}
	cc.mu.Lock()
	if err := cc.reloadCatalog(ctx, cc.pager, false); err != nil {
		cc.mu.Unlock()
		t.Fatal(err)
	}
	cc.mu.Unlock()
	ccStmt.catalog = cc.catalog

	// Read-only cbsFile triggers ReplaceContent error.
	origFile := cc.cbs.cbsFile
	roFile, err := cbsvfs.Open(origFile.CurrentSnapshot(), cbsvfs.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	cc.cbs.cbsFile = roFile
	if _, err := ccStmt.execVacuum(ctx, &ast.VacuumStmt{}); err == nil {
		t.Fatal("expected ReplaceContent ReadOnly error on CBS VACUUM")
	}
	cc.cbs.cbsFile = origFile
	_ = roFile.Close()

	// Closed separate WAL triggers c.wal.Reset error without breaking wpager reads in vacuumCopyToConn.
	cwf, err := osvfs.New("").Open(ctx, filepath.Join(dir, "closed-cbs-wal"), vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	cw, err := wal.Open(ctx, cwf, 4096)
	if err != nil {
		_ = cwf.Close()
		t.Fatal(err)
	}
	_ = cw.Close()
	_ = cwf.Close()
	origCCWal := cc.wal
	cc.wal = cw
	if _, err := ccStmt.execVacuum(ctx, &ast.VacuumStmt{}); err == nil || !strings.Contains(err.Error(), "reset WAL") {
		t.Fatalf("expected CBS VACUUM reset WAL error, got %v", err)
	}
	cc.wal = origCCWal

	// autoUpload=1 drainWALToCBS error.
	origBk := cc.cbs.backend
	cc.cbs.backend = &faultBackend{inner: origBk, putErr: errors.New("put boom")}
	cc.cbs.uploader.Backend = cc.cbs.backend
	if _, err := ccStmt.execVacuum(ctx, &ast.VacuumStmt{}); err == nil {
		t.Fatal("expected CBS VACUUM upload error")
	}
	cc.cbs.backend = origBk
	cc.cbs.uploader.Backend = origBk
}

func TestCoverage_ContainerFaultsAndConnGuards(t *testing.T) {
	ctx := context.Background()
	if err := runParallel(ctx, 1, 0, nil); err != nil {
		t.Fatalf("runParallel n=0: %v", err)
	}
	dir := t.TempDir()
	contDir := filepath.Join(dir, "c")
	contDSN := "s3://" + contDir

	for _, bad := range []string{
		":memory:",
		"http://not-sqlite",
		filepath.Join(dir, "local.db"),
		"s3://%zz",
		"s3:///tmp/c?db=app.db&cache_slots=bad",
		"s3:///tmp/c?cache_slots=bad",
	} {
		if _, err := parseContainerDSN(bad); err == nil {
			t.Fatalf("expected parseContainerDSN error for %q", bad)
		}
	}
	if err := validateDBName(""); err == nil {
		t.Fatal("expected empty db name error")
	}
	if err := validateDBName(strings.Repeat("a", manifest.DBNameSize)); err == nil {
		t.Fatal("expected overlong db name error")
	}
	if err := validateDBName("a\x00b"); err == nil {
		t.Fatal("expected NUL db name error")
	}
	if got := effectiveConcurrency(0); got != upload.DefaultConcurrency {
		t.Fatalf("effectiveConcurrency(0) = %d", got)
	}
	if got := effectiveConcurrency(999); got != upload.MaxConcurrency {
		t.Fatalf("effectiveConcurrency(999) = %d", got)
	}

	// Build a valid local DB file for upload tests.
	localDB := filepath.Join(dir, "src.db")
	lc, err := OpenLocalFile(ctx, localDB, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, lc, "CREATE TABLE t(id INTEGER PRIMARY KEY, body TEXT)", "INSERT INTO t VALUES(1, '"+strings.Repeat("z", 5000)+"')")
	_ = lc.Close()

	// Bad local DB files.
	tinyDB := filepath.Join(dir, "tiny.db")
	if err := os.WriteFile(tinyDB, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readLocalDBWithWAL(ctx, tinyDB); err == nil {
		t.Fatal("expected error for tiny db file")
	}
	corruptDB := filepath.Join(dir, "corrupt.db")
	if err := os.WriteFile(corruptDB, make([]byte, format.HeaderSize), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readLocalDBWithWAL(ctx, corruptDB); err == nil {
		t.Fatal("expected error for corrupt db header")
	}
	emptyDB := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(emptyDB, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if data, hdr, err := readLocalDBWithWAL(ctx, emptyDB); err != nil || len(data) != 0 || hdr != nil {
		t.Fatalf("empty db = (%d, %v, %v)", len(data), hdr, err)
	}

	// readLocalDBWithWAL: corrupt WAL, padded DB (wantLen < len(data)), WAL Open/Read error,
	// WAL growth changing DBSizePages, and corrupt Page 1 magic in WAL.
	corruptWalDB := filepath.Join(dir, "cwal.db")
	if err := os.WriteFile(corruptWalDB, mustReadFile(t, localDB), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptWalDB+"-wal", []byte("not-a-wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readLocalDBWithWAL(ctx, corruptWalDB); err == nil {
		t.Fatal("expected corrupt wal.Open error")
	}

	// DB with uncheckpointed WAL frames + padded tail triggers wantLen < len(data).
	padDB := filepath.Join(dir, "pad.db")
	pc, err := OpenLocalFile(ctx, padDB, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, pc, "PRAGMA wal_autocheckpoint = 0", "CREATE TABLE p(id INT PRIMARY KEY, s TEXT)", "INSERT INTO p VALUES(1, '"+strings.Repeat("a", 5000)+"')")
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	rawPad := mustReadFile(t, padDB)
	if err := os.WriteFile(padDB, append(rawPad, make([]byte, 32768)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readLocalDBWithWAL(ctx, padDB); err != nil {
		t.Fatalf("readLocalDBWithWAL padded db: %v", err)
	}

	// containerLocalVFS Open error and ReadAt error during w.Read.
	origVFS := containerLocalVFS
	defer func() { containerLocalVFS = origVFS }()
	containerLocalVFS = &hookVFS{VFS: origVFS, openErr: errors.New("vfs open fail")}
	if _, _, err := readLocalDBWithWAL(ctx, padDB); err == nil {
		t.Fatal("expected vfs open error on WAL")
	}
	containerLocalVFS = &hookVFS{VFS: origVFS, wrapFile: func(f vfs.File) vfs.File {
		return &hookFile{File: f, readErr: errors.New("wal read fail"), failReadAfter: 100000}
	}}
	// Use a wrapper that fails only once wal.Open finishes (afterCommittedPages).
	var readCalls atomic.Int32
	containerLocalVFS = &hookVFS{VFS: origVFS, wrapFile: func(f vfs.File) vfs.File {
		return &walLateFailFile{File: f, calls: &readCalls}
	}}
	// Determine exact ReadAt count used by wal.Open on padDB-wal.
	if _, _, err := readLocalDBWithWAL(ctx, padDB); err != nil {
		t.Fatalf("baseline wal read failed: %v", err)
	}
	// Repeat with failReadAfter set to 1 less than baseline so w.Read fails reliably.
	totalReads := readCalls.Load()
	if totalReads > 1 {
		containerLocalVFS = &hookVFS{VFS: origVFS, wrapFile: func(f vfs.File) vfs.File {
			return &hookFile{File: f, readErr: errors.New("wal read boom"), failReadAfter: totalReads - 1}
		}}
		if _, _, err := readLocalDBWithWAL(ctx, padDB); err == nil {
			t.Fatal("expected wal Read error")
		}
	}
	containerLocalVFS = origVFS

	// WAL with corrupt Page 1 magic triggers DecodeDBHeader error after overlay.
	badP1DB := filepath.Join(dir, "badp1.db")
	if err := os.WriteFile(badP1DB, mustReadFile(t, localDB), 0o600); err != nil {
		t.Fatal(err)
	}
	wf, err := osvfs.New("").Open(ctx, badP1DB+"-wal", vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	w, err := wal.Open(ctx, wf, 4096)
	if err != nil {
		_ = wf.Close()
		t.Fatal(err)
	}
	if _, err := w.AppendFrame(ctx, 1, bytes.Repeat([]byte{'X'}, 4096), 2); err != nil {
		_ = w.Close()
		_ = wf.Close()
		t.Fatal(err)
	}
	_ = w.Close()
	_ = wf.Close()
	if _, _, err := readLocalDBWithWAL(ctx, badP1DB); err == nil {
		t.Fatal("expected DecodeDBHeader error after corrupt Page 1 WAL frame")
	}

	// CreateContainer defaults, MkdirAll failure, and backend factory error.
	if err := CreateContainer(ctx, "s3://"+filepath.Join(dir, "defaults"), ContainerConfig{}); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dir, "file-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CreateContainer(ctx, "s3://"+filepath.Join(blocker, "sub"), ContainerConfig{BlockSize: 4096, NameBytes: 24}); err == nil {
		t.Fatal("expected MkdirAll error")
	}

	// Seed FS container via real CreateContainer + UploadDatabase.
	if err := CreateContainer(ctx, contDSN, ContainerConfig{BlockSize: 4096, NameBytes: 24}); err != nil {
		t.Fatal(err)
	}
	if err := UploadDatabase(ctx, contDSN, localDB, "seed.db"); err != nil {
		t.Fatal(err)
	}

	// Validation & non-CBS guards.
	if err := CreateContainer(ctx, ":memory:", ContainerConfig{}); err == nil {
		t.Fatal("expected non-CBS error")
	}
	if err := CreateContainer(ctx, contDSN, ContainerConfig{BlockSize: 1024}); err == nil {
		t.Fatal("expected small block size error")
	}
	if err := UploadDatabase(ctx, contDSN, localDB, ""); err == nil {
		t.Fatal("expected empty remoteDB error")
	}
	if err := UploadDatabase(ctx, ":memory:", localDB, "x.db"); err == nil {
		t.Fatal("expected non-CBS upload error")
	}
	if err := UploadDatabase(ctx, contDSN, filepath.Join(dir, "missing.db"), "x.db"); err == nil {
		t.Fatal("expected missing localDB error")
	}
	// BlockSize < PageSize error.
	bigPageDB := filepath.Join(dir, "bigpage.db")
	rawBig := append([]byte(nil), mustReadFile(t, localDB)...)
	rawBig[16] = 0x20
	rawBig[17] = 0x00 // 8192 page size > 4096 block size
	if err := os.WriteFile(bigPageDB, rawBig, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UploadDatabase(ctx, contDSN, bigPageDB, "big.db"); err == nil {
		t.Fatal("expected ErrBlockSizePageSize")
	}
	// MakeID error via containerRandReader (use unique content so MD5 dedup doesn't skip MakeID).
	diffDB := filepath.Join(dir, "rand-diff.db")
	rawDiff := append([]byte(nil), mustReadFile(t, localDB)...)
	rawDiff[len(rawDiff)-1] ^= 0xff
	if err := os.WriteFile(diffDB, rawDiff, 0o600); err != nil {
		t.Fatal(err)
	}
	origRand := containerRandReader
	containerRandReader = errReader{err: errors.New("rand boom")}
	if err := UploadDatabase(ctx, contDSN, diffDB, "rand-err.db"); err == nil {
		containerRandReader = origRand
		t.Fatal("expected MakeID rand error")
	}
	containerRandReader = origRand

	if err := DownloadDatabase(ctx, ":memory:", "seed.db", filepath.Join(dir, "d.db")); err == nil {
		t.Fatal("expected non-CBS download error")
	}
	if err := DownloadDatabase(ctx, contDSN, "missing.db", filepath.Join(dir, "d.db")); err == nil {
		t.Fatal("expected missing remoteDB error")
	}
	if err := CopyDatabase(ctx, contDSN, "seed.db", ""); err == nil {
		t.Fatal("expected empty dstDB error")
	}
	if err := CopyDatabase(ctx, ":memory:", "seed.db", "c2.db"); err == nil {
		t.Fatal("expected non-CBS copy error")
	}
	if err := CopyDatabase(ctx, contDSN, "missing.db", "c2.db"); err == nil {
		t.Fatal("expected missing srcDB error")
	}
	if err := CopyDatabase(ctx, contDSN, "seed.db", "seed.db"); err == nil {
		t.Fatal("expected duplicate dstDB error")
	}
	if err := DeleteDatabase(ctx, ":memory:", "seed.db"); err == nil {
		t.Fatal("expected non-CBS delete error")
	}
	if err := DeleteDatabase(ctx, contDSN, "missing.db"); err == nil {
		t.Fatal("expected missing delete error")
	}
	if err := DestroyContainer(ctx, ":memory:"); err == nil {
		t.Fatal("expected non-CBS destroy error")
	}
	if _, err := ListDatabases(ctx, ":memory:"); err == nil {
		t.Fatal("expected non-CBS list error")
	}

	// Swap containerBackendForDSN with factory error.
	origFactory := containerBackendForDSN
	defer func() { containerBackendForDSN = origFactory }()
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) {
		return nil, errors.New("backend factory boom")
	}
	if err := CreateContainer(ctx, contDSN, ContainerConfig{BlockSize: 4096, NameBytes: 24}); err == nil {
		t.Fatal("expected CreateContainer backend factory error")
	}
	if _, err := ListDatabases(ctx, contDSN); err == nil {
		t.Fatal("expected ListDatabases backend factory error")
	}

	// Swap containerBackendForDSN with faultBackend.
	realFS, err := fsbk.New(contDir)
	if err != nil {
		t.Fatal(err)
	}
	fb := &faultBackend{inner: realFS}
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return fb, nil }

	// CreateContainer Put error on manifest and on KVFile (on a separate container dir so contDir stays intact).
	kvErrDir := filepath.Join(dir, "kv-err-cont")
	if err := os.MkdirAll(kvErrDir, 0o755); err != nil {
		t.Fatal(err)
	}
	kvErrFS, err := fsbk.New(kvErrDir)
	if err != nil {
		t.Fatal(err)
	}
	kvFB := &faultBackend{inner: kvErrFS, putErr: errors.New("put manifest fail")}
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return kvFB, nil }
	if err := CreateContainer(ctx, "s3://"+kvErrDir, ContainerConfig{BlockSize: 4096, NameBytes: 24}); err == nil {
		t.Fatal("expected manifest put error")
	}
	kvFB.putErr = nil
	kvFB.putKeyErr = map[string]error{manifest.KVFile: errors.New("put kv fail")}
	if err := CreateContainer(ctx, "s3://"+kvErrDir, ContainerConfig{BlockSize: 4096, NameBytes: 24}); err == nil {
		t.Fatal("expected kv put error")
	}
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return fb, nil }

	// ListDatabases skips Deleted entries.
	manCur, etagCur, err := upload.FetchManifest(ctx, realFS)
	if err != nil {
		t.Fatal(err)
	}
	manWithDel := *manCur
	if manWithDel.MaxDbID < 77 {
		manWithDel.MaxDbID = 77
	}
	manWithDel.DBs = append(append([]manifest.DB(nil), manCur.DBs...), manifest.DB{DbID: 77, Name: "del.db", Deleted: true})
	encDel, err := manWithDel.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := realFS.PutIfMatch(ctx, manifest.ManifestFile, bytes.NewReader(encDel), backend.PutOptions{ContentLength: int64(len(encDel))}, etagCur); err != nil {
		t.Fatal(err)
	}
	listed, err := ListDatabases(ctx, contDSN)
	if err != nil || len(listed) != 1 || listed[0].Name != "seed.db" {
		t.Fatalf("ListDatabases with deleted = %#v, err=%v", listed, err)
	}
	// mutateContainerManifest Encode error.
	if err := mutateContainerManifest(ctx, realFS, "bad encode", func(_ context.Context, m *manifest.Manifest) error {
		m.Version = 99
		return nil
	}); err == nil {
		t.Fatal("expected man.Encode error")
	}

	// DestroyContainer List error, Delete error on block & manifest, empty dir.
	emptyDir := filepath.Join(dir, "empty-cont")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	emptyFS, err := fsbk.New(emptyDir)
	if err != nil {
		t.Fatal(err)
	}
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return emptyFS, nil }
	if err := DestroyContainer(ctx, "s3://"+emptyDir); err != nil {
		t.Fatalf("DestroyContainer empty: %v", err)
	}
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return fb, nil }
	fb.listErr = errors.New("list fail")
	if err := DestroyContainer(ctx, contDSN); err == nil {
		t.Fatal("expected destroy list error")
	}
	fb.listErr = nil
	fb.deleteErr = errors.New("delete fail")
	if err := DestroyContainer(ctx, contDSN); err == nil {
		t.Fatal("expected destroy delete error")
	}
	fb.deleteErr = nil
	fb.deleteKeyErr = map[string]error{manifest.ManifestFile: errors.New("manifest delete fail")}
	if err := DestroyContainer(ctx, contDSN); err == nil {
		t.Fatal("expected destroy manifest delete error")
	}
	fb.deleteKeyErr = nil
	// Re-seed container since previous Destroy deleted non-manifest files.
	containerBackendForDSN = origFactory
	if err := CreateContainer(ctx, contDSN, ContainerConfig{BlockSize: 4096, NameBytes: 24}); err != nil {
		t.Fatal(err)
	}
	if err := UploadDatabase(ctx, contDSN, localDB, "seed.db"); err != nil {
		t.Fatal(err)
	}
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return fb, nil }

	// FetchManifest errors across operations.
	fb.getErr = errors.New("get fail")
	if _, err := ListDatabases(ctx, contDSN); err == nil {
		t.Fatal("expected list get error")
	}
	if err := UploadDatabase(ctx, contDSN, localDB, "u1.db"); err == nil {
		t.Fatal("expected upload fetch error")
	}
	if err := DownloadDatabase(ctx, contDSN, "seed.db", filepath.Join(dir, "d.db")); err == nil {
		t.Fatal("expected download fetch error")
	}
	if err := CopyDatabase(ctx, contDSN, "seed.db", "c3.db"); err == nil {
		t.Fatal("expected copy fetch error")
	}
	if err := DeleteDatabase(ctx, contDSN, "seed.db"); err == nil {
		t.Fatal("expected delete fetch error")
	}
	fb.getErr = nil

	// UploadDatabase block PUT error, OCC 412 retry success, PutIfMatch error, OCC exhaustion.
	localDB2 := filepath.Join(dir, "src2.db")
	lc2, err := OpenLocalFile(ctx, localDB2, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, lc2, "CREATE TABLE t2(id INT PRIMARY KEY, body TEXT)", "INSERT INTO t2 VALUES(1, '"+strings.Repeat("q", 5000)+"')")
	_ = lc2.Close()

	fb.putBlockErr = errors.New("block put fail")
	if err := UploadDatabase(ctx, contDSN, localDB2, "u2.db"); err == nil {
		t.Fatal("expected block put error")
	}
	fb.putBlockErr = nil
	fb.putIfMatchErr = errors.New("pim fail")
	if err := UploadDatabase(ctx, contDSN, localDB2, "u2.db"); err == nil {
		t.Fatal("expected PutIfMatch error")
	}
	fb.putIfMatchErr = nil
	fb.putIfMatch412All = true
	if err := UploadDatabase(ctx, contDSN, localDB2, "u2.db"); err == nil {
		t.Fatal("expected UploadDatabase OCC exhaustion")
	}
	fb.putIfMatch412All = false

	fb.putIfMatchOnce412.Store(1)
	if err := UploadDatabase(ctx, contDSN, localDB2, "u2.db"); err != nil {
		t.Fatalf("UploadDatabase retry failed: %v", err)
	}
	fb.putIfMatchOnce412.Store(1)
	if err := CopyDatabase(ctx, contDSN, "seed.db", "c-retry.db"); err != nil {
		t.Fatalf("CopyDatabase retry failed: %v", err)
	}
	fb.putIfMatchOnce412.Store(1)
	if err := DeleteDatabase(ctx, contDSN, "u2.db"); err != nil {
		t.Fatalf("DeleteDatabase retry failed: %v", err)
	}

	// DownloadDatabase error branches: Get block error, body read error, MkdirAll, CreateTemp,
	// containerLocalVFS Open/WriteAt/Truncate/Sync/Close errors, Rename error.
	fb.getBlockErr = errors.New("block get fail")
	if err := DownloadDatabase(ctx, contDSN, "seed.db", filepath.Join(dir, "d-blk.db")); err == nil {
		t.Fatal("expected download block get error")
	}
	fb.getBlockErr = nil
	fb.getBodyErr = errors.New("body fail")
	if err := DownloadDatabase(ctx, contDSN, "seed.db", filepath.Join(dir, "d-err.db")); err == nil {
		t.Fatal("expected download body error")
	}
	fb.getBodyErr = nil
	if err := DownloadDatabase(ctx, contDSN, "seed.db", filepath.Join(blocker, "d.db")); err == nil {
		t.Fatal("expected MkdirAll failure")
	}
	roDir := filepath.Join(dir, "ro-dl")
	if err := os.MkdirAll(roDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(roDir, 0o755)
	if err := DownloadDatabase(ctx, contDSN, "seed.db", filepath.Join(roDir, "d.db")); err == nil {
		t.Fatal("expected CreateTemp failure in read-only dir")
	}

	truncDir := filepath.Join(dir, "trunc-cont")
	truncDSN := "s3://" + truncDir
	containerBackendForDSN = origFactory
	if err := CreateContainer(ctx, truncDSN, ContainerConfig{BlockSize: 65536, NameBytes: 24}); err != nil {
		t.Fatal(err)
	}
	if err := UploadDatabase(ctx, truncDSN, localDB, "seed.db"); err != nil {
		t.Fatal(err)
	}
	truncFS, err := fsbk.New(truncDir)
	if err != nil {
		t.Fatal(err)
	}
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return truncFS, nil }

	dlTarget := filepath.Join(dir, "dl-vfs.db")
	containerLocalVFS = &hookVFS{VFS: origVFS, openErr: errors.New("dl open fail")}
	if err := DownloadDatabase(ctx, truncDSN, "seed.db", dlTarget); err == nil {
		t.Fatal("expected dl Open error")
	}
	for name, wrap := range map[string]func(vfs.File) vfs.File{
		"write":    func(f vfs.File) vfs.File { return &hookFile{File: f, writeErr: errors.New("dl write fail")} },
		"truncate": func(f vfs.File) vfs.File { return &hookFile{File: f, truncateErr: errors.New("dl trunc fail")} },
		"sync":     func(f vfs.File) vfs.File { return &hookFile{File: f, syncErr: errors.New("dl sync fail")} },
		"close":    func(f vfs.File) vfs.File { return &hookFile{File: f, closeErr: errors.New("dl close fail")} },
	} {
		containerLocalVFS = &hookVFS{VFS: origVFS, wrapFile: wrap}
		if err := DownloadDatabase(ctx, truncDSN, "seed.db", dlTarget); err == nil {
			containerLocalVFS = origVFS
			t.Fatalf("expected dl %s error", name)
		}
	}
	containerLocalVFS = origVFS
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return fb, nil }
	existingDir := filepath.Join(dir, "rename-dir")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := DownloadDatabase(ctx, contDSN, "seed.db", existingDir); err == nil {
		t.Fatal("expected os.Rename failure over directory")
	}

	// BatchDeleter path in DestroyContainer (error and >1000 keys multi-batch).
	fbb := &faultBatchBackend{faultBackend: fb}
	containerBackendForDSN = func(context.Context, *DSN) (backend.Backend, error) { return fbb, nil }
	fbb.deleteBatchErr = errors.New("batch fail")
	if err := DestroyContainer(ctx, contDSN); err == nil {
		t.Fatal("expected batch delete error")
	}
	fbb.deleteBatchErr = nil
	fbb.batchCalls.Store(0)
	manyKeys := make([]string, 1005)
	for i := range manyKeys {
		manyKeys[i] = fmt.Sprintf("BLK_%04d.bcv", i)
	}
	fb.listKeys = manyKeys
	if err := DestroyContainer(ctx, contDSN); err != nil {
		t.Fatalf("multi-batch DestroyContainer: %v", err)
	}
	if fbb.batchCalls.Load() != 2 {
		t.Fatalf("expected 2 DeleteBatch calls for 1005 keys, got %d", fbb.batchCalls.Load())
	}
	fb.listKeys = nil
	if err := DestroyContainer(ctx, contDSN); err != nil {
		t.Fatalf("batch DestroyContainer: %v", err)
	}

	// Conn.Poll / Upload / Prefetch / Revert guard errors and stub provider paths.
	localConn, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := localConn.Poll(ctx); err == nil {
		t.Fatal("expected non-CBS Poll error")
	}
	if err := localConn.Upload(ctx); err == nil {
		t.Fatal("expected non-CBS Upload error")
	}
	if err := localConn.Prefetch(ctx); err == nil {
		t.Fatal("expected non-CBS Prefetch error")
	}
	if err := localConn.Revert(ctx); err == nil {
		t.Fatal("expected non-CBS Revert error")
	}
	_ = localConn.Close()

	containerBackendForDSN = origFactory
	cdir2 := filepath.Join(dir, "c2")
	if err := CreateContainer(ctx, "s3://"+cdir2, ContainerConfig{BlockSize: 4096, NameBytes: 24}); err != nil {
		t.Fatal(err)
	}
	rw := openTestCBSConn(t, "s3://"+cdir2+"?db=app.db&mode=rwc&autoupload=0")
	origSnap := rw.cbs.cbsFile.CurrentSnapshot()
	if err := rw.cbs.cbsFile.SwapSnapshot(&cbsvfs.Snapshot{Manifest: origSnap.Manifest, DB: &manifest.DB{Name: "app.db"}, Cache: origSnap.Cache}); err != nil {
		t.Fatal(err)
	}
	if err := rw.Prefetch(ctx); err != nil {
		t.Fatalf("empty Prefetch: %v", err)
	}
	if err := rw.cbs.cbsFile.SwapSnapshot(origSnap); err != nil {
		t.Fatal(err)
	}
	execAll(t, rw, "CREATE TABLE g(id INT PRIMARY KEY)", "BEGIN")
	if err := rw.Poll(ctx); err == nil {
		t.Fatal("expected busy Poll error")
	}
	if err := rw.Upload(ctx); err == nil {
		t.Fatal("expected busy Upload error")
	}
	if err := rw.Revert(ctx); err == nil {
		t.Fatal("expected busy Revert error")
	}
	execAll(t, rw, "COMMIT")
	if err := rw.Upload(ctx); err != nil {
		t.Fatal(err)
	}

	// Stub provider implementing Poll and Prefetch.
	sp := &stubProvider{}
	origProv := rw.cbs.provider
	rw.cbs.provider = sp
	if err := rw.Poll(ctx); err != nil || sp.polled.Load() != 1 {
		t.Fatalf("stub Poll: err=%v count=%d", err, sp.polled.Load())
	}
	if err := rw.Prefetch(ctx); err != nil || sp.prefetched.Load() != 1 {
		t.Fatalf("stub Prefetch: err=%v count=%d", err, sp.prefetched.Load())
	}
	rw.cbs.provider = origProv

	ro := openTestCBSConn(t, "s3://"+cdir2+"?db=app.db&mode=ro")
	ro.cbs.cache = cache.New(&faultBackend{inner: origBkOrNew(t, cdir2), getErr: errors.New("prefetch boom")}, cache.Config{MaxSlots: 4, SoftLimit: true})
	if err := ro.Prefetch(ctx); err == nil {
		t.Fatal("expected Prefetch fetch error")
	}
	if err := ro.Upload(ctx); err == nil {
		t.Fatal("expected readonly Upload error")
	}
	_ = ro.Close()
	if err := ro.Poll(ctx); err == nil {
		t.Fatal("expected closed Poll error")
	}
	if err := ro.Upload(ctx); err == nil {
		t.Fatal("expected closed Upload error")
	}
	if err := ro.Prefetch(ctx); err == nil {
		t.Fatal("expected closed Prefetch error")
	}
	if err := ro.Revert(ctx); err == nil {
		t.Fatal("expected closed Revert error")
	}

	// Revert wal.Reset error on closed WAL.
	_ = rw.wal.Close()
	if err := rw.Revert(ctx); err == nil {
		t.Fatal("expected Revert wal.Reset error")
	}
	_ = rw.Close()
	if err := rw.Poll(ctx); err == nil {
		t.Fatal("expected closed Poll error")
	}
}

type walLateFailFile struct {
	vfs.File
	calls *atomic.Int32
}

func (f *walLateFailFile) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	f.calls.Add(1)
	return f.File.ReadAt(ctx, p, off)
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func origBkOrNew(t *testing.T, dir string) backend.Backend {
	t.Helper()
	b, err := fsbk.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

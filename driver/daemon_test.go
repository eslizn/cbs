package driver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/engine/format"
	daemonclient "github.com/eslizn/cbs/internal/daemon/client"
	"github.com/eslizn/cbs/internal/daemon/protocol"
	"github.com/eslizn/cbs/internal/daemon/server"
	"github.com/eslizn/cbs/internal/daemon/service"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
)

func TestOpenConnThroughDaemonProvider(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	remoteDir := t.TempDir()
	remote, err := fsbk.New(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	id := manifest.BlockID(strings.Repeat("a", 16))
	page := daemonTestPage()
	if _, err := remote.Put(ctx, id.Filename(), strings.NewReader(string(page)), backend.PutOptions{ContentLength: int64(len(page))}); err != nil {
		t.Fatal(err)
	}
	man := &manifest.Manifest{Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 1, DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "app.db", BlocksOrig: []manifest.BlockID{id}}}}
	encoded, err := man.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Put(ctx, manifest.ManifestFile, strings.NewReader(string(encoded)), backend.PutOptions{ContentLength: int64(len(encoded))}); err != nil {
		t.Fatal(err)
	}

	cacheDir := t.TempDir()
	svc, err := service.New(ctx, cacheDir, 4096, 4096, daemonTestDB, func(context.Context, string, string, string, string) (backend.Backend, error) {
		return remote, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Shutdown()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "portnumber.bcv"), []byte(listener.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	serverDone := make(chan error, 1)
	go func() { serverDone <- (&server.Server{Listener: listener, Handler: svc}).Serve(ctx) }()

	dsn, err := ParseDSN("s3:///" + strings.TrimLeft(filepath.ToSlash(remoteDir), "/") + "?db=app.db&mode=ro&daemon=" + filepath.ToSlash(cacheDir) + "&alias=c")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := openConn(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	remoteSource, ok := conn.management.(*daemonManagementSource)
	if !ok {
		t.Fatal("daemon connection lost remote management source")
	}
	for _, table := range []string{"bcv_container", "bcv_database", "bcv_block", "bcv_http_log", "bcv_stat"} {
		if _, rows, err := remoteSource.ManagementRows(ctx, table); err != nil || rows == nil {
			t.Fatalf("direct remote %s rows=%v err=%v", table, rows, err)
		}
	}
	rows, err := conn.QueryContext(ctx, "PRAGMA page_size", nil)
	if err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	values := make([]driver.Value, 1)
	if err := rows.Next(values); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if got, ok := values[0].(int64); !ok || got != 4096 {
		t.Fatalf("page_size = %#v", values[0])
	}
	_ = rows.Close()
	blockSizeRows, err := conn.QueryContext(ctx, "PRAGMA bcv_blocksize", nil)
	if err != nil {
		t.Fatal(err)
	}
	blockSizeValue := make([]driver.Value, 1)
	if err := blockSizeRows.Next(blockSizeValue); err != nil || blockSizeValue[0] != int64(4096) {
		t.Fatalf("bcv_blocksize = %#v, err=%v", blockSizeValue, err)
	}
	_ = blockSizeRows.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA bcv_client='driver-test'", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "CREATE TABLE should_fail(x)", nil); err == nil {
		t.Fatal("daemon connection accepted a write")
	}
	management, err := conn.QueryContext(ctx, "SELECT container, database, blockno FROM bcv_block", nil)
	if err != nil {
		t.Fatal(err)
	}
	managementValues := make([]driver.Value, 3)
	if err := management.Next(managementValues); err != nil {
		t.Fatal(err)
	}
	if managementValues[0] != "c" || managementValues[1] != "app.db" || managementValues[2] != int64(0) {
		t.Fatalf("bcv_block = %#v", managementValues)
	}
	_ = management.Close()
	logs, err := conn.QueryContext(ctx, "SELECT method, start_time, httpcode FROM bcv_http_log", nil)
	if err != nil {
		t.Fatal(err)
	}
	logValues := make([]driver.Value, 3)
	if err := logs.Next(logValues); err != nil {
		t.Fatal(err)
	}
	if logValues[0] != "GET" || logValues[2] != int64(200) {
		t.Fatalf("bcv_http_log = %#v", logValues)
	}
	_ = logs.Close()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-serverDone
}

func TestDaemonlessBcvKVVirtualTable(t *testing.T) {
	dir := t.TempDir()
	conn, err := openCBSFs(context.Background(), &DSN{Path: dir, DB: "app.db", Mode: "rwc"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "INSERT INTO bcv_kv(name, value) VALUES('lock', 'owner')", nil); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.QueryContext(context.Background(), "SELECT name, value FROM bcv_kv", nil)
	if err != nil {
		t.Fatal(err)
	}
	values := make([]driver.Value, 2)
	if err := rows.Next(values); err != nil {
		t.Fatal(err)
	}
	if values[0] != "lock" || values[1] != "owner" {
		t.Fatalf("bcv_kv = %#v", values)
	}
	_ = rows.Close()
	metaRows, err := conn.QueryContext(context.Background(), "SELECT name, value FROM bcv_kv_meta", nil)
	if err != nil {
		t.Fatal(err)
	}
	metaValues := make([]driver.Value, 2)
	if err := metaRows.Next(metaValues); err != nil || metaValues[0] != "date" {
		t.Fatalf("bcv_kv_meta = %#v, err=%v", metaValues, err)
	}
	if value, ok := metaValues[1].(string); !ok || value == "" {
		t.Fatalf("bcv_kv_meta date = %#v", metaValues[1])
	}
	_ = metaRows.Close()
	for _, table := range []string{"bcv_container", "bcv_database", "bcv_block", "bcv_stat", "bcv_http_log"} {
		managementRows, err := conn.QueryContext(context.Background(), "SELECT * FROM "+table, nil)
		if err != nil {
			t.Fatalf("local %s: %v", table, err)
		}
		if err := managementRows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	localSource, ok := conn.management.(*localManagementSource)
	if !ok {
		t.Fatal("daemonless connection lost local management source")
	}
	for _, table := range []string{"bcv_container", "bcv_database", "bcv_block", "bcv_stat", "bcv_http_log"} {
		if _, rows, err := localSource.ManagementRows(context.Background(), table); err != nil || rows == nil {
			t.Fatalf("direct local %s rows=%v err=%v", table, rows, err)
		}
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "INSERT INTO bcv_kv(name, value) VALUES('rolled', 'back')", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK", nil); err != nil {
		t.Fatal(err)
	}
	rows, err = conn.QueryContext(context.Background(), "SELECT value FROM bcv_kv WHERE name='rolled'", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rows.Next(make([]driver.Value, 1)); err == nil {
		t.Fatal("rolled-back bcv_kv row remained visible")
	}
	_ = rows.Close()
}

func TestDaemonS3CredentialEnvelopeAndMode(t *testing.T) {
	dsn, err := ParseDSN("s3://ACCESS:SECRET@example.com/bucket?db=app.db&mode=ro&daemon=/tmp/cbs-daemon&secure=1")
	if err != nil {
		t.Fatal(err)
	}
	if dsn.DaemonDir != "/tmp/cbs-daemon" || !dsn.DaemonSecure {
		t.Fatalf("daemon DSN = %#v", dsn)
	}
	account, auth, err := daemonS3Attach(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(account, "SECRET") || !strings.Contains(auth, "SECRET") {
		t.Fatalf("S3 credential separation failed: account=%q auth=%q", account, auth)
	}
	if _, err := ParseDSN("s3:///tmp/container?db=app.db&mode=rw&daemon=/tmp/cbs-daemon"); err == nil {
		t.Fatal("daemon DSN accepted writable mode")
	}
}

func TestDaemonBoundaryErrorPaths(t *testing.T) {
	ctx := context.Background()
	for _, dsn := range []*DSN{
		{Mode: "ro"},
		{Bucket: "bucket", Mode: "ro"},
		{Bucket: "bucket", DB: "app.db", Mode: "invalid"},
		{Bucket: "bucket", DB: "app.db", Mode: "ro", DaemonDir: t.TempDir()},
	} {
		if _, err := openCBSS3(ctx, dsn); err == nil {
			t.Fatalf("openCBSS3(%#v) unexpectedly succeeded", dsn)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := openCBSS3(cancelled, &DSN{Region: "us-east-1", Bucket: "bucket", DB: "app.db", Mode: "ro"}); err == nil {
		t.Fatal("valid S3 open with cancelled context unexpectedly succeeded")
	}
	for _, dsn := range []*DSN{
		{Mode: "rw", DB: "app.db", DaemonDir: t.TempDir()},
		{Mode: "ro", DaemonDir: t.TempDir()},
	} {
		if _, err := openCBSViaDaemon(ctx, dsn, "fs", "", "container", ""); err == nil {
			t.Fatalf("openCBSViaDaemon(%#v) unexpectedly succeeded", dsn)
		}
	}
	if _, err := openCBSViaDaemon(ctx, &DSN{Mode: "ro", DB: "app.db", DaemonDir: t.TempDir()}, "fs", "", "container", ""); err == nil {
		t.Fatal("openCBSViaDaemon without port file unexpectedly succeeded")
	}
	if _, err := decodeDaemonHeader(nil); err == nil {
		t.Fatal("decodeDaemonHeader accepted empty input")
	}
	containerDir := t.TempDir()
	containerBackend, err := fsbk.New(containerDir)
	if err != nil {
		t.Fatal(err)
	}
	walPath := filepath.Join(t.TempDir(), "wal-not-a-directory")
	if err := os.WriteFile(walPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openCBSContainer(ctx, &DSN{Path: containerDir, DB: "app.db", Mode: "rwc"}, containerBackend, t.TempDir(), walPath); err == nil {
		t.Fatal("openCBSContainer accepted a file as wal directory")
	}
	if !isDriveLetter('C') || !isDriveLetter('z') || isDriveLetter('!') {
		t.Fatal("isDriveLetter boundary mismatch")
	}

	reader := daemonVtabReader{}
	if _, err := reader.take(-1); err == nil {
		t.Fatal("negative VTAB read was accepted")
	}
	if _, err := reader.u32(); err == nil {
		t.Fatal("truncated u32 was accepted")
	}
	if _, err := reader.u64(); err == nil {
		t.Fatal("truncated u64 was accepted")
	}
	reader.data = []byte{0, 0, 0, 1}
	if _, err := reader.string(); err == nil {
		t.Fatal("truncated string was accepted")
	}
	reader.off = 0
	if _, err := reader.blob(); err == nil {
		t.Fatal("truncated blob was accepted")
	}
}

func TestOpenCBSContainerClosesTrackerOnWALDirectoryFailure(t *testing.T) {
	ctx := context.Background()
	containerDir := t.TempDir()
	containerBackend, err := fsbk.New(containerDir)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	walPath := filepath.Join(t.TempDir(), "wal-not-a-directory")
	if err := os.WriteFile(walPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openCBSContainer(ctx, &DSN{Path: containerDir, DB: "app.db", Mode: "rwc"}, containerBackend, stateDir, walPath); err == nil {
		t.Fatal("openCBSContainer accepted a file as wal directory")
	}
	if err := os.RemoveAll(stateDir); err != nil {
		t.Fatalf("state directory remains open after WAL setup failure: %v", err)
	}
}

func TestDaemonManagementRowDecoders(t *testing.T) {
	for _, name := range []string{"bcv_container", "bcv_database", "bcv_block", "bcv_http_log", "bcv_stat"} {
		var b testVtabBuilder
		switch name {
		case "bcv_container":
			for i := 0; i < 4; i++ {
				b.str("text")
			}
			b.u32(0)
		case "bcv_database":
			b.str("container")
			b.str("database")
			for i := 0; i < 4; i++ {
				b.u32(0)
			}
			b.str("")
			for i := 0; i < 3; i++ {
				b.u32(0)
			}
		case "bcv_block":
			b.str("container")
			b.str("database")
			b.u32(0)
			b.blob([]byte{1})
			b.u32(1)
			b.u32(0)
		case "bcv_http_log":
			b.u64(1)
			b.u64(0)
			b.u64(0)
			for i := 0; i < 4; i++ {
				b.str("text")
			}
			b.u32(200)
		case "bcv_stat":
			b.str("ncache")
			b.u64(1)
		}
		reader := daemonVtabReader{data: b.data}
		values, err := decodeManagementRow(&reader, name)
		if err != nil || len(values) == 0 || !reader.done() {
			t.Fatalf("decode %s = %#v, %v, remaining=%d", name, values, err, len(reader.data)-reader.off)
		}
	}
	badHTTP := daemonVtabReader{data: make([]byte, 8)}
	if _, err := decodeManagementRow(&badHTTP, "bcv_http_log"); err == nil {
		t.Fatal("truncated HTTP log row was accepted")
	}
}

func TestDaemonManagementAndBlockErrorPaths(t *testing.T) {
	var local *localManagementSource
	if _, _, err := local.ManagementRows(context.Background(), "bcv_stat"); err == nil {
		t.Fatal("nil local management source succeeded")
	}
	var remote *daemonManagementSource
	if _, _, err := remote.ManagementRows(context.Background(), "bcv_stat"); err == nil {
		t.Fatal("nil daemon management source succeeded")
	}
	if managementSchema("unknown") != nil {
		t.Fatal("unknown management schema was accepted")
	}
	installManagementTables(analyzer.NewCatalog(), nil)
	installKVTable(nil, nil)

	left, right := net.Pipe()
	defer right.Close()
	c, err := daemonclient.New(left)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	serverDone := make(chan error, 1)
	go func() {
		request, readErr := protocol.ReadMessage(right)
		if readErr == nil && request.Type == protocol.VTab {
			readErr = protocol.WriteMessage(right, protocol.Message{Type: protocol.VTabReply, Body: protocol.VTabReplyBody{Data: []byte{0, 0, 0, 4, 'x'}, Version: 2}})
		}
		serverDone <- readErr
	}()
	if _, err := daemonBlockIDs(context.Background(), c, "c", "db"); err == nil {
		t.Fatal("malformed bcv_block payload was accepted")
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
}

func TestCoverageJoinExistsOnCondition(t *testing.T) {
	db := sql.OpenDB(&Connector{dsn: &DSN{Path: ":memory:", Mode: "rw", Memory: true}})
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE a(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE b(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := db.QueryRow("SELECT COUNT(*) FROM a JOIN b ON EXISTS (SELECT 1 FROM a inner_a WHERE inner_a.id = a.id)").Scan(&count); err != nil {
		t.Fatal(err)
	}
}

func TestCoverageJoinExistsNilRight(t *testing.T) {
	if err := walkJoinOnExists(&ast.JoinExpr{Left: &ast.TableRef{}}, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
}

type testVtabBuilder struct{ data []byte }

func (b *testVtabBuilder) u32(v uint32) {
	var raw [4]byte
	binary.BigEndian.PutUint32(raw[:], v)
	b.data = append(b.data, raw[:]...)
}
func (b *testVtabBuilder) u64(v uint64) {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], v)
	b.data = append(b.data, raw[:]...)
}
func (b *testVtabBuilder) str(v string)  { b.blob(append([]byte(v), 0)) }
func (b *testVtabBuilder) blob(v []byte) { b.u32(uint32(len(v))); b.data = append(b.data, v...) }

func daemonTestDB(ctx context.Context, path string) (*sql.DB, error) {
	mode := "rwc"
	switch {
	case strings.HasSuffix(path, "?mode=rwc"):
		path = strings.TrimSuffix(path, "?mode=rwc")
	case strings.HasSuffix(path, "?mode=ro"):
		mode = "ro"
		path = strings.TrimSuffix(path, "?mode=ro")
	case strings.HasSuffix(path, "?mode=rw"):
		mode = "rw"
		path = strings.TrimSuffix(path, "?mode=rw")
	}
	db := sql.OpenDB(&Connector{dsn: &DSN{Path: path, Mode: mode}})
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func daemonTestPage() []byte {
	page := make([]byte, 4096)
	hdr := &format.DBHeader{PageSize: 4096, WriteVersion: format.FileFormatWAL, ReadVersion: format.FileFormatWAL, SchemaFormat: 4, TextEncoding: format.UTF8}
	if err := hdr.Encode(page[:format.HeaderSize]); err != nil {
		panic(fmt.Sprintf("encode daemon test header: %v", err))
	}
	page[format.HeaderSize] = byte(format.LeafTable)
	binary.BigEndian.PutUint16(page[format.HeaderSize+5:format.HeaderSize+7], 4096)
	return page
}

package driver

import (
	"fmt"
	"os"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/manifest"
	cbsvfs "github.com/eslizn/cbs/vfs/cbs"
)

func TestManagement_BCVTablesAndHTTPLog(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	c1 := openTestCBSConn(t, "s3://"+dir+"?db=app.db&mode=rwc&cache_slots=8&autoupload=0")
	defer c1.Close()

	execAll(t, c1,
		"PRAGMA bcv_client = 'app-1'",
		"CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)",
		"INSERT INTO t VALUES(1, 'hello')",
	)

	// While autoupload=0, local WAL has frames (walfile=1) and DB has 0 uploaded blocks yet.
	dbRows := connQueryAll(t, c1, "SELECT database, nblock, walfile, nclient, ntrans FROM bcv_database WHERE database='app.db'")
	if len(dbRows) != 1 || dbRows[0][0] != "app.db" || dbRows[0][2] != int64(1) || dbRows[0][3] != int64(1) || dbRows[0][4] != int64(0) {
		t.Fatalf("bcv_database (pre-upload) = %#v", dbRows)
	}

	// Open explicit transaction -> ntrans must be 1.
	execAll(t, c1, "BEGIN")
	txRows := connQueryAll(t, c1, "SELECT ntrans FROM bcv_database WHERE database='app.db'")
	if len(txRows) != 1 || txRows[0][0] != int64(1) {
		t.Fatalf("bcv_database ntrans during BEGIN = %#v, want 1", txRows)
	}
	execAll(t, c1, "COMMIT")

	// Upload -> now bcv_block has block 0 with non-NULL blockid, and bcv_http_log has PUT tagged 'app-1'.
	execAll(t, c1, "PRAGMA bcv_upload")
	blkRows := connQueryAll(t, c1, "SELECT database, blockno, blockid, cache, dirty FROM bcv_block WHERE database='app.db'")
	if len(blkRows) == 0 || blkRows[0][1] != int64(0) || blkRows[0][2] == nil || blkRows[0][4] != int64(0) {
		t.Fatalf("bcv_block after upload = %#v", blkRows)
	}

	// Force a second write so old block moves to DelBlocks, verifying bcv_container.ncleanup.
	execAll(t, c1, "INSERT INTO t VALUES(2, 'world')", "PRAGMA bcv_upload")
	contRows := connQueryAll(t, c1, "SELECT name, storage, ncleanup FROM bcv_container")
	if len(contRows) != 1 || contRows[0][0] != "main" || contRows[0][1] != "fs" {
		t.Fatalf("bcv_container = %#v", contRows)
	}
	snap := c1.cbs.cbsFile.CurrentSnapshot()
	if contRows[0][2] != int64(len(snap.Manifest.DelBlocks)) {
		t.Fatalf("bcv_container ncleanup = %v, want %d", contRows[0][2], len(snap.Manifest.DelBlocks))
	}

	// Verify second DB created in same container shows up in bcv_database.
	c2 := openTestCBSConn(t, "s3://"+dir+"?db=other.db&mode=rwc")
	execAll(t, c2, "CREATE TABLE k(x INT)", "INSERT INTO k VALUES(1)")
	_ = c2.Close()

	execAll(t, c1, "PRAGMA bcv_poll")
	allDBs := connQueryAll(t, c1, "SELECT database FROM bcv_database")
	if len(allDBs) < 2 {
		t.Fatalf("expected >= 2 databases in bcv_database, got %#v", allDBs)
	}

	// Poll again with no changes -> should record HTTP 304 in bcv_http_log.
	execAll(t, c1, "PRAGMA bcv_poll")
	logRows := connQueryAll(t, c1, "SELECT method, client, uri, httpcode FROM bcv_http_log")
	var sawPutClient, saw304 bool
	for _, r := range logRows {
		if r[0] == "PUT" && r[1] == "app-1" {
			sawPutClient = true
		}
		if r[0] == "GET" && r[2] == manifest.ManifestFile && r[3] == int64(304) {
			saw304 = true
		}
	}
	if !sawPutClient {
		t.Fatalf("bcv_http_log missing PUT with client='app-1': %#v", logRows)
	}
	if !saw304 {
		t.Fatalf("bcv_http_log missing GET manifest.bcv 304: %#v", logRows)
	}

	// bcv_stat reports cachesize = MaxSlots (8) and real encoded manifest size.
	statRows := connQueryAll(t, c1, "SELECT name, value FROM bcv_stat")
	stats := map[string]int64{}
	for _, r := range statRows {
		stats[fmt.Sprint(r[0])] = r[1].(int64)
	}
	if stats["cachesize"] != 8 {
		t.Fatalf("bcv_stat cachesize = %d, want 8", stats["cachesize"])
	}
	enc, err := c1.cbs.cbsFile.CurrentSnapshot().Manifest.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if stats["memory_manifest"] != int64(len(enc)) {
		t.Fatalf("bcv_stat memory_manifest = %d, want %d", stats["memory_manifest"], len(enc))
	}
	if stats["memory_highwater"] < stats["memory_used"] {
		t.Fatalf("bcv_stat memory_highwater (%d) < memory_used (%d)", stats["memory_highwater"], stats["memory_used"])
	}

	// Confirm observingBackend does NOT falsely expose BatchDeleter on FS backends.
	if _, ok := c1.cbs.backend.(backend.BatchDeleter); ok {
		t.Fatal("observingBackend falsely exposed BatchDeleter on FS backend")
	}

	// Cover deleted DB rows and dirty appended blocks beyond manifest BlocksOrig.
	snap2 := c1.cbs.cbsFile.CurrentSnapshot()
	mCopy := *snap2.Manifest
	mCopy.DBs = append(append([]manifest.DB(nil), snap2.Manifest.DBs...), manifest.DB{DbID: 99, Name: "gone.db", Deleted: true, BlocksOrig: []manifest.BlockID{make(manifest.BlockID, mCopy.NameBytes)}})
	if err := c1.cbs.cbsFile.SwapSnapshot(&cbsvfs.Snapshot{Manifest: &mCopy, DB: snap2.DB, Cache: snap2.Cache}); err != nil {
		t.Fatal(err)
	}
	// Write past current file size to create a dirty block beyond len(BlocksOrig).
	sz, err := c1.cbs.cbsFile.FileSize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c1.cbs.cbsFile.WriteAt(t.Context(), []byte("tail"), sz+int64(mCopy.BlockSize)); err != nil {
		t.Fatal(err)
	}
	goneRows := connQueryAll(t, c1, "SELECT nblock, state FROM bcv_database WHERE database='gone.db'")
	if len(goneRows) != 1 || goneRows[0][0] != int64(0) || goneRows[0][1] != "deleted" {
		t.Fatalf("deleted bcv_database row = %#v", goneRows)
	}
	appendedBlks := connQueryAll(t, c1, "SELECT blockid, cache, dirty FROM bcv_block WHERE database='app.db' AND blockid IS NULL")
	if len(appendedBlks) == 0 || appendedBlks[len(appendedBlks)-1][1] != int64(1) || appendedBlks[len(appendedBlks)-1][2] != int64(1) {
		t.Fatalf("expected dirty appended block with NULL blockid, got %#v", appendedBlks)
	}
}

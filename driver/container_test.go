package driver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/cleanup"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/engine/format"
)

func TestContainer_LifecycleAndSharedBlockGC(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	contDir := filepath.Join(dir, "container")
	contDSN := "s3://" + contDir

	// NameBytes < 16 must be rejected for newly created containers.
	if err := CreateContainer(ctx, contDSN, ContainerConfig{BlockSize: 65536, NameBytes: 12}); err == nil {
		t.Fatal("expected NameBytes=12 to be rejected for CreateContainer")
	}
	// Non-power-of-two block size must be rejected.
	if err := CreateContainer(ctx, contDSN, ContainerConfig{BlockSize: 12345, NameBytes: 24}); err == nil {
		t.Fatal("expected non-power-of-two BlockSize to be rejected")
	}
	// Valid standard NameBytes=24, BlockSize=65536.
	if err := CreateContainer(ctx, contDSN, ContainerConfig{BlockSize: 65536, NameBytes: 24}); err != nil {
		t.Fatal(err)
	}

	// Build a local SQLite DB (leaving committed rows in local WAL too).
	localSrc := filepath.Join(dir, "local.db")
	lc, err := OpenLocalFile(ctx, localSrc, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, lc,
		"CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT)",
		"INSERT INTO notes VALUES(1, 'from-local'), (2, 'wal-resident')",
	)
	// Intentionally leave WAL open/uncheckpointed when reading to verify WAL overlay.
	if err := UploadDatabase(ctx, contDSN, localSrc, "app.db"); err != nil {
		_ = lc.Close()
		t.Fatal(err)
	}
	_ = lc.Close()

	// Duplicate upload must fail.
	if err := UploadDatabase(ctx, contDSN, localSrc, "app.db"); err == nil {
		t.Fatal("expected duplicate UploadDatabase to fail")
	}

	dbs, err := ListDatabases(ctx, contDSN)
	if err != nil || len(dbs) != 1 || dbs[0].Name != "app.db" || dbs[0].Blocks == 0 {
		t.Fatalf("ListDatabases = %#v, err=%v", dbs, err)
	}

	// Zero-block-copy instant clone.
	if err := CopyDatabase(ctx, contDSN, "app.db", "app-copy.db"); err != nil {
		t.Fatal(err)
	}
	dbs, err = ListDatabases(ctx, contDSN)
	if err != nil || len(dbs) != 2 {
		t.Fatalf("ListDatabases after copy = %#v, err=%v", dbs, err)
	}

	// Delete source DB; shared blocks MUST NOT be queued into DelBlocks.
	if err := DeleteDatabase(ctx, contDSN, "app.db"); err != nil {
		t.Fatal(err)
	}
	bk, err := fsbk.New(contDir)
	if err != nil {
		t.Fatal(err)
	}
	man, _, err := upload.FetchManifest(ctx, bk)
	if err != nil {
		t.Fatal(err)
	}
	if len(man.DelBlocks) != 0 {
		t.Fatalf("expected 0 DelBlocks after deleting DB with live copy, got %d", len(man.DelBlocks))
	}
	if _, err := Cleanup(ctx, contDSN, cleanup.Options{GracePeriod: 0}); err != nil {
		t.Fatal(err)
	}

	// Download the surviving copy and confirm both rows and rollback header bytes (1, 1).
	dlPath := filepath.Join(dir, "downloaded.db")
	if err := DownloadDatabase(ctx, contDSN, "app-copy.db", dlPath); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(dlPath)
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := format.DecodeDBHeader(raw[:format.HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	if hdr.WriteVersion != 1 || hdr.ReadVersion != 1 {
		t.Fatalf("downloaded header versions = (%d, %d), want (1, 1)", hdr.WriteVersion, hdr.ReadVersion)
	}
	dlConn, err := OpenLocalFile(ctx, dlPath, "ro")
	if err != nil {
		t.Fatal(err)
	}
	if got := connQueryAll(t, dlConn, "SELECT id, body FROM notes ORDER BY id"); len(got) != 2 || got[0][1] != "from-local" || got[1][1] != "wal-resident" {
		_ = dlConn.Close()
		t.Fatalf("downloaded rows = %#v", got)
	}
	_ = dlConn.Close()

	// Deleting the last DB moves its blocks into DelBlocks.
	if err := DeleteDatabase(ctx, contDSN, "app-copy.db"); err != nil {
		t.Fatal(err)
	}
	man, _, err = upload.FetchManifest(ctx, bk)
	if err != nil {
		t.Fatal(err)
	}
	if len(man.DelBlocks) == 0 {
		t.Fatal("expected DelBlocks > 0 after deleting last DB")
	}

	// DestroyContainer clears all objects including manifest.bcv.
	if err := DestroyContainer(ctx, contDSN); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(contDir, manifest.ManifestFile)); !os.IsNotExist(err) {
		t.Fatalf("expected manifest.bcv deleted after DestroyContainer, err=%v", err)
	}
}

func TestContainer_ConnPollUploadPrefetchRevert(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	contDir := filepath.Join(dir, "conn-cont")
	if err := CreateContainer(ctx, "s3://"+contDir, ContainerConfig{BlockSize: 65536, NameBytes: 16}); err != nil {
		t.Fatal(err)
	}

	w1 := openTestCBSConn(t, "s3://"+contDir+"?db=main.db&mode=rwc&autoupload=0")
	defer w1.Close()
	execAll(t, w1, "CREATE TABLE kv(k INT PRIMARY KEY, v TEXT)", "INSERT INTO kv VALUES(1, 'v1')")

	// Revert before upload discards local changes.
	if err := w1.Revert(ctx); err != nil {
		t.Fatal(err)
	}
	if got := connQueryAll(t, w1, "SELECT name FROM sqlite_schema WHERE type='table' AND name='kv'"); len(got) != 0 {
		t.Fatalf("expected table kv discarded by Revert, got %#v", got)
	}

	// Write and explicitly Upload.
	execAll(t, w1, "CREATE TABLE kv(k INT PRIMARY KEY, v TEXT)", "INSERT INTO kv VALUES(1, 'uploaded')")
	if err := w1.Upload(ctx); err != nil {
		t.Fatal(err)
	}

	// Open a fresh reader, Prefetch, and check bcv_database.ncache == nblock and bcv_http_log.client == 'prefetch'.
	r1 := openTestCBSConn(t, "s3://"+contDir+"?db=main.db&mode=ro&cache_slots=8")
	defer r1.Close()
	if err := r1.Prefetch(ctx); err != nil {
		t.Fatal(err)
	}
	dbRows := connQueryAll(t, r1, "SELECT nblock, ncache FROM bcv_database WHERE database='main.db'")
	if len(dbRows) != 1 || dbRows[0][0] != dbRows[0][1] || dbRows[0][0].(int64) == 0 {
		t.Fatalf("expected ncache == nblock > 0 after Prefetch, got %#v", dbRows)
	}
	logs := connQueryAll(t, r1, "SELECT client FROM bcv_http_log WHERE client = 'prefetch'")
	if len(logs) == 0 {
		t.Fatal("expected bcv_http_log entry tagged 'prefetch'")
	}

	// Write another row from w1 and Poll from r1.
	execAll(t, w1, "INSERT INTO kv VALUES(2, 'second')")
	if err := w1.Upload(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r1.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got := connQueryAll(t, r1, "SELECT count(*) FROM kv"); len(got) != 1 || got[0][0] != int64(2) {
		t.Fatalf("after Poll count(*) = %#v, want 2", got)
	}
}

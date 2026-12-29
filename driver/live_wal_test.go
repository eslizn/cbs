package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// TestLiveWAL_ReadOnlyReaderSeesWriterCommits verifies that a read-only
// connection opened before another connection writes sees the committed
// rows through live WAL refresh (no schema changes involved).
func TestLiveWAL_ReadOnlyReaderSeesWriterCommits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	ctx := context.Background()

	writer, err := sql.Open("sqlite", path+"?mode=rwc")
	require.NoError(t, err)
	defer writer.Close()
	require.NoError(t, exec0(writer, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(writer, ctx, "INSERT INTO t VALUES(1)"))

	// The reader opens BEFORE further writes; its WAL view must refresh.
	reader, err := sql.Open("sqlite", path+"?mode=ro")
	require.NoError(t, err)
	defer reader.Close()
	var n int64
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n))
	require.Equal(t, int64(1), n)

	require.NoError(t, exec0(writer, ctx, "INSERT INTO t VALUES(2)"))
	require.NoError(t, exec0(writer, ctx, "INSERT INTO t VALUES(3)"))
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n))
	require.Equal(t, int64(3), n)
	require.Equal(t, []int64{1, 2, 3}, mutationInts(t, reader, "SELECT v FROM t ORDER BY v"))

	// A reader opened after the writes sees everything too.
	late, err := sql.Open("sqlite", path+"?mode=ro")
	require.NoError(t, err)
	defer late.Close()
	require.NoError(t, late.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n))
	require.Equal(t, int64(3), n)

	// The read-only connection must stay read-only.
	require.Error(t, exec0(reader, ctx, "INSERT INTO t VALUES(4)"))
}

// TestLiveWAL_ReaderSeesCommittedDataAcrossReopen verifies the reader
// observes data committed across a writer reconnect (WAL survives).
func TestLiveWAL_ReaderSeesCommittedDataAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live2.db")
	ctx := context.Background()

	writer, err := sql.Open("sqlite", path+"?mode=rwc")
	require.NoError(t, err)
	require.NoError(t, exec0(writer, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(writer, ctx, "INSERT INTO t VALUES(42)"))
	require.NoError(t, writer.Close())

	reader, err := sql.Open("sqlite", path+"?mode=ro")
	require.NoError(t, err)
	defer reader.Close()
	var n int64
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT v FROM t").Scan(&n))
	require.Equal(t, int64(42), n)

	// New writer process-equivalent (fresh connection) appends; the reader
	// with its already-open WAL view refreshes.
	writer2, err := sql.Open("sqlite", path+"?mode=rw")
	require.NoError(t, err)
	defer writer2.Close()
	require.NoError(t, exec0(writer2, ctx, "INSERT INTO t VALUES(43)"))
	require.NoError(t, reader.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n))
	require.Equal(t, int64(2), n)
}

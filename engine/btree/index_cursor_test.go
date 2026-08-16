package btree_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

func runSqlite3(t *testing.T, path, script string) {
	t.Helper()
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skipf("sqlite3 CLI not on PATH: %v", err)
	}
	cmd := exec.Command(cli, path)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "sqlite3 stderr: %s", string(out))
}

// openIndex opens path, locates the named index in sqlite_schema, and
// returns a fresh IndexCursor + the surrounding pager (the caller closes
// neither -- t.Cleanup does).
func openIndex(t *testing.T, path, indexName string) (*btree.IndexCursor, pager.Pager) {
	t.Helper()
	v := osvfs.New("")
	ctx := context.Background()
	f, err := v.Open(ctx, path, 1 /* OpenReadOnly */)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	hdrBuf := make([]byte, format.HeaderSize)
	_, err = f.ReadAt(ctx, hdrBuf, 0)
	require.NoError(t, err)
	hdr, err := format.DecodeDBHeader(hdrBuf)
	require.NoError(t, err)

	pgr, err := pager.New(f, hdr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pgr.Close(ctx) })

	fetch := func(pgno uint32) ([]byte, error) {
		return pgr.ReadPage(ctx, pager.PageNo(pgno))
	}
	encoding := hdr.TextEncoding
	if encoding == 0 {
		encoding = format.UTF8
	}
	entries, err := format.LoadSchema(fetch, encoding, hdr.PageSize, uint32(hdr.ReservedPerPage))
	require.NoError(t, err)
	for _, e := range entries {
		if e.Type == "index" && e.Name == indexName {
			cur := btree.NewIndexCursor(pgr, pager.PageNo(e.RootPage))
			return cur, pgr
		}
	}
	t.Fatalf("index %q not found", indexName)
	return nil, nil
}

func TestIndexCursor_FullScan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runSqlite3(t, path, `
CREATE TABLE t(a INTEGER, b TEXT);
INSERT INTO t VALUES (1, 'one'), (5, 'five'), (3, 'three'), (2, 'two'), (4, 'four');
CREATE INDEX idx_a ON t(a);
`)
	cur, _ := openIndex(t, path, "idx_a")
	defer cur.Close()

	require.NoError(t, cur.First(context.Background()))
	var keys []int64
	for cur.Valid() {
		require.NotEmpty(t, cur.Key().Values)
		first := cur.Key().Values[0]
		require.Equal(t, format.ValueInt, first.Kind)
		keys = append(keys, first.Int)
		require.NoError(t, cur.Next(context.Background()))
	}
	require.Equal(t, []int64{1, 2, 3, 4, 5}, keys, "index emits keys in ascending order")
}

func TestIndexCursor_RowIDLink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runSqlite3(t, path, `
CREATE TABLE t(a INTEGER, b TEXT);
INSERT INTO t VALUES (10, 'ten'), (20, 'twenty'), (30, 'thirty');
CREATE INDEX idx_a ON t(a);
`)
	cur, _ := openIndex(t, path, "idx_a")
	defer cur.Close()

	// Each (a, rowid) entry's rowid must point at the corresponding row.
	require.NoError(t, cur.First(context.Background()))
	var pairs [][2]int64
	for cur.Valid() {
		first := cur.Key().Values[0]
		pairs = append(pairs, [2]int64{first.Int, cur.RowID()})
		require.NoError(t, cur.Next(context.Background()))
	}
	require.Equal(t, [][2]int64{{10, 1}, {20, 2}, {30, 3}}, pairs)
}

func TestIndexCursor_SeekGE(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	runSqlite3(t, path, `
CREATE TABLE t(a INTEGER);
INSERT INTO t VALUES (1), (3), (5), (7), (9);
CREATE INDEX idx_a ON t(a);
`)
	cur, _ := openIndex(t, path, "idx_a")
	defer cur.Close()

	// Seek to first key >= 4 → expect 5.
	require.NoError(t, cur.SeekGE(context.Background(),
		[]format.Value{{Kind: format.ValueInt, Int: 4}}))
	require.True(t, cur.Valid())
	require.Equal(t, int64(5), cur.Key().Values[0].Int)

	// Seek to first key >= 100 → past end, Valid()=false.
	require.NoError(t, cur.SeekGE(context.Background(),
		[]format.Value{{Kind: format.ValueInt, Int: 100}}))
	require.False(t, cur.Valid())

	// Seek to existing key 5 → expect exactly 5.
	require.NoError(t, cur.SeekGE(context.Background(),
		[]format.Value{{Kind: format.ValueInt, Int: 5}}))
	require.True(t, cur.Valid())
	require.Equal(t, int64(5), cur.Key().Values[0].Int)
}

func TestIndexCursor_LargeIndex_MultiplePages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idx.db")
	// 500 rows with 100-byte text values is enough to span >1 leaf page
	// at 4 KiB pages.
	var sb strings.Builder
	sb.WriteString("CREATE TABLE t(a INTEGER, padding TEXT);\n")
	sb.WriteString("BEGIN;\n")
	for i := 0; i < 500; i++ {
		sb.WriteString("INSERT INTO t VALUES (")
		sb.WriteString(itoa(i))
		sb.WriteString(", '")
		for k := 0; k < 100; k++ {
			sb.WriteByte('x')
		}
		sb.WriteString("');\n")
	}
	sb.WriteString("COMMIT;\n")
	sb.WriteString("CREATE INDEX idx_a ON t(a);\n")
	runSqlite3(t, path, sb.String())

	cur, _ := openIndex(t, path, "idx_a")
	defer cur.Close()

	require.NoError(t, cur.First(context.Background()))
	count := 0
	for cur.Valid() {
		count++
		require.NoError(t, cur.Next(context.Background()))
	}
	require.Equal(t, 500, count)

	// SeekGE for a few keys.
	for _, target := range []int64{0, 17, 250, 499} {
		require.NoError(t, cur.SeekGE(context.Background(),
			[]format.Value{{Kind: format.ValueInt, Int: target}}))
		require.True(t, cur.Valid(), "target=%d", target)
		require.Equal(t, target, cur.Key().Values[0].Int, "target=%d", target)
	}
}

// itoa avoids importing strconv just for one helper.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/vtab"

	_ "github.com/eslizn/cbs"
)

// stubFuncTable is a minimal table-valued function module used to exercise
// the FROM func(args) plumbing end to end. It yields 3 rows; row i
// (0-based) has values (arg0+i, arg1) and RowID i+1.
type stubFuncTable struct{}

func (stubFuncTable) Schema() *vtab.Schema {
	return &vtab.Schema{Names: []string{"a", "b"}}
}

func (stubFuncTable) OpenFunc(ctx context.Context, args []format.Value) (vtab.Cursor, error) {
	return &stubFuncCursor{args: args}, nil
}

type stubFuncCursor struct {
	args []format.Value
	i    int
}

func (c *stubFuncCursor) Next(ctx context.Context) (*vtab.Row, error) {
	if c.i >= 3 {
		return nil, nil
	}
	a := format.Value{Kind: format.ValueNull}
	if len(c.args) > 0 {
		a = c.args[0]
		switch a.Kind {
		case format.ValueInt:
			a.Int += int64(c.i)
		case format.ValueFloat:
			a.Float += float64(c.i)
		}
	}
	b := format.Value{Kind: format.ValueNull}
	if len(c.args) > 1 {
		b = c.args[1]
	}
	row := &vtab.Row{RowID: int64(c.i + 1), Values: []format.Value{a, b}}
	c.i++
	return row, nil
}

func (c *stubFuncCursor) Close(ctx context.Context) error { return nil }

func init() {
	vtab.TableFuncs["stub_test"] = stubFuncTable{}
}

// collectRows runs q and returns each row's columns as []any.
func collectRows(t *testing.T, db *sql.DB, q string, args ...any) [][]any {
	t.Helper()
	rows, err := db.Query(q, args...)
	require.NoError(t, err)
	defer rows.Close()
	cols, err := rows.Columns()
	require.NoError(t, err)
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		require.NoError(t, rows.Scan(ptrs...))
		out = append(out, vals)
	}
	require.NoError(t, rows.Err())
	return out
}

// TestDriver_TableFunctionBasics covers FROM func(arg1, arg2, ...) end to
// end: full scan, WHERE filtering, hidden rowid, aggregation, and use as a
// JOIN operand.
func TestDriver_TableFunctionBasics(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()

	// Full scan: 3 rows derived from the evaluated arguments.
	got := collectRows(t, db, "SELECT * FROM stub_test(10, 'x')")
	require.Len(t, got, 3)
	require.Equal(t, int64(10), got[0][0])
	require.Equal(t, "x", got[0][1])
	require.Equal(t, int64(11), got[1][0])
	require.Equal(t, int64(12), got[2][0])

	// WHERE is applied as a residual filter over the scanned rows.
	got = collectRows(t, db, "SELECT a, b FROM stub_test(10, 'x') WHERE a >= 12")
	require.Len(t, got, 1)
	require.Equal(t, int64(12), got[0][0])
	require.Equal(t, "x", got[0][1])

	// Hidden rowid column: 1..3.
	got = collectRows(t, db, "SELECT rowid, a FROM stub_test(10, 'x')")
	require.Len(t, got, 3)
	for i, row := range got {
		require.Equal(t, int64(i+1), row[0], "rowid of row %d", i)
		require.Equal(t, int64(10+i), row[1])
	}

	// Aggregation over the func-table scan.
	got = collectRows(t, db, "SELECT count(*) FROM stub_test(10, 'x')")
	require.Len(t, got, 1)
	require.Equal(t, int64(3), got[0][0])

	// Argument evaluation against bound parameters (once per execution).
	got = collectRows(t, db, "SELECT a FROM stub_test(?, 'x')", 20)
	require.Len(t, got, 3)
	require.Equal(t, int64(20), got[0][0])
	require.Equal(t, int64(22), got[2][0])

	// JOIN with a plain table.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(n INTEGER PRIMARY KEY, v TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'one'), (2, 'two'), (3, 'three'), (5, 'five')"))
	got = collectRows(t, db, "SELECT s.a, t.n FROM stub_test(1, 'x') s JOIN t ON t.n = s.a ORDER BY s.a")
	require.Len(t, got, 3)
	require.Equal(t, int64(1), got[0][0])
	require.Equal(t, int64(1), got[0][1])
	require.Equal(t, int64(3), got[2][0])
	require.Equal(t, int64(3), got[2][1])

	// Unregistered table-valued function name falls through to the
	// ordinary "table not found" error.
	_, err = db.Query("SELECT * FROM no_such_func(1, 2)")
	require.Error(t, err)
}

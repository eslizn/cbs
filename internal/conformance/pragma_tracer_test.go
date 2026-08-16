package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_PragmaIntrospection runs a battery of schema and
// introspection pragmas on both engines and requires identical results.
func TestReferenceTracer_PragmaIntrospection(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)

	referenceClient, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer referenceClient.Close()
	cbsClient, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbsClient.Close()
	dir := t.TempDir()
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: filepath.Join(dir, "reference.db"), Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: filepath.Join(dir, "cbs.db"), Mode: "rwc"})

	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT NOT NULL DEFAULT 'x', c REAL)"},
		{Op: "exec", SQL: "CREATE TABLE u(x INTEGER, y TEXT, FOREIGN KEY (y) REFERENCES t(b))"},
		{Op: "exec", SQL: "CREATE INDEX idx_t_b ON t(b)"},
		{Op: "exec", SQL: "CREATE INDEX idx_t_cb ON t(c, b)"},
		{Op: "exec", SQL: "CREATE UNIQUE INDEX idx_u_x ON u(x)"},
		{Op: "exec", SQL: "CREATE VIEW v AS SELECT a, b FROM t"},
		{Op: "exec", SQL: "CREATE TABLE no_pk(p, q)"},
		{Op: "exec", SQL: "CREATE TABLE w(k TEXT, v TEXT, PRIMARY KEY (k, v)) WITHOUT ROWID"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}

	cases := []struct {
		id  string
		sql string
	}{
		{id: "table_info", sql: "PRAGMA table_info(t)"},
		{id: "table_info_nopk", sql: "PRAGMA table_info(no_pk)"},
		{id: "table_info_missing", sql: "PRAGMA table_info(nosuch)"},
		{id: "table_xinfo", sql: "PRAGMA table_xinfo(t)"},
		{id: "table_xinfo_nopk", sql: "PRAGMA table_xinfo(no_pk)"},
		{id: "table_list", sql: "PRAGMA table_list ORDER BY name"},
		{id: "index_list", sql: "PRAGMA index_list(t)"},
		{id: "index_list_u", sql: "PRAGMA index_list(u)"},
		{id: "index_list_none", sql: "PRAGMA index_list(no_pk)"},
		{id: "index_info", sql: "PRAGMA index_info(idx_t_cb)"},
		{id: "index_xinfo", sql: "PRAGMA index_xinfo(idx_t_cb)"},
		{id: "index_xinfo_pk", sql: "PRAGMA index_xinfo(sqlite_autoindex_t_1)"},
		{id: "index_info_auto", sql: "PRAGMA index_info(sqlite_autoindex_u_1)"},
		{id: "foreign_key_list", sql: "PRAGMA foreign_key_list(u)"},
		{id: "foreign_key_list_none", sql: "PRAGMA foreign_key_list(t)"},
		{id: "foreign_key_check", sql: "PRAGMA foreign_key_check"},
		{id: "collation_list", sql: "PRAGMA collation_list"},
		{id: "compile_options", sql: "PRAGMA compile_options WHERE compile_options LIKE 'ENABLE_%' ORDER BY 1"},
		{id: "module_list", sql: "PRAGMA module_list WHERE name IN ('fts3','fts4','fts5','rtree') ORDER BY 1"},
		{id: "function_list", sql: "PRAGMA function_list WHERE name IN ('abs','upper','lower','length','round','typeof','pi','random','changes','last_insert_rowid','sqlite_version','max','min') ORDER BY name"},
		{id: "function_list_agg", sql: "PRAGMA function_list WHERE narg = 1 AND name IN ('abs','upper','sum','count') ORDER BY name"},
		{id: "user_version", sql: "PRAGMA user_version"},
		{id: "application_id", sql: "PRAGMA application_id"},
		{id: "schema_version", sql: "PRAGMA schema_version"},
		{id: "page_count", sql: "PRAGMA page_count"},
		{id: "page_size", sql: "PRAGMA page_size"},
		{id: "encoding", sql: "PRAGMA encoding"},
		{id: "freelist_count", sql: "PRAGMA freelist_count"},
		{id: "table_info_withrowid", sql: "PRAGMA table_xinfo(w)"},
		{id: "index_list_withrowid", sql: "PRAGMA index_list(w)"},
		{id: "index_xinfo_withrowid", sql: "PRAGMA index_xinfo(sqlite_autoindex_w_1)"},
	}
	for _, c := range cases {
		compareSuccessOrError(t, ctx, "pragma."+c.id, referenceClient, cbsClient, protocol.Request{Op: "query", SQL: c.sql})
	}

	// Unknown pragmas are silently ignored (no rows), matching SQLite.
	compareSuccessOrError(t, ctx, "pragma.unknown_ignored", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "PRAGMA nosuchpragma"})
}

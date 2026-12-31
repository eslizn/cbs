package driver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	sqlparser "github.com/eslizn/cbs/sql/parser"
	"github.com/eslizn/cbs/vtab"
)

// execAnalyze populates the sqlite_stat1 statistics table: one row per
// table (row count) and one per index (row count plus the average rows
// per distinct first key value). The planner reads but does not depend
// on these values, so correctness is unaffected.
func (s *Stmt) execAnalyze(ctx context.Context, st *ast.AnalyzeStmt) (driver.Result, error) {
	// Determine the target (table, index) pairs: nil index = the whole
	// table, a specific index = only that index.
	type statTarget struct {
		tbl *analyzer.Table
		idx *analyzer.Index
	}
	var targets []statTarget
	if st.Name != "" {
		if tbl := s.catalog.Lookup(st.Name); tbl != nil {
			targets = append(targets, statTarget{tbl: tbl})
		} else if idx := catalogFindIndex(s.catalog, st.Name); idx != nil {
			if tbl := s.catalog.Lookup(idx.Table); tbl != nil {
				targets = append(targets, statTarget{tbl: tbl, idx: idx})
			}
		} else {
			return nil, fmt.Errorf("no such table: %s", st.Name)
		}
	} else {
		for _, tbl := range s.catalog.Tables() {
			targets = append(targets, statTarget{tbl: tbl})
		}
	}
	// Create sqlite_stat1 if missing, then rewrite the target rows with
	// the fresh statistics. Each statement runs in its own transaction
	// (SQLite's ANALYZE is one transaction, but crash-atomicity of the
	// statistics is not observable through the API).
	if s.catalog.Lookup("sqlite_stat1") == nil {
		// The canonical DDL text matches SQLite's ANALYZE exactly.
		stmt, err := s.conn.PrepareContext(ctx, "CREATE TABLE sqlite_stat1(tbl,idx,stat)")
		if err != nil {
			return nil, err
		}
		if _, err := execStmt(ctx, stmt, nil); err != nil {
			_ = stmt.Close()
			return nil, err
		}
		_ = stmt.Close()
	}
	statSQLs := [3]string{
		"DELETE FROM sqlite_stat1 WHERE tbl = ?",
		"DELETE FROM sqlite_stat1 WHERE tbl = ? AND idx = ?",
		"INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES (?, ?, ?)",
	}
	var statStmts [3]driver.Stmt
	for i, q := range statSQLs {
		st, err := s.conn.PrepareContext(ctx, q)
		if err != nil {
			return nil, err
		}
		statStmts[i] = st
		defer st.Close()
	}
	delTbl, delIdx, ins := statStmts[0], statStmts[1], statStmts[2]
	readPgr := s.conn.activeReadPager()
	for _, target := range targets {
		tbl := target.tbl
		// Internal schema tables and virtual/rootless tables are skipped by SQLite's ANALYZE.
		if strings.HasPrefix(strings.ToLower(tbl.Name), "sqlite_") || tbl.Virtual || tbl.RootPage == 0 {
			continue
		}
		if target.idx != nil {
			if _, err := execStmt(ctx, delIdx, []driver.NamedValue{{Ordinal: 1, Value: tbl.Name}, {Ordinal: 2, Value: target.idx.Name}}); err != nil {
				return nil, err
			}
		} else {
			if _, err := execStmt(ctx, delTbl, []driver.NamedValue{{Ordinal: 1, Value: tbl.Name}}); err != nil {
				return nil, err
			}
		}
		count, err := tableRowCount(ctx, readPgr, tbl)
		if err != nil {
			return nil, err
		}
		// A table-level row is emitted only when the table has no
		// analyzable indexes; otherwise each index gets its own row.
		analyzed := 0
		indexes := tbl.Indexes
		if target.idx != nil {
			indexes = []*analyzer.Index{target.idx}
		}
		for _, idx := range indexes {
			if idx.PrimaryKey && !tbl.WithoutRowID {
				continue
			}
			stat, err := indexStatString(ctx, readPgr, tbl, idx)
			if err != nil {
				return nil, err
			}
			if _, err := execStmt(ctx, ins, []driver.NamedValue{{Ordinal: 1, Value: tbl.Name}, {Ordinal: 2, Value: idx.Name}, {Ordinal: 3, Value: stat}}); err != nil {
				return nil, err
			}
			analyzed++
		}
		if analyzed == 0 && target.idx == nil {
			if _, err := execStmt(ctx, ins, []driver.NamedValue{{Ordinal: 1, Value: tbl.Name}, {Ordinal: 2, Value: nil}, {Ordinal: 3, Value: fmt.Sprintf("%d", count)}}); err != nil {
				return nil, err
			}
		}
	}
	return &ExecResult{}, nil
}

// tableRowCount scans a table (rowid or WITHOUT ROWID) and returns the
// number of rows.
func tableRowCount(ctx context.Context, r pager.Pager, tbl *analyzer.Table) (int64, error) {
	var count int64
	if tbl.WithoutRowID {
		cur := btree.NewIndexCursor(r, pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return 0, err
		}
		for cur.Valid() {
			count++
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return 0, err
			}
		}
		cur.Close()
		return count, nil
	}
	cur := btree.NewTableCursor(r, pager.PageNo(tbl.RootPage))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return 0, err
	}
	for cur.Valid() {
		count++
		if err := cur.Next(ctx); err != nil {
			cur.Close()
			return 0, err
		}
	}
	cur.Close()
	return count, nil
}

// indexStatString computes the sqlite_stat1 stat value for an index:
// the row count followed by the average rows per distinct first key
// value (SQLite's "N M" shape).
func indexStatString(ctx context.Context, r pager.Pager, tbl *analyzer.Table, idx *analyzer.Index) (string, error) {
	distinct := make(map[string]struct{})
	var count int64
	scan := func(vals []format.Value, rowID int64) {
		key, err := exec.BuildIndexKeyRecord(tbl, idx, vals, rowID)
		if err != nil {
			return
		}
		if rec, _, err := format.DecodeRecord(key); err == nil && len(rec.Values) > 0 {
			distinct[valueKeyOf(rec.Values[0])] = struct{}{}
		}
		count++
	}
	if tbl.WithoutRowID {
		cur := btree.NewIndexCursor(r, pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return "", err
		}
		for cur.Valid() {
			scan(cur.Key().Values, 0)
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return "", err
			}
		}
		cur.Close()
	} else {
		cur := btree.NewTableCursor(r, pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return "", err
		}
		for cur.Valid() {
			decoded, err := exec.DecodeTableRow(cur.Payload(), tbl, cur.RowID())
			if err == nil {
				scan(decoded.Values, cur.RowID())
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return "", err
			}
		}
		cur.Close()
	}
	if count == 0 {
		return "0", nil
	}
	avg := (count + int64(len(distinct)) - 1) / int64(len(distinct))
	if avg < 1 {
		avg = 1
	}
	return fmt.Sprintf("%d %d", count, avg), nil
}

// valueKeyOf builds a stable string key for a single value across all SQLite
// storage classes (NULL, INTEGER, REAL, TEXT, BLOB).
func valueKeyOf(v format.Value) string {
	switch v.Kind {
	case format.ValueNull:
		return "N"
	case format.ValueInt:
		return "I:" + strconv.FormatInt(v.Int, 10)
	case format.ValueFloat:
		return "F:" + strconv.FormatUint(math.Float64bits(v.Float), 16)
	case format.ValueText:
		return "T:" + string(v.Bytes)
	case format.ValueBlob:
		return "B:" + string(v.Bytes)
	default:
		return fmt.Sprintf("?:%d", v.Kind)
	}
}

// execReindex rebuilds the selected index b-trees by deleting and
// re-inserting every key from the underlying table.
func (s *Stmt) execReindex(ctx context.Context, st *ast.ReindexStmt) (driver.Result, error) {
	cat := s.catalog
	attachedReadOnly := false
	if st.Schema != "" && !strings.EqualFold(st.Schema, "main") {
		if strings.EqualFold(st.Schema, "temp") {
			cat = s.catalog
		} else if adb, ok := s.conn.attached[strings.ToLower(st.Schema)]; ok && adb != nil {
			cat = adb.catalog
			attachedReadOnly = true
		} else {
			return nil, fmt.Errorf("unknown database %s", st.Schema)
		}
	}
	var targets []*analyzer.Index
	seen := make(map[*analyzer.Index]bool)
	addTarget := func(idx *analyzer.Index) {
		if idx == nil || seen[idx] {
			return
		}
		seen[idx] = true
		targets = append(targets, idx)
	}
	switch {
	case st.Expressions:
		for _, tbl := range cat.Tables() {
			for _, idx := range tbl.Indexes {
				if (!idx.PrimaryKey || tbl.WithoutRowID) && indexIsExprOrPartial(idx) {
					addTarget(idx)
				}
			}
		}
	case st.Name == "":
		for _, tbl := range cat.Tables() {
			if tbl.WithoutRowID && tbl.RootPage > 1 {
				addTarget(&analyzer.Index{Table: tbl.Name, RootPage: tbl.RootPage, PrimaryKey: true, Unique: true})
			}
			for _, idx := range tbl.Indexes {
				if !idx.PrimaryKey || tbl.WithoutRowID {
					addTarget(idx)
				}
			}
		}
	default:
		matched := false
		if tbl := cat.Lookup(st.Name); tbl != nil {
			matched = true
			if tbl.WithoutRowID && tbl.RootPage > 1 {
				addTarget(&analyzer.Index{Table: tbl.Name, RootPage: tbl.RootPage, PrimaryKey: true, Unique: true})
			}
			for _, idx := range tbl.Indexes {
				if !idx.PrimaryKey || tbl.WithoutRowID {
					addTarget(idx)
				}
			}
		}
		if idx := catalogFindIndex(cat, st.Name); idx != nil {
			matched = true
			addTarget(idx)
		}
		// Match built-in collation names (SQLite unions collation + table/index).
		switch strings.ToUpper(st.Name) {
		case "BINARY", "NOCASE", "RTRIM":
			matched = true
			coll := strings.ToUpper(st.Name)
			for _, tbl := range cat.Tables() {
				for _, idx := range tbl.Indexes {
					if indexUsesCollation(tbl, idx, coll) {
						addTarget(idx)
					}
				}
			}
		}
		if !matched {
			return nil, fmt.Errorf("unable to identify the object to be reindexed")
		}
	}
	if len(targets) == 0 {
		return &ExecResult{}, nil
	}
	if attachedReadOnly {
		return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	_, err := s.withTx(ctx, func(tx *pager.Tx) (*ExecResult, bool, error) {
		for _, idx := range targets {
			if err := rebuildIndex(ctx, tx, cat.Lookup(idx.Table), idx, s.conn.hdr.PageSize, uint32(s.conn.hdr.ReservedPerPage)); err != nil {
				return nil, false, err
			}
		}
		return &ExecResult{}, false, nil
	})
	if err != nil {
		return nil, err
	}
	return &ExecResult{}, nil
}

func indexIsExprOrPartial(idx *analyzer.Index) bool {
	if idx.Where != nil {
		return true
	}
	for _, cid := range idx.Columns {
		if cid == -2 {
			return true
		}
	}
	for _, k := range idx.Keys {
		if k.Expr != nil {
			return true
		}
	}
	return false
}

func indexUsesCollation(tbl *analyzer.Table, idx *analyzer.Index, coll string) bool {
	for i, k := range idx.Keys {
		effective := k.Collate
		if effective == "" && i < len(idx.Columns) && idx.Columns[i] >= 0 && idx.Columns[i] < len(tbl.Columns) {
			effective = tbl.Columns[idx.Columns[i]].Collation
		}
		if effective == "" {
			effective = "BINARY"
		}
		if strings.EqualFold(effective, coll) {
			return true
		}
	}
	if len(idx.Keys) == 0 {
		for _, cid := range idx.Columns {
			if cid >= 0 && cid < len(tbl.Columns) {
				effective := tbl.Columns[cid].Collation
				if effective == "" {
					effective = "BINARY"
				}
				if strings.EqualFold(effective, coll) {
					return true
				}
			}
		}
	}
	return false
}

// rebuildIndex wipes an index b-tree (freeing all non-root pages and
// resetting its root page) and repopulates it fresh from the table.
func rebuildIndex(ctx context.Context, tx *pager.Tx, tbl *analyzer.Table, idx *analyzer.Index, pageSize, reserved uint32) error {
	if tbl == nil {
		return nil
	}
	// WITHOUT ROWID primary-key clustered b-tree: snapshot raw records,
	// reset the root tree, and re-insert under current key collations.
	if tbl.WithoutRowID && (idx.RootPage == tbl.RootPage || idx.RootPage == 0) {
		var rawRecords [][]byte
		cur := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return err
		}
		for cur.Valid() {
			rawRecords = append(rawRecords, format.EncodeRecord(cur.Key().Values))
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return err
			}
		}
		cur.Close()
		if err := exec.ResetIndexTree(ctx, tx, pager.PageNo(tbl.RootPage)); err != nil {
			return err
		}
		keySpecs := exec.WithoutRowIDKeySpecs(tbl)
		inserter := &btree.IndexInserter{
			Tx: tx, RootPage: pager.PageNo(tbl.RootPage),
			PageSize: pageSize, Reserved: reserved,
			Unique: true, UniqueCols: len(keySpecs), KeySpecs: keySpecs,
		}
		for _, rec := range rawRecords {
			if err := inserter.Insert(ctx, rec); err != nil {
				return err
			}
		}
		return nil
	}

	type entry struct {
		rowID int64
		vals  []format.Value
	}
	var entries []entry
	if tbl.WithoutRowID {
		cur := btree.NewIndexCursor(tx.AsReader(), pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return err
		}
		for cur.Valid() {
			decoded, err := exec.DecodeWithoutRowIDRecord(tbl, cur.Key())
			if err == nil {
				entries = append(entries, entry{vals: decoded})
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return err
			}
		}
		cur.Close()
	} else {
		cur := btree.NewTableCursor(tx.AsReader(), pager.PageNo(tbl.RootPage))
		if err := cur.First(ctx); err != nil {
			cur.Close()
			return err
		}
		for cur.Valid() {
			decoded, err := exec.DecodeTableRow(cur.Payload(), tbl, cur.RowID())
			if err == nil {
				entries = append(entries, entry{rowID: cur.RowID(), vals: decoded.Values})
			}
			if err := cur.Next(ctx); err != nil {
				cur.Close()
				return err
			}
		}
		cur.Close()
	}
	if err := exec.ResetIndexTree(ctx, tx, pager.PageNo(idx.RootPage)); err != nil {
		return err
	}
	inserter := &btree.IndexInserter{
		Tx: tx, RootPage: pager.PageNo(idx.RootPage),
		PageSize: pageSize, Reserved: reserved,
		Unique: idx.Unique, UniqueCols: exec.UniqueColsForIndex(idx),
		KeySpecs: exec.IndexKeySpecs(tbl, idx),
	}
	for _, e := range entries {
		includes, err := exec.IndexIncludesRow(tbl, idx, e.vals, nil)
		if err != nil || !includes {
			continue
		}
		key, err := exec.BuildIndexKeyRecord(tbl, idx, e.vals, e.rowID)
		if err != nil {
			return err
		}
		if err := inserter.Insert(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

func parseVacuumTarget(target string, defaultReserve uint8) (path string, reserve uint8, err error) {
	reserve = defaultReserve
	if !strings.HasPrefix(target, "file:") {
		return target, reserve, nil
	}
	u, err := url.Parse(target)
	if err != nil {
		return "", 0, fmt.Errorf("invalid VACUUM INTO URI %q: %w", target, err)
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", 0, fmt.Errorf("invalid VACUUM INTO URI host %q", u.Host)
	}
	if raw := u.Query().Get("reserve"); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 0 || v > 255 {
			return "", 0, fmt.Errorf("invalid reserve value in VACUUM INTO URI: %q", raw)
		}
		reserve = uint8(v)
	}
	if u.Opaque != "" {
		decoded, uErr := url.PathUnescape(u.Opaque)
		if uErr != nil {
			return "", 0, fmt.Errorf("invalid VACUUM INTO URI path %q: %w", target, uErr)
		}
		path = decoded
	} else {
		path = u.Path
	}
	if path == "" {
		return "", 0, fmt.Errorf("empty file path in VACUUM INTO URI %q", target)
	}
	return path, reserve, nil
}

func liveDBReserve(ctx context.Context, c *Conn) uint8 {
	reserve := c.hdr.ReservedPerPage
	if c.pager != nil {
		if page, err := c.pager.ReadPage(ctx, 1); err == nil && len(page) >= format.HeaderSize {
			if h, err := format.DecodeDBHeader(page[:format.HeaderSize]); err == nil {
				reserve = h.ReservedPerPage
			}
		}
	}
	return reserve
}

// execVacuum implements VACUUM and VACUUM INTO: the database is rebuilt
// into a fresh file (schema replayed, rows copied) and, for the
// in-place form, atomically swapped over the original.
func (s *Stmt) execVacuum(ctx context.Context, st *ast.VacuumStmt) (driver.Result, error) {
	if s.conn.openTx != nil {
		return nil, fmt.Errorf("cannot VACUUM from within a transaction")
	}
	liveReserve := liveDBReserve(ctx, s.conn)
	if st.Target != "" {
		targetPath, reserve, err := parseVacuumTarget(st.Target, liveReserve)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(targetPath); err == nil {
			return nil, fmt.Errorf("cannot VACUUM into an existing file: %s", targetPath)
		}
		if err := vacuumCopyWithReserve(ctx, s.conn, targetPath, reserve); err != nil {
			return nil, err
		}
		return &ExecResult{}, nil
	}
	if s.conn.wpager == nil {
		return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	if queryOnly, _ := s.conn.runtime.Pragma("query_only"); queryOnly.Int != 0 {
		return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	c := s.conn
	// TEMP tables and views are connection-scoped: they never appear in
	// sqlite_schema, so the rebuilt file does not contain them. Snapshot
	// their definitions (and, for tables, their rows) before the old
	// pager closes, then recreate them in the reopened connection
	// (SQLite's VACUUM likewise leaves the TEMP store untouched).
	type tempTableCopy struct {
		name string
		sql  string
		cols []string
		rows [][]driver.Value
	}
	var tempTables []tempTableCopy
	for _, tbl := range c.catalog.TempTables {
		copyCols := make([]string, 0, len(tbl.Columns))
		for _, col := range tbl.Columns {
			if col.Generated == nil {
				copyCols = append(copyCols, quoteIdent(col.Name))
			}
		}
		sel := "SELECT " + strings.Join(copyCols, ", ") + " FROM " + quoteIdent(tbl.Name)
		stmt, err := c.PrepareContext(ctx, sel)
		if err != nil {
			return nil, fmt.Errorf("VACUUM: prepare temp table %s: %w", tbl.Name, err)
		}
		rows, err := queryStmt(ctx, stmt, nil)
		if err != nil {
			_ = stmt.Close()
			return nil, fmt.Errorf("VACUUM: query temp table %s: %w", tbl.Name, err)
		}
		var all [][]driver.Value
		dest := make([]driver.Value, len(copyCols))
		for {
			if err := rows.Next(dest); err != nil {
				break
			}
			row := make([]driver.Value, len(dest))
			copy(row, dest)
			all = append(all, row)
		}
		rows.Close()
		_ = stmt.Close()
		tempTables = append(tempTables, tempTableCopy{name: tbl.Name, sql: tbl.SQL, cols: copyCols, rows: all})
	}
	var tempViews []*analyzer.View
	for _, v := range c.catalog.TempViews {
		tempViews = append(tempViews, v)
	}

	var (
		reopened *Conn
		dir, tmp string
		err      error
	)
	if c.cbs == nil && c.databasePath == "" {
		dst, err := openMemoryWithReserve(ctx, liveReserve)
		if err != nil {
			return nil, err
		}
		if err := vacuumCopyToConn(ctx, c, dst); err != nil {
			_ = dst.Close()
			return nil, err
		}
		if c.closer != nil {
			c.closer()
		}
		c.pager = dst.pager
		c.wpager = dst.wpager
		c.wal = dst.wal
		c.hdr = dst.hdr
		c.catalog = dst.catalog
		c.closer = dst.closer
		c.pristine = false
		c.schemaVersion++
		reopened = dst
		goto recreateTemp
	}
	if c.cbs != nil {
		dst, err := openMemoryWithReserve(ctx, liveReserve)
		if err != nil {
			return nil, err
		}
		if err := vacuumCopyToConn(ctx, c, dst); err != nil {
			_ = dst.Close()
			return nil, err
		}
		sz, _ := dst.memFile.FileSize(ctx)
		data := make([]byte, sz)
		_, _ = dst.memFile.ReadAt(ctx, data, 0)
		_ = dst.Close()
		if err := c.cbs.cbsFile.ReplaceContent(ctx, data); err != nil {
			return nil, fmt.Errorf("VACUUM: replace CBS content: %w", err)
		}
		if c.wal != nil {
			if err := c.wal.Reset(ctx); err != nil {
				return nil, fmt.Errorf("VACUUM: reset WAL: %w", err)
			}
		}
		if inv, ok := c.pager.(pager.CacheInvalidator); ok {
			inv.InvalidateCache()
		}
		if c.wpager != nil {
			c.wpager.InvalidateCache()
		}
		c.hdr = dst.hdr
		c.catalog = dst.catalog
		c.mu.Lock()
		if c.cbs.autoUpload {
			if err := c.drainWALToCBS(ctx); err != nil {
				c.mu.Unlock()
				return nil, err
			}
		}
		c.mu.Unlock()
		c.pristine = false
		c.schemaVersion++
		reopened = c
		goto recreateTemp
	}
	// In-place VACUUM: rebuild into a temporary file next to the
	// database, then swap it over atomically.
	dir = filepath.Dir(c.databasePath)
	tmp = filepath.Join(dir, fmt.Sprintf(".cbs-vacuum-%d", os.Getpid()))
	_ = os.Remove(tmp)
	_ = os.Remove(tmp + "-wal")
	if err := vacuumCopyWithReserve(ctx, c, tmp, liveReserve); err != nil {
		_ = os.Remove(tmp)
		_ = os.Remove(tmp + "-wal")
		return nil, err
	}
	// Close every handle the current connection holds (pager, WAL and
	// the raw WAL file), then drop the stale -wal file and rename the
	// rebuilt database over the original. Closing the raw WAL file is
	// essential on Windows: wal.Close only marks the WAL closed, and an
	// orphaned handle blocks the rename/remove below.
	if c.closer != nil {
		c.closer()
	}
	_ = os.Remove(c.databasePath + "-wal")
	if err := os.Rename(tmp, c.databasePath); err != nil {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("VACUUM: swap failed: %w", err)
	}
	// The rebuild was written through the temporary connection's WAL;
	// move it alongside the new main file.
	if _, err := os.Stat(tmp + "-wal"); err == nil {
		_ = os.Rename(tmp+"-wal", c.databasePath+"-wal")
	}

	reopened, err = OpenLocalFile(ctx, c.databasePath, "rw")
	if err != nil {
		return nil, fmt.Errorf("VACUUM: reopen failed: %w", err)
	}
	c.pager = reopened.pager
	c.wpager = reopened.wpager
	c.wal = reopened.wal
	c.localFile = reopened.localFile
	c.hdr = reopened.hdr
	c.catalog = reopened.catalog
	// The reopened connection owns fresh file handles; transfer its
	// closer so Conn.Close releases them (otherwise the database file
	// stays locked on Windows).
	c.closer = reopened.closer
	c.pristine = false
	c.schemaVersion++

recreateTemp:

	// Recreate connection-scoped TEMP objects in the rebuilt database.
	for _, tc := range tempTables {
		if tc.sql == "" {
			continue
		}
		ddl, err := reopened.PrepareContext(ctx, tc.sql)
		if err != nil {
			return nil, fmt.Errorf("VACUUM: recreate temp table: %w", err)
		}
		if _, err := execStmt(ctx, ddl, nil); err != nil {
			_ = ddl.Close()
			return nil, fmt.Errorf("VACUUM: recreate temp table: %w", err)
		}
		_ = ddl.Close()
		colCount := len(tc.cols)
		placeholders := strings.TrimSuffix(strings.Repeat("?,", colCount), ",")
		ins, err := reopened.PrepareContext(ctx, "INSERT INTO "+quoteIdent(tc.name)+" ("+strings.Join(tc.cols, ", ")+") VALUES ("+placeholders+")")
		if err != nil {
			return nil, fmt.Errorf("VACUUM: prepare temp insert: %w", err)
		}
		var batch []driver.NamedValue
		for _, row := range tc.rows {
			for _, v := range row {
				batch = append(batch, driver.NamedValue{Ordinal: len(batch) + 1, Value: v})
			}
			if len(batch) >= colCount*50 {
				if _, err := vacuumInsertBatch(ctx, reopened, ins, tc.name, tc.cols, batch); err != nil {
					_ = ins.Close()
					return nil, fmt.Errorf("VACUUM: copy into temp table: %w", err)
				}
				batch = batch[:0]
			}
		}
		if len(batch) > 0 {
			if _, err := vacuumInsertBatch(ctx, reopened, ins, tc.name, tc.cols, batch); err != nil {
				_ = ins.Close()
				return nil, fmt.Errorf("VACUUM: copy into temp table: %w", err)
			}
		}
		_ = ins.Close()
	}
	for _, v := range tempViews {
		if v.SQL == "" {
			continue
		}
		ddl, err := reopened.PrepareContext(ctx, v.SQL)
		if err != nil {
			return nil, fmt.Errorf("VACUUM: recreate temp view: %w", err)
		}
		if _, err := execStmt(ctx, ddl, nil); err != nil {
			_ = ddl.Close()
			return nil, fmt.Errorf("VACUUM: recreate temp view: %w", err)
		}
		_ = ddl.Close()
	}
	// The recreate statements committed through reopened, and each
	// schema-changing commit replaced its catalog; re-sync the live
	// connection so the recreated TEMP objects stay visible to
	// statements on c (regression: TEMP views vanished after VACUUM
	// when a TEMP table was recreated first).
	c.catalog = reopened.catalog
	// Rebind virtual-table ShadowStores to c (not the discarded reopened
	// connection), preserve attached DB mappings, and reinstall management tables.
	store := c.vtabShadowStore()
	for _, tbl := range c.catalog.Tables() {
		if tbl.Virtual && tbl.VirtualTbl != nil {
			if storer, ok := tbl.VirtualTbl.(vtab.Storer); ok {
				storer.SetStore(store)
			}
		}
	}
	if len(c.attached) > 0 {
		c.catalog.AttachedDBs = make(map[string]*analyzer.Catalog, len(c.attached))
		for k, adb := range c.attached {
			if adb != nil && adb.catalog != nil {
				c.catalog.AttachedDBs[k] = adb.catalog
			}
		}
	}
	installManagementTables(c.catalog, c.management)
	if c.cbs != nil {
		installKVTable(c.catalog, c.cbs.kvStore)
	}
	c.schemaVersion = reopened.schemaVersion

	return &ExecResult{}, nil
}

// vacuumCopy rebuilds the source database into a fresh file at target using
// the source database's ReservedPerPage value.
func vacuumCopy(ctx context.Context, src *Conn, target string) error {
	return vacuumCopyWithReserve(ctx, src, target, liveDBReserve(ctx, src))
}

func vacuumCopyWithReserve(ctx context.Context, src *Conn, target string, reserve uint8) error {
	dst, err := openLocalFileWithReserve(ctx, target, "rwc", reserve)
	if err != nil {
		return errs.Wrap(errs.CantOpen, "unable to open database file", err)
	}
	if err := vacuumCopyToConn(ctx, src, dst); err != nil {
		_ = dst.Close()
		return err
	}
	dst.runtime.SetPragma("wal_autocheckpoint", format.Value{Kind: format.ValueInt, Int: 1})
	_ = dst.Close()
	_ = os.Remove(target + "-wal")
	return nil
}

// vacuumCopyToConn replays the source database schema, header metadata, and
// row data onto an already-open fresh destination connection.
func vacuumCopyToConn(ctx context.Context, src, dst *Conn) error {
	execDDL := func(sqlText string) error {
		stmt, err := dst.PrepareContext(ctx, sqlText)
		if err != nil {
			return err
		}
		_, err = execStmt(ctx, stmt, nil)
		_ = stmt.Close()
		return err
	}
	// Collect shadow tables owned by virtual tables so VACUUM doesn't replay
	// them twice (CREATE VIRTUAL TABLE creates its own shadow tables) or
	// duplicate their rows alongside the virtual table copy.
	shadowTables := make(map[string]bool)
	for _, tbl := range src.catalog.Tables() {
		if !tbl.Virtual || tbl.VirtualTbl == nil {
			continue
		}
		dp, ok := tbl.VirtualTbl.(vtab.ShadowDDLer)
		if !ok {
			continue
		}
		for _, ddl := range dp.ShadowDDL() {
			if stmts, err := sqlparser.Parse(ddl); err == nil && len(stmts) == 1 {
				if cst, ok := stmts[0].(*ast.CreateTableStmt); ok {
					shadowTables[strings.ToLower(cst.Name)] = true
				}
			}
		}
	}

	// 1. Schema: tables, then their indexes, then views (creation order
	for _, tbl := range src.catalog.Tables() {
		if tbl.SQL == "" || shadowTables[strings.ToLower(tbl.Name)] {
			continue
		}
		if err := execDDL(tbl.SQL); err != nil {
			return fmt.Errorf("VACUUM: replay %s: %w", tbl.Name, err)
		}
	}
	for _, tbl := range src.catalog.Tables() {
		for _, idx := range tbl.Indexes {
			if idx.SQL != "" && !idx.PrimaryKey {
				if err := execDDL(idx.SQL); err != nil {
					return fmt.Errorf("VACUUM: replay index %s: %w", idx.Name, err)
				}
			}
		}
	}
	for _, view := range src.catalog.Views() {
		if view.SQL != "" {
			if err := execDDL(view.SQL); err != nil {
				return fmt.Errorf("VACUUM: replay view %s: %w", view.Name, err)
			}
		}
	}

	// Triggers reference tables, so they are replayed after tables,
	// indexes and views (SQLite's VACUUM preserves them).
	for _, trg := range src.catalog.Triggers() {
		if trg.SQL != "" {
			if err := execDDL(trg.SQL); err != nil {
				return fmt.Errorf("VACUUM: replay trigger %s: %w", trg.Name, err)
			}
		}
	}
	// 2. Header version fields (read live: PRAGMA writes go to the page,
	// not the in-memory header struct).
	liveHdr := src.hdr
	if page, err := src.pager.ReadPage(ctx, 1); err == nil {
		if h, err := format.DecodeDBHeader(page[:format.HeaderSize]); err == nil {
			liveHdr = h
		}
	}
	if stmt, err := dst.PrepareContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", liveHdr.UserVersion)); err != nil {
		return fmt.Errorf("VACUUM: set user_version: %w", err)
	} else if _, err := execStmt(ctx, stmt, nil); err != nil {
		_ = stmt.Close()
		return fmt.Errorf("VACUUM: set user_version: %w", err)
	} else if err := stmt.Close(); err != nil {
		return fmt.Errorf("VACUUM: close user_version stmt: %w", err)
	}
	if stmt, err := dst.PrepareContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", liveHdr.ApplicationID)); err != nil {
		return fmt.Errorf("VACUUM: set application_id: %w", err)
	} else if _, err := execStmt(ctx, stmt, nil); err != nil {
		_ = stmt.Close()
		return fmt.Errorf("VACUUM: set application_id: %w", err)
	} else if err := stmt.Close(); err != nil {
		return fmt.Errorf("VACUUM: close application_id stmt: %w", err)
	}
	// 3. Row data. Generated columns are excluded from both the SELECT
	// Copy rows with triggers suppressed: the rebuilt schema already
	// contains the trigger definitions, and firing them during the
	// copy would double-write the tables they modify (SQLite
	// VACUUM likewise copies data without firing triggers).
	dst.suppressTriggers = true
	defer func() { dst.suppressTriggers = false }()
	// and the INSERT: their values are recomputed on the destination
	// (SQLite's VACUUM likewise never copies generated columns).
	for _, tbl := range src.catalog.Tables() {
		// sqlite_schema, SQL-less internal/management tables, and virtual-table
		// shadow tables have no standalone rows to copy.
		if tbl.SQL == "" || strings.EqualFold(tbl.Name, "sqlite_schema") || strings.EqualFold(tbl.Name, "sqlite_master") || shadowTables[strings.ToLower(tbl.Name)] {
			continue
		}
		copyCols := make([]string, 0, len(tbl.Columns))
		for _, col := range tbl.Columns {
			if col.Generated != nil {
				continue
			}
			copyCols = append(copyCols, quoteIdent(col.Name))
		}
		sel := "SELECT " + strings.Join(copyCols, ", ") + " FROM " + quoteIdent(tbl.Name)
		stmt, err := src.PrepareContext(ctx, sel)
		if err != nil {
			return fmt.Errorf("VACUUM: prepare source %s: %w", tbl.Name, err)
		}
		rows, err := queryStmt(ctx, stmt, nil)
		if err != nil {
			_ = stmt.Close()
			return fmt.Errorf("VACUUM: query source %s: %w", tbl.Name, err)
		}
		colCount := len(copyCols)
		placeholders := strings.TrimSuffix(strings.Repeat("?,", colCount), ",")
		ins, err := dst.PrepareContext(ctx, "INSERT INTO "+quoteIdent(tbl.Name)+" ("+strings.Join(copyCols, ", ")+") VALUES ("+placeholders+")")
		if err != nil {
			rows.Close()
			_ = stmt.Close()
			return err
		}
		cols := rows.Columns()
		var batch []driver.NamedValue
		for {
			dest := make([]driver.Value, len(cols))
			dests := make([]driver.Value, len(cols))
			for i := range dest {
				dests[i] = dest[i]
			}
			if err := rows.Next(dests); err != nil {
				break
			}
			dest = dests
			for _, v := range dest {
				batch = append(batch, driver.NamedValue{Ordinal: len(batch) + 1, Value: v})
			}
			if len(batch) >= colCount*50 {
				if _, err := vacuumInsertBatch(ctx, dst, ins, tbl.Name, copyCols, batch); err != nil {
					rows.Close()
					_ = ins.Close()
					_ = stmt.Close()
					return fmt.Errorf("VACUUM: copy into %s: %w", tbl.Name, err)
				}
				batch = batch[:0]
			}
		}
		if len(batch) > 0 {
			if _, err := vacuumInsertBatch(ctx, dst, ins, tbl.Name, copyCols, batch); err != nil {
				rows.Close()
				_ = ins.Close()
				_ = stmt.Close()
				return err
			}
		}
		rows.Close()
		_ = ins.Close()
		_ = stmt.Close()
	}
	return nil
}

// vacuumInsertBatch inserts one or more rows by re-preparing the INSERT
// with a VALUES group per row (the placeholder shape must match the
// argument count) while preserving the explicit copyCols column list so
// tables with generated columns copy cleanly across multi-row batches.
func vacuumInsertBatch(ctx context.Context, dst *Conn, ins driver.Stmt, table string, copyCols []string, batch []driver.NamedValue) (driver.Result, error) {
	colCount := len(copyCols)
	if len(batch) == colCount {
		return execStmt(ctx, ins, batch)
	}
	rows := len(batch) / colCount
	groups := make([]string, rows)
	for i := range groups {
		groups[i] = "(" + strings.TrimSuffix(strings.Repeat("?,", colCount), ",") + ")"
	}
	stmt, err := dst.PrepareContext(ctx, "INSERT INTO "+quoteIdent(table)+" ("+strings.Join(copyCols, ", ")+") VALUES "+strings.Join(groups, ","))
	if err != nil {
		return nil, fmt.Errorf("VACUUM: copy into %s: %w", table, err)
	}
	defer stmt.Close()
	res, err := execStmt(ctx, stmt, batch)
	if err != nil {
		return nil, fmt.Errorf("VACUUM: copy into %s: %w", table, err)
	}
	return res, nil
}

// catalogFindIndex locates an index by name across all tables.
func catalogFindIndex(cat *analyzer.Catalog, name string) *analyzer.Index {
	for _, tbl := range cat.Tables() {
		for _, idx := range tbl.Indexes {
			if strings.EqualFold(idx.Name, name) {
				return idx
			}
		}
	}
	return nil
}

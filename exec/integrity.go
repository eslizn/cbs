package exec

import (
	"context"
	"fmt"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/sql/analyzer"
)

// CheckIntegrity validates database structure, B-Tree ordering, and (when
// quick is false) table-vs-index consistency including partial-index surplus
// and missing entries (aligned with SQLite 3.55.0 PRAGMA integrity_check /
// PRAGMA quick_check).
//
// When maxErrors <= 0, SQLite's default cap of 100 problems is used.
func CheckIntegrity(ctx context.Context, pg pager.Pager, hdr *format.DBHeader, cat *analyzer.Catalog, eval *EvalContext, quick bool, maxErrors int) []string {
	if maxErrors <= 0 {
		maxErrors = 100
	}
	var problems []string
	addProblem := func(msg string) bool {
		if len(problems) >= maxErrors {
			return false
		}
		problems = append(problems, msg)
		return len(problems) < maxErrors
	}

	if hdr.PageSize < 512 || hdr.PageSize > 65536 || hdr.PageSize&(hdr.PageSize-1) != 0 {
		if !addProblem(fmt.Sprintf("Page size is %d - should be a power of two between 512 and 65536", hdr.PageSize)) {
			return problems
		}
	}

	// 1. Walk sqlite_schema (root page 1) and verify strictly increasing rowids.
	checkTableTree(ctx, pg, pager.PageNo(1), "sqlite_schema", addProblem)
	if len(problems) >= maxErrors {
		return problems
	}

	// 2. Walk every user table and its secondary indexes.
	for _, tbl := range cat.Tables() {
		if len(problems) >= maxErrors {
			break
		}
		if tbl.RootPage == 0 {
			continue
		}
		root := pager.PageNo(tbl.RootPage)

		// Collect expected secondary-index keys during the table scan when
		// running full integrity_check on a table with secondary indexes.
		var expectedKeys []map[string]int
		var expectedCounts []int
		crossCheck := !quick && len(tbl.Indexes) > 0
		if crossCheck {
			expectedKeys = make([]map[string]int, len(tbl.Indexes))
			expectedCounts = make([]int, len(tbl.Indexes))
			for i := range tbl.Indexes {
				expectedKeys[i] = make(map[string]int)
			}
		}

		tableOK := true
		if tbl.WithoutRowID {
			// WITHOUT ROWID tables live in an index B-Tree ordered by PRIMARY KEY.
			// SQLite 3.55.0: PRAGMA quick_check also detects out-of-order PKs.
			pkSpecs := withoutRowIDKeySpecs(tbl)
			pkOrds, pkErr := withoutRowIDPrimaryKeyOrdinals(tbl)
			pkLen := len(pkOrds)
			cur := btree.NewIndexCursor(pg, root)
			if err := cur.First(ctx); err != nil {
				tableOK = false
				addProblem(fmt.Sprintf("Page %d: btree open failed: %v", root, err))
			} else {
				var prevPK []format.Value
				count := 0
				for cur.Valid() {
					count++
					rec := cur.Key()
					if pkErr == nil && pkLen > 0 && len(rec.Values) >= pkLen {
						currPK := rec.Values[:pkLen]
						if prevPK != nil {
							cmp := btree.CompareRecords(format.Record{Values: prevPK}, format.Record{Values: currPK}, pkSpecs)
							if cmp >= 0 {
								if !addProblem(fmt.Sprintf("row %d out of order in WITHOUT ROWID table %s", count, tbl.Name)) {
									break
								}
							}
						}
						prevPK = CloneValues(currPK)
					}
					if crossCheck {
						rowVals, err := decodeWithoutRowIDRecord(tbl, rec)
						if err != nil {
							tableOK = false
							if !addProblem(fmt.Sprintf("Page %d: decode row %d in %s: %v", root, count, tbl.Name, err)) {
								break
							}
						} else {
							recordExpectedIndexKeys(tbl, rowVals, 0, eval, expectedKeys, expectedCounts, addProblem)
						}
					}
					if err := cur.Next(ctx); err != nil {
						tableOK = false
						addProblem(fmt.Sprintf("Page %d: btree traversal failed at row %d: %v", root, count, err))
						break
					}
				}
			}
			cur.Close()
		} else {
			cur := btree.NewTableCursor(pg, root)
			if err := cur.First(ctx); err != nil {
				tableOK = false
				addProblem(fmt.Sprintf("Page %d: btree open failed: %v", root, err))
			} else {
				hasPrev := false
				var prevRowID int64
				count := 0
				for cur.Valid() {
					count++
					rid := cur.RowID()
					if hasPrev && prevRowID >= rid {
						if !addProblem(fmt.Sprintf("rowid %d out of order in table %s", rid, tbl.Name)) {
							break
						}
					}
					prevRowID = rid
					hasPrev = true
					if crossCheck {
						row, err := decodeTableRow(cur.Payload(), tbl, rid)
						if err != nil {
							tableOK = false
							if !addProblem(fmt.Sprintf("Page %d: decode rowid %d in %s: %v", root, rid, tbl.Name, err)) {
								break
							}
						} else {
							recordExpectedIndexKeys(tbl, row.Values, rid, eval, expectedKeys, expectedCounts, addProblem)
						}
					}
					if err := cur.Next(ctx); err != nil {
						tableOK = false
						addProblem(fmt.Sprintf("Page %d: btree traversal failed at row %d: %v", root, count, err))
						break
					}
				}
			}
			cur.Close()
		}

		// Walk every secondary index on this table.
		for idxPos, idx := range tbl.Indexes {
			if len(problems) >= maxErrors {
				break
			}
			if idx.RootPage == 0 {
				continue
			}
			idxRoot := pager.PageNo(idx.RootPage)
			specs := indexKeySpecs(tbl, idx)
			cur := btree.NewIndexCursor(pg, idxRoot)
			if err := cur.First(ctx); err != nil {
				addProblem(fmt.Sprintf("Page %d: index btree open failed: %v", idxRoot, err))
				cur.Close()
				continue
			}
			var prevVals []format.Value
			actualCount := 0
			indexWalkOK := true
			for cur.Valid() {
				actualCount++
				rec := cur.Key()
				if prevVals != nil {
					if btree.CompareRecords(format.Record{Values: prevVals}, rec, specs) >= 0 {
						if !addProblem(fmt.Sprintf("row %d out of order in index %s", actualCount, idx.Name)) {
							break
						}
					}
				}
				prevVals = CloneValues(rec.Values)

				if crossCheck && tableOK {
					k := string(format.EncodeRecord(rec.Values))
					if expectedKeys[idxPos][k] > 0 {
						expectedKeys[idxPos][k]--
						if expectedKeys[idxPos][k] == 0 {
							delete(expectedKeys[idxPos], k)
						}
					} else {
						var msg string
						if idx.Where != nil {
							msg = fmt.Sprintf("row %d surplus entry in partial index %s", actualCount, idx.Name)
						} else {
							msg = fmt.Sprintf("row %d missing from table for index %s", actualCount, idx.Name)
						}
						if !addProblem(msg) {
							break
						}
					}
				}

				if err := cur.Next(ctx); err != nil {
					indexWalkOK = false
					addProblem(fmt.Sprintf("Page %d: index traversal failed at row %d: %v", idxRoot, actualCount, err))
					break
				}
			}
			cur.Close()

			if crossCheck && tableOK && indexWalkOK && len(problems) < maxErrors {
				for range expectedKeys[idxPos] {
					if !addProblem(fmt.Sprintf("row missing from index %s", idx.Name)) {
						break
					}
				}
				if actualCount != expectedCounts[idxPos] {
					addProblem(fmt.Sprintf("wrong # of entries in index %s", idx.Name))
				}
			}
		}
	}

	// 3. Freelist consistency.
	if len(problems) < maxErrors && hdr.FreelistPages > 0 && hdr.FreelistTrunk != 0 {
		if _, err := pg.ReadPage(ctx, pager.PageNo(hdr.FreelistTrunk)); err != nil {
			addProblem(fmt.Sprintf("unable to read freelist trunk page %d", hdr.FreelistTrunk))
		}
	}

	return problems
}

func checkTableTree(ctx context.Context, pg pager.Pager, root pager.PageNo, name string, addProblem func(string) bool) {
	cur := btree.NewTableCursor(pg, root)
	defer cur.Close()
	if err := cur.First(ctx); err != nil {
		addProblem(fmt.Sprintf("Page %d: btree open failed: %v", root, err))
		return
	}
	hasPrev := false
	var prevRowID int64
	count := 0
	for cur.Valid() {
		count++
		rid := cur.RowID()
		if hasPrev && prevRowID >= rid {
			if !addProblem(fmt.Sprintf("rowid %d out of order in table %s", rid, name)) {
				return
			}
		}
		prevRowID = rid
		hasPrev = true
		if err := cur.Next(ctx); err != nil {
			addProblem(fmt.Sprintf("Page %d: btree traversal failed at row %d: %v", root, count, err))
			return
		}
	}
}

func recordExpectedIndexKeys(tbl *analyzer.Table, rowVals []format.Value, rowID int64, eval *EvalContext, expectedKeys []map[string]int, expectedCounts []int, addProblem func(string) bool) {
	for i, idx := range tbl.Indexes {
		if idx.RootPage == 0 {
			continue
		}
		includes, err := indexIncludesRow(tbl, idx, rowVals, eval)
		if err != nil || !includes {
			continue
		}
		keyBytes, err := buildIndexKeyRecord(tbl, idx, rowVals, rowID, eval)
		if err != nil {
			addProblem(fmt.Sprintf("index %s key evaluation failed on table %s row %d: %v", idx.Name, tbl.Name, rowID, err))
			continue
		}
		expectedKeys[i][string(keyBytes)]++
		expectedCounts[i]++
	}
}

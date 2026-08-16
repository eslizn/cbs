package conformance_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_RTree runs the persistent R-Tree surface
// differentially against the official SQLite build: shadow-table DDL,
// mutation (explicit/NULL ids, OR IGNORE/REPLACE), geometry and unique
// constraints, planner-scanned range/equality queries, transaction
// recovery, and reopen interoperability.
func TestReferenceTracer_RTree(t *testing.T) {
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
	refPath := filepath.Join(dir, "reference.db")
	cbsPath := filepath.Join(dir, "cbs.db")
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refPath, Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "rwc"})

	// Shadow-table schema rows match the reference (rootpage excluded:
	// page allocation order is an implementation detail).
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "CREATE VIRTUAL TABLE boxes USING rtree(id, x1, x2, y1, y2)"})
	compareSuccessOrError(t, ctx, "rtree.shadow_schema", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT name, sql FROM sqlite_schema WHERE name LIKE 'boxes\\_%' ESCAPE '\\' ORDER BY name"})

	// Bulk inserts with explicit ids.
	for _, id := range []int{1, 2, 3, 4, 5} {
		sql := fmt.Sprintf("INSERT INTO boxes VALUES (%d, 0.0, 10.0, 0.0, 10.0)", id)
		mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: sql})
		mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: sql})
	}
	compareSuccessOrError(t, ctx, "rtree.explicit_ids", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id, x1, x2, y1, y2 FROM boxes ORDER BY id"})

	// NULL and omitted ids auto-assign max(rowid)+1.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (NULL, -5.5, 5.5, -1.25, 3.75)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (NULL, -5.5, 5.5, -1.25, 3.75)"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes(x1,x2,y1,y2) VALUES (0.0, 1.0, 0.0, 1.0)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes(x1,x2,y1,y2) VALUES (0.0, 1.0, 0.0, 1.0)"})
	compareSuccessOrError(t, ctx, "rtree.auto_ids", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id FROM boxes ORDER BY id"})

	// NULL coordinates become 0.0; text ids parse via atoi ('9abc' -> 9,
	// past the auto-assigned ids 6 and 7 so the insert does not collide).
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES ('9abc', NULL, NULL, NULL, NULL)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES ('9abc', NULL, NULL, NULL, NULL)"})
	compareSuccessOrError(t, ctx, "rtree.null_coords", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id, x1, x2, y1, y2 FROM boxes WHERE id = 9"})

	// Range and equality scans (planner pruning + residual filter).
	compareSuccessOrError(t, ctx, "rtree.range", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id FROM boxes WHERE x1 >= 0 AND x2 <= 11 ORDER BY id"})
	compareSuccessOrError(t, ctx, "rtree.range_disjoint", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id FROM boxes WHERE x1 >= 100 AND x2 <= 200 ORDER BY id"})
	compareSuccessOrError(t, ctx, "rtree.equality", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id FROM boxes WHERE id = 7"})

	// Constraint errors: geometry and unique violations agree.
	compareErrors(t, ctx, "rtree.error_geometry", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (9, 10.0, 1.0, 0.0, 1.0)"})
	compareErrors(t, ctx, "rtree.error_unique", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (1, 1.0, 2.0, 3.0, 4.0)"})

	// OR IGNORE skips the duplicate; OR REPLACE replaces it.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT OR IGNORE INTO boxes VALUES (1, 1.0, 2.0, 3.0, 4.0)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT OR IGNORE INTO boxes VALUES (1, 1.0, 2.0, 3.0, 4.0)"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT OR REPLACE INTO boxes VALUES (1, 1.0, 2.0, 3.0, 4.0)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT OR REPLACE INTO boxes VALUES (1, 1.0, 2.0, 3.0, 4.0)"})
	compareSuccessOrError(t, ctx, "rtree.after_replace", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id, x1, x2 FROM boxes ORDER BY id"})

	// UPDATE (coordinates and id changes) and DELETE.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "UPDATE boxes SET x2 = 999.0 WHERE id = 2"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "UPDATE boxes SET x2 = 999.0 WHERE id = 2"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "UPDATE boxes SET id = 20 WHERE id = 3"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "UPDATE boxes SET id = 20 WHERE id = 3"})
	compareErrors(t, ctx, "rtree.error_update_geometry", referenceClient, cbsClient,
		protocol.Request{Op: "exec", SQL: "UPDATE boxes SET x1 = 50.0 WHERE id = 1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DELETE FROM boxes WHERE id = 4"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DELETE FROM boxes WHERE id = 4"})
	compareSuccessOrError(t, ctx, "rtree.after_update_delete", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id, x1, x2 FROM boxes ORDER BY id"})

	// Transaction recovery: a rolled-back insert/delete leaves the tree
	// unchanged on both engines.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "BEGIN"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "BEGIN"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (100, 1.0, 2.0, 3.0, 4.0)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (100, 1.0, 2.0, 3.0, 4.0)"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "SAVEPOINT sp1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "SAVEPOINT sp1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DELETE FROM boxes WHERE id = 1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DELETE FROM boxes WHERE id = 1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ROLLBACK TO sp1"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ROLLBACK TO sp1"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ROLLBACK"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ROLLBACK"})
	compareSuccessOrError(t, ctx, "rtree.after_rollback", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id FROM boxes ORDER BY id"})

	// Reopen: both engines persist the tree to their files and produce
	// identical reads afterwards.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: refPath, Mode: "rw"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "rw"})
	compareSuccessOrError(t, ctx, "rtree.reopen_rows", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id, x1, x2, y1, y2 FROM boxes ORDER BY id"})
	compareSuccessOrError(t, ctx, "rtree.reopen_range", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id FROM boxes WHERE x1 >= 0 AND x2 <= 11 ORDER BY id"})
	compareSuccessOrError(t, ctx, "rtree.reopen_shadow", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT count(*) FROM sqlite_schema WHERE name LIKE 'boxes\\_%' ESCAPE '\\'"})

	// Mutations after reopen persist on both engines.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (200, 5.0, 6.0, 7.0, 8.0)"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO boxes VALUES (200, 5.0, 6.0, 7.0, 8.0)"})
	compareSuccessOrError(t, ctx, "rtree.reopen_mutate", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT id FROM boxes WHERE x1 >= 5 AND x2 <= 6 ORDER BY id"})

	// RENAME and DROP.
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "ALTER TABLE boxes RENAME TO boxes2"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "ALTER TABLE boxes RENAME TO boxes2"})
	compareSuccessOrError(t, ctx, "rtree.rename_shadow", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT name FROM sqlite_schema WHERE name LIKE 'boxes%' ORDER BY name"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "exec", SQL: "DROP TABLE boxes2"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "exec", SQL: "DROP TABLE boxes2"})
	compareSuccessOrError(t, ctx, "rtree.drop_cleanup", referenceClient, cbsClient,
		protocol.Request{Op: "query", SQL: "SELECT count(*) FROM sqlite_schema WHERE name LIKE 'boxes%'"})
}

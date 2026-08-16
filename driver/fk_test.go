package driver_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// M7.3: Foreign Key constraint enforcement.

func TestDriver_FK_ColumnLevel_References(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys = ON"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO parent VALUES (1, 'p1')"))
	// Valid FK reference — should succeed.
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (1, 1)"))
	// Invalid FK reference — should fail.
	require.Error(t, exec0(db, ctx, "INSERT INTO child VALUES (2, 999)"))
}

func TestDriver_FK_TableLevel_ForeignKey(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys = ON"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER, FOREIGN KEY (pid) REFERENCES parent(id))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO parent VALUES (1)"))
	// Valid FK — succeed.
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (1, 1)"))
	// Invalid FK — fail.
	require.Error(t, exec0(db, ctx, "INSERT INTO child VALUES (2, 2)"))
}

func TestDriver_FK_DeleteCascade(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys = ON"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id) ON DELETE CASCADE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO parent VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (1, 1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (2, 1)"))

	// Delete parent — cascade deletes both child rows.
	require.NoError(t, exec0(db, ctx, "DELETE FROM parent WHERE id=1"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM child").Scan(&n))
	require.Equal(t, int64(0), n)
}

func TestDriver_FK_CascadeDeleteMaintainsChildIndexes(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES p(id) ON DELETE CASCADE, v TEXT UNIQUE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1),(2)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1,1,'reusable')"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM p WHERE id=1"))
	// Deleting the child through CASCADE must also remove its unique index key.
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(2,2,'reusable')"))
}

func TestDriver_FK_DeleteRestrict(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys = ON"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id) ON DELETE RESTRICT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO parent VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (1, 1)"))
	// Delete should fail due to RESTRICT.
	require.Error(t, exec0(db, ctx, "DELETE FROM parent WHERE id=1"))
}

func TestDriver_FK_SetNull(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys = ON"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id) ON DELETE SET NULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO parent VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (1, 1)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM parent WHERE id=1"))

	// Child row still exists, pid should be NULL.
	var pid sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pid FROM child WHERE id=1").Scan(&pid))
	require.False(t, pid.Valid)
}

func TestDriver_FK_SetDefaultMaintainsIndexes(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys = ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER DEFAULT NULL REFERENCES parent(id) ON DELETE SET DEFAULT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX child_pid ON child(pid)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO parent VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (1, 1)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM parent WHERE id=1"))
	var pid sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pid FROM child WHERE id=1").Scan(&pid))
	require.False(t, pid.Valid)
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM child WHERE pid=1").Scan(&count))
	require.Zero(t, count)
}

func TestDriver_FK_UpdateCascadeAndRestrict(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys = ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE cascade_child(pid INTEGER REFERENCES p(id) ON UPDATE CASCADE)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE restrict_child(pid INTEGER REFERENCES p(id) ON UPDATE RESTRICT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO cascade_child VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "UPDATE p SET id=2"))
	var pid int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pid FROM cascade_child").Scan(&pid))
	require.Equal(t, int64(2), pid)
	require.NoError(t, exec0(db, ctx, "INSERT INTO restrict_child VALUES(2)"))
	require.Error(t, exec0(db, ctx, "UPDATE p SET id=3"))
}

func TestDriver_FK_UpdateCascadePropagatesThroughChain(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(id INTEGER PRIMARY KEY REFERENCES p(id) ON UPDATE CASCADE)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE g(pid INTEGER REFERENCES c(id) ON UPDATE CASCADE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO g VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "UPDATE p SET id=2"))
	var value int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pid FROM g").Scan(&value))
	require.Equal(t, int64(2), value)
}

func TestDriver_FK_SetNullPropagatesToChildConstraints(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES p(id) ON DELETE SET NULL)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE g(cid INTEGER NOT NULL REFERENCES c(id))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1,1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO g VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM p"))
	var pid sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pid FROM c").Scan(&pid))
	require.False(t, pid.Valid)
}

func TestDriver_FK_SetNullRespectsNotNull(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER NOT NULL REFERENCES p(id) ON DELETE SET NULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.Error(t, exec0(db, ctx, "DELETE FROM p"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM p").Scan(&count))
	require.Equal(t, int64(1), count)
}

func TestDriver_FK_SetDefaultMustLeaveValidReference(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER DEFAULT 99 REFERENCES p(id) ON DELETE SET DEFAULT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.Error(t, exec0(db, ctx, "DELETE FROM p"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM p").Scan(&count))
	require.Equal(t, int64(1), count)
}

func TestDriver_FK_CompositeMatchSimpleAndDefaultDisabled(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(a INTEGER, b INTEGER, PRIMARY KEY(a,b))"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(x INTEGER, y INTEGER, FOREIGN KEY(x,y) REFERENCES p(a,b))"))
	// foreign_keys defaults OFF and is connection-local.
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(9,9)"))
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1,2)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1,2)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO c VALUES(1,3)"))
	// MATCH SIMPLE accepts a partially-null composite child key.
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(NULL,3)"))
}

func TestDriver_FK_ParentKeyMustBeUnique(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(v INTEGER REFERENCES p(v))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	// A parent key must be a PRIMARY KEY or UNIQUE key. Having a matching
	// row alone does not make the reference valid.
	require.Error(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
}

func TestDriver_FK_ParentUniqueKeyMustUseDeclaredCollation(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(k TEXT COLLATE NOCASE)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX p_k ON p(k COLLATE BINARY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(k TEXT REFERENCES p(k))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES('Alpha')"))
	// The BINARY unique index is not a valid parent key for a NOCASE column.
	require.Error(t, exec0(db, ctx, "INSERT INTO c VALUES('Alpha')"))
}

func TestDriver_FK_SetNullMaintainsSecondaryIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES p(id) ON DELETE SET NULL)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX c_pid ON c(pid)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1,1)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM p"))
	var pid sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pid FROM c").Scan(&pid))
	require.False(t, pid.Valid)
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM c WHERE pid=1").Scan(&count))
	require.Zero(t, count)
}

func TestDriver_FKCascadeMaintainsPartialChildIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(id INTEGER PRIMARY KEY, pid INTEGER REFERENCES parent(id) ON DELETE CASCADE, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX child_v_positive ON child(v) WHERE v > 0"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO parent VALUES (1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (1, 1, 9)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM parent WHERE id = 1"))
	// The cascaded row's partial-index entry must be gone.
	require.NoError(t, exec0(db, ctx, "INSERT INTO child(id, pid, v) VALUES (2, NULL, 9)"))
}

func TestDriver_FK_ActionsUseParentCollation(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(k TEXT COLLATE NOCASE PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(k TEXT REFERENCES p(k) ON DELETE CASCADE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES('Parent')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES('parent')"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM p"))
	var count int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM c").Scan(&count))
	require.Zero(t, count)
}

func TestDriver_FK_UpdateActionsUseParentCollation(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(k TEXT COLLATE NOCASE PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(k TEXT REFERENCES p(k) ON UPDATE CASCADE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES('Parent')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES('parent')"))
	require.NoError(t, exec0(db, ctx, "UPDATE p SET k='Next'"))
	var key string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT k FROM c").Scan(&key))
	require.Equal(t, "Next", key)
}

func TestDriver_DeferredForeignKeyCheckedAtCommit(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)"))

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO c VALUES(7)")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO p VALUES(7)")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	tx, err = db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO c VALUES(8)")
	require.NoError(t, err)
	require.Error(t, tx.Commit())
}

func TestDriver_DeferredForeignKeyDefersParentNoAction(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	// A deferred NO ACTION constraint permits a temporarily orphaned child.
	_, err = tx.ExecContext(ctx, "DELETE FROM p WHERE id=1")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO p VALUES(1)")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

func TestDriver_DeferredForeignKeyDoesNotDeferRestrict(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "DELETE FROM p WHERE id=1")
	require.Error(t, err)
	require.NoError(t, tx.Rollback())
}

func TestDriver_DeferForeignKeysPragma(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id))"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO c VALUES(4)")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO p VALUES(4)")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

func TestDriver_PragmaForeignKeyList(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(a INTEGER, b INTEGER, PRIMARY KEY(a,b))"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(x INTEGER, y INTEGER, FOREIGN KEY(x,y) REFERENCES p(a,b) ON DELETE SET DEFAULT ON UPDATE CASCADE)"))
	rows, err := db.Query("PRAGMA foreign_key_list(c)")
	require.NoError(t, err)
	defer rows.Close()
	var got int
	for rows.Next() {
		var id, seq int64
		var table, from, to, update, deleteAction, match string
		require.NoError(t, rows.Scan(&id, &seq, &table, &from, &to, &update, &deleteAction, &match))
		require.Equal(t, "p", table)
		require.Equal(t, "CASCADE", update)
		require.Equal(t, "SET DEFAULT", deleteAction)
		got++
	}
	require.Equal(t, 2, got)
}

func TestDriver_PragmaForeignKeyListNormalizesMatchSimple(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) MATCH SIMPLE)"))
	var id, seq int64
	var table, from, to, update, deleteAction, match string
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA foreign_key_list(c)").Scan(&id, &seq, &table, &from, &to, &update, &deleteAction, &match))
	require.Equal(t, "NONE", match)
}

func TestDriver_PragmaForeignKeyCheckMismatch(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	// A constraint whose parent table is missing is invisible to
	// foreign_key_check (SQLite reports no error and no rows).
	require.NoError(t, exec0(db, ctx, "CREATE TABLE orphan(x INTEGER REFERENCES nosuch)"))
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	require.NoError(t, err)
	require.False(t, rows.Next())
	rows.Close()
	// Referenced columns that are not a unique key produce a mismatch
	// error even when the child table is empty.
	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(pid INTEGER REFERENCES parent(b))"))
	err = db.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(new(any))
	require.Error(t, err)
	require.Contains(t, err.Error(), `foreign key mismatch - "child" referencing "parent"`)
}

func TestDriver_PragmaForeignKeyCheck(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(parent_id INTEGER REFERENCES parent(id))"))
	// Enforcement defaults to OFF, so this establishes a diagnostic-only
	// violation that foreign_key_check must still report.
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES (42)"))
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	var table string
	var rowid, fkid int64
	var parent string
	require.NoError(t, rows.Scan(&table, &rowid, &parent, &fkid))
	require.Equal(t, "child", table)
	require.Equal(t, int64(1), rowid)
	require.Equal(t, "parent", parent)
	require.Equal(t, int64(0), fkid)
	require.False(t, rows.Next())
}

func TestDriver_ForeignKeyPragmaIDsIgnoreOtherConstraintKinds(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx,
		"CREATE TABLE c(v INTEGER CHECK(v > 0), pid INTEGER, UNIQUE(v), FOREIGN KEY(pid) REFERENCES p(id))"))
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_list(c)")
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	var id, seq int64
	var table, from, to, update, deleteAction, match string
	require.NoError(t, rows.Scan(&id, &seq, &table, &from, &to, &update, &deleteAction, &match))
	require.Zero(t, id)
	require.Zero(t, seq)
	require.False(t, rows.Next())

	require.NoError(t, exec0(db, ctx, "INSERT INTO c(v,pid) VALUES(1,99)"))
	var fkid int64
	checkRows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	require.NoError(t, err)
	defer checkRows.Close()
	require.True(t, checkRows.Next())
	var child, parent string
	var rowid int64
	require.NoError(t, checkRows.Scan(&child, &rowid, &parent, &fkid))
	require.Zero(t, fkid)
}

func TestForeignKey_SelfReferentialCycle(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, parent INTEGER REFERENCES t(id))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,NULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,1)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(3,99)"))
	require.Error(t, exec0(db, ctx, "DELETE FROM t WHERE id=1"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE id=2"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE id=1"))
}

func TestForeignKey_ChildUpdateEnforced(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id))"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.Error(t, exec0(db, ctx, "UPDATE c SET pid=2"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(2)"))
	require.NoError(t, exec0(db, ctx, "UPDATE c SET pid=2"))
}

func TestForeignKey_ImplicitParentPK(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO c VALUES(2)"))
}

func TestForeignKey_NoActionImmediate(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) ON DELETE NO ACTION)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.Error(t, exec0(db, ctx, "DELETE FROM p"))
}

func TestForeignKey_MatchFullParsedAsSimple(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(a INTEGER, b INTEGER, PRIMARY KEY(a,b))"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(x INTEGER, y INTEGER, FOREIGN KEY(x,y) REFERENCES p(a,b) MATCH FULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1,2)"))
	// SQLite parses MATCH FULL but enforces MATCH SIMPLE semantics.
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(NULL,3)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO c VALUES(1,3)"))
}

func TestForeignKey_ReplaceParentCascades(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) ON DELETE CASCADE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "REPLACE INTO p VALUES(1)"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM c").Scan(&n))
	require.Equal(t, int64(0), n)
}

func TestForeignKey_ReplaceParentRestrict(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) ON DELETE RESTRICT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.Error(t, exec0(db, ctx, "REPLACE INTO p VALUES(1)"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM p").Scan(&n))
	require.Equal(t, int64(1), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM c").Scan(&n))
	require.Equal(t, int64(1), n)
}

func TestForeignKey_ReplaceParentSetNull(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) ON DELETE SET NULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO p VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO c VALUES(1)"))
	require.NoError(t, exec0(db, ctx, "REPLACE INTO p VALUES(1)"))
	var pid sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pid FROM c").Scan(&pid))
	require.False(t, pid.Valid)
}

func TestForeignKey_SelfCascadeDelete(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, parent INTEGER REFERENCES t(id) ON DELETE CASCADE)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,NULL)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,1)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(3,2)"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t WHERE id=1"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n))
	require.Equal(t, int64(0), n)
}

func TestForeignKey_InitiallyImmediate(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) DEFERRABLE INITIALLY IMMEDIATE)"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO c VALUES(1)")
	require.Error(t, err)
	require.NoError(t, tx.Rollback())
}

func TestDeferredFK_CyclicInsert(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE a(id INTEGER PRIMARY KEY, b_id INTEGER REFERENCES b(id) DEFERRABLE INITIALLY DEFERRED)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE b(id INTEGER PRIMARY KEY, a_id INTEGER REFERENCES a(id) DEFERRABLE INITIALLY DEFERRED)"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO a VALUES(1,1)")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO b VALUES(1,1)")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

func TestDeferredFK_PragmaOverridesImmediateConstraint(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE p(id INTEGER PRIMARY KEY)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE c(pid INTEGER REFERENCES p(id) DEFERRABLE INITIALLY IMMEDIATE)"))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO c VALUES(1)")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO p VALUES(1)")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

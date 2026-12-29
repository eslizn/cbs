package driver_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// ---- RENAME TO: dependent object rewriting --------------------------------

func TestDriver_RenameTo_RewritesIndexViewTriggerFK(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE child(pid INTEGER REFERENCES parent(id))"))
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX parent_name ON parent(name)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW parent_view AS SELECT id, name FROM parent"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER parent_trig AFTER INSERT ON parent BEGIN UPDATE parent SET name='x' WHERE id=NEW.id; END"))

	require.NoError(t, exec0(db, ctx, "ALTER TABLE parent RENAME TO grandparent"))

	// Index still routes queries on the renamed table. The AFTER INSERT
	// trigger (rewritten by the rename) fires and rewrites name to 'x'.
	require.NoError(t, exec0(db, ctx, "INSERT INTO grandparent VALUES(1, 'a')"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM grandparent WHERE name='x'").Scan(&n))
	require.Equal(t, int64(1), n)

	// The view was rewritten and still resolves.
	var name string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT name FROM parent_view WHERE id=1").Scan(&name))
	require.Equal(t, "x", name)

	// The FK reference in child was rewritten: FK still enforces.
	require.NoError(t, exec0(db, ctx, "INSERT INTO child VALUES(1)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO child VALUES(99)"))

	// Reopen: all rewrites persist.
	require.NoError(t, db.Close())
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM grandparent WHERE name='x'").Scan(&n))
	require.Equal(t, int64(1), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT name FROM parent_view WHERE id=1").Scan(&name))
	require.Equal(t, "x", name)
}

func TestDriver_RenameTo_ConflictWithViewName(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW taken AS SELECT a FROM t"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE t RENAME TO taken"))
}

func TestDriver_RenameTo_UpdatesSqliteSequence(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE seq(id INTEGER PRIMARY KEY AUTOINCREMENT, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO seq(b) VALUES('x')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE seq RENAME TO seq2"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO seq2(b) VALUES('y')"))
	// AUTOINCREMENT continuity across the rename: the second insert gets
	// rowid 2, proving the sqlite_sequence entry survived the rename.
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT max(id) FROM seq2").Scan(&id))
	require.Equal(t, int64(2), id)
}

// ---- RENAME COLUMN: dependent object rewriting ----------------------------

func TestDriver_RenameColumn_RewritesIndexViewTriggerFK(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE par(id INTEGER PRIMARY KEY, v TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_b ON t(b)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX idx_bc ON t(b, c)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v_b AS SELECT b FROM t WHERE b IS NOT NULL"))
	require.NoError(t, exec0(db, ctx, "CREATE TRIGGER tr_b AFTER INSERT ON t BEGIN UPDATE t SET c=b WHERE a=NEW.a; END"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE fk_child(pid INTEGER REFERENCES par(id))"))
	require.NoError(t, exec0(db, ctx, "PRAGMA foreign_keys=ON"))

	require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME COLUMN b TO b2"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE par RENAME COLUMN id TO id2"))

	// Indexes keep working through the renamed column.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1, 'one', 'c1')"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE b2='one'").Scan(&n))
	require.Equal(t, int64(1), n)
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(2, 'one', 'c1')")) // UNIQUE(b2, c)

	// The view resolves the renamed column.
	var b string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT b2 FROM v_b WHERE b2='one'").Scan(&b))
	require.Equal(t, "one", b)

	// FK on the renamed parent column still enforces.
	require.NoError(t, exec0(db, ctx, "INSERT INTO par(id2, v) VALUES(1, 'v1')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO fk_child VALUES(1)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO fk_child VALUES(99)"))

	// Reopen: rewrites persist and the index works.
	require.NoError(t, db.Close())
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE b2='one'").Scan(&n))
	require.Equal(t, int64(1), n)
}

func TestDriver_RenameColumn_Errors(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c TEXT)"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE t RENAME COLUMN b TO c"))   // duplicate
	require.Error(t, exec0(db, ctx, "ALTER TABLE t RENAME COLUMN zz TO q"))  // missing
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME COLUMN b TO b")) // no-op
}

func TestDriver_RenameColumn_OtherTableColumnSameName(t *testing.T) {
	// A view joining two tables where only one column is renamed must not
	// corrupt the other table's reference.
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE l(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE r(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT l.a AS la, r.b AS rb FROM l JOIN r ON l.a=r.a"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE l RENAME COLUMN b TO b2"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO l VALUES(1,'x')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO r VALUES(1,'y')"))
	var rb string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT rb FROM v WHERE la=1").Scan(&rb))
	require.Equal(t, "y", rb)
}

// ---- DROP COLUMN ----------------------------------------------------------

func TestDriver_DropColumn_UnrelatedIndexSurvives(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT, c TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_c ON t(c)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'b','c')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP COLUMN a"))
	// Index on c still serves lookups after the ordinal shift.
	var c string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT c FROM t WHERE c='c'").Scan(&c))
	require.Equal(t, "c", c)
	// Reopen keeps both the rebuilt table and the index.
	require.NoError(t, db.Close())
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES('b2','c2')"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT c FROM t WHERE c='c2'").Scan(&c))
	require.Equal(t, "c2", c)
}

func TestDriver_DropColumn_Rejections(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE pk(a INTEGER PRIMARY KEY, b TEXT)"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE pk DROP COLUMN a"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE uq(a INTEGER, b TEXT UNIQUE)"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE uq DROP COLUMN b"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE comp(a TEXT, b TEXT, PRIMARY KEY(a, b))"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE comp DROP COLUMN a"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE ck(a INTEGER, b TEXT, CHECK(a != b))"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE ck DROP COLUMN a"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE gen(a INTEGER, b TEXT, g TEXT GENERATED ALWAYS AS (b||'x'))"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE gen DROP COLUMN b"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE fk(id INTEGER PRIMARY KEY, pid INTEGER, pname TEXT, FOREIGN KEY(pid, pname) REFERENCES parent(id, name))"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE fk DROP COLUMN pid"))

	require.NoError(t, exec0(db, ctx, "CREATE TABLE vt(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW vv AS SELECT b FROM vt"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE vt DROP COLUMN b"))
}

func TestDriver_DropColumn_SingleColumnFKRemoved(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE parent(id INTEGER PRIMARY KEY, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE fk(pid INTEGER REFERENCES parent(id), z TEXT)"))
	// SQLite drops the single-column FK constraint together with the column.
	require.NoError(t, exec0(db, ctx, "ALTER TABLE fk DROP COLUMN pid"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO fk(z) VALUES('zz')"))
}

func TestDriver_DropColumn_WithoutRowID(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE wr(a TEXT, b TEXT, c TEXT, PRIMARY KEY(a)) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO wr VALUES('k1','v1','w1')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE wr DROP COLUMN b"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO wr VALUES('k2','w2')"))
	var c string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT c FROM wr WHERE a='k1'").Scan(&c))
	require.Equal(t, "w1", c)
	require.Error(t, exec0(db, ctx, "SELECT b FROM wr"))
	// PK column cannot be dropped.
	require.Error(t, exec0(db, ctx, "ALTER TABLE wr DROP COLUMN a"))
	// Reopen.
	require.NoError(t, db.Close())
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM wr").Scan(&n))
	require.Equal(t, int64(2), n)
}

func TestDriver_DropColumn_AutoIncrementKeepsSequence(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE seq1(id INTEGER PRIMARY KEY AUTOINCREMENT, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO seq1(b) VALUES('x')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE seq1 DROP COLUMN b"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO seq1 DEFAULT VALUES"))
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT max(id) FROM seq1").Scan(&id))
	require.Equal(t, int64(2), id)
}

// ---- ADD COLUMN -----------------------------------------------------------

func TestDriver_AddColumn_DefaultBackfill(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(x INTEGER PRIMARY KEY, y TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'v')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN z TEXT DEFAULT 'dflt'"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN nn INTEGER NOT NULL DEFAULT 7"))
	// Existing rows read back the defaults like SQLite.
	var z string
	var nn int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT z, nn FROM t WHERE x=1").Scan(&z, &nn))
	require.Equal(t, "dflt", z)
	require.Equal(t, int64(7), nn)
	// New rows use explicit values.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,'v2','z2',9)"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT z, nn FROM t WHERE x=2").Scan(&z, &nn))
	require.Equal(t, "z2", z)
	require.Equal(t, int64(9), nn)
}

func TestDriver_AddColumn_WithoutRowIDBackfill(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE wr(a TEXT PRIMARY KEY, b TEXT) WITHOUT ROWID"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO wr VALUES('k','v')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE wr ADD COLUMN c TEXT DEFAULT 'd'"))
	var c string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT c FROM wr WHERE a='k'").Scan(&c))
	require.Equal(t, "d", c)
	require.NoError(t, exec0(db, ctx, "INSERT INTO wr VALUES('k2','v2','c2')"))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT c FROM wr WHERE a='k2'").Scan(&c))
	require.Equal(t, "c2", c)
}

func TestDriver_AddColumn_Rejections(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(x INTEGER PRIMARY KEY, y TEXT)"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN y TEXT"))             // duplicate
	require.Error(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN u TEXT UNIQUE"))      // UNIQUE
	require.Error(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN p TEXT PRIMARY KEY")) // PRIMARY KEY
	require.Error(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN n TEXT NOT NULL"))    // NOT NULL without default
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN n TEXT NOT NULL DEFAULT 'd'"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD COLUMN ch TEXT CHECK(ch != 'q')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'v','d','ok')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(2,'v','d','q')")) // CHECK enforced
}

// ---- SQLite 3.53 ADD/DROP CONSTRAINT --------------------------------------

func TestDriver_AddDropConstraint(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'ok')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD CONSTRAINT ck CHECK(b != 'bad')"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(2,'bad')")) // enforced
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP CONSTRAINT ck"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(3,'bad')")) // no longer enforced
}

func TestDriver_AddConstraint_Rejections(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'bad')"))
	// Existing row violates the new constraint.
	require.Error(t, exec0(db, ctx, "ALTER TABLE t ADD CONSTRAINT ck CHECK(b != 'bad')"))
	require.NoError(t, exec0(db, ctx, "DELETE FROM t"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD CONSTRAINT ck CHECK(b != 'bad')"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE t ADD CONSTRAINT ck CHECK(b != 'x')")) // duplicate name
	require.Error(t, exec0(db, ctx, "ALTER TABLE t ADD CONSTRAINT ck2 CHECK(zz > 0)"))  // unknown column
	require.Error(t, exec0(db, ctx, "ALTER TABLE t DROP CONSTRAINT nope"))              // missing
}

func TestDriver_DropConstraint_ColumnLevelNamedCheck(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER CONSTRAINT ca CHECK(a>0), b TEXT)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(0,'x')")) // ca enforced
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP CONSTRAINT ca"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(0,'x')")) // no longer enforced
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD CONSTRAINT ca CHECK(a>-1)"))
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(-2,'x')")) // re-added and enforced
}

func TestDriver_AddDropConstraint_PersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ck.db")
	dsn := path + "?mode=rwc"
	ctx := context.Background()

	{
		db, _ := sql.Open("sqlite", dsn)
		require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER, b TEXT)"))
		require.NoError(t, exec0(db, ctx, "ALTER TABLE t ADD CONSTRAINT ck CHECK(b != 'bad')"))
		require.NoError(t, db.Close())
	}
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	require.Error(t, exec0(db, ctx, "INSERT INTO t VALUES(1,'bad')"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t DROP CONSTRAINT ck"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES(2,'bad')"))
}

// ---- misc -----------------------------------------------------------------

func TestDriver_AlterErrors_RenameNonExistent(t *testing.T) {
	db := openMutationDB(t)
	defer db.Close()
	ctx := context.Background()
	require.Error(t, exec0(db, ctx, "ALTER TABLE nope RENAME TO x"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE nope ADD COLUMN a INTEGER"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE nope DROP COLUMN a"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE nope DROP CONSTRAINT ck"))
	// Views cannot be altered.
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT 1"))
	require.Error(t, exec0(db, ctx, "ALTER TABLE v RENAME TO v2"))
}

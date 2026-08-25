package orm_test

// Raw DDL + trigger sweep part 2: UPDATE/DELETE/SELECT trigger bodies,
// INSTEAD OF triggers on views, ALTER TABLE schema rewrites, unistr,
// CAST variants and printf format specifiers, all through GORM Raw/Exec.

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGORM_RawTriggerBodyStatements covers trigger bodies whose statement
// is an UPDATE, DELETE or SELECT (INSERT bodies are covered by the first
// sweep), plus WHEN guards with RAISE(ABORT).
func TestGORM_RawTriggerBodyStatements(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.Exec("CREATE TABLE tsrc(id INTEGER PRIMARY KEY, v TEXT, n INTEGER)").Error)
	require.NoError(t, gdb.Exec("CREATE TABLE tdst(id INTEGER PRIMARY KEY, v TEXT, n INTEGER, upd TEXT)").Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_upd AFTER UPDATE ON tsrc
		BEGIN
			UPDATE tdst SET v = NEW.v, n = NEW.n, upd = 'u' WHERE id = OLD.id;
		END`).Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_del AFTER DELETE ON tsrc
		BEGIN
			DELETE FROM tdst WHERE id = OLD.id;
		END`).Error)
	require.NoError(t, gdb.Exec("INSERT INTO tsrc VALUES (1, 'a', 10)").Error)
	require.NoError(t, gdb.Exec("INSERT INTO tdst VALUES (1, 'a', 10, 'i')").Error)

	require.NoError(t, gdb.Exec("UPDATE tsrc SET v = 'b', n = 20 WHERE id = 1").Error)
	require.Equal(t, "b", gormStr(t, gdb, "SELECT v FROM tdst WHERE id = 1"))
	require.Equal(t, "u", gormStr(t, gdb, "SELECT upd FROM tdst WHERE id = 1"))
	require.NoError(t, gdb.Exec("DELETE FROM tsrc WHERE id = 1").Error)
	require.Equal(t, int64(0), gormInt(t, gdb, "SELECT count(*) FROM tdst"))

	// WHEN guard + RAISE(ABORT, message) rejects the offending update.
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_guard BEFORE UPDATE ON tsrc
		WHEN NEW.n < 0
		BEGIN SELECT RAISE(ABORT, 'negative n'); END`).Error)
	require.NoError(t, gdb.Exec("INSERT INTO tsrc VALUES (2, 'c', 5)").Error)
	require.Error(t, gdb.Exec("UPDATE tsrc SET n = -1 WHERE id = 2").Error)
	require.Equal(t, int64(5), gormInt(t, gdb, "SELECT n FROM tsrc WHERE id = 2"))

	// A trigger body with a plain SELECT is accepted and is a no-op.
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_sel AFTER INSERT ON tsrc
		BEGIN SELECT count(*) FROM tdst; END`).Error)
	require.NoError(t, gdb.Exec("INSERT INTO tsrc VALUES (3, 'd', 7)").Error)
	require.Equal(t, int64(3), gormInt(t, gdb, "SELECT id FROM tsrc WHERE v = 'd'"))
}

// TestGORM_RawInsteadOfTriggers covers INSTEAD OF triggers on views.
func TestGORM_RawInsteadOfTriggers(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.Exec("CREATE TABLE base(id INTEGER PRIMARY KEY, v TEXT)").Error)
	require.NoError(t, gdb.Exec("CREATE VIEW bv AS SELECT id, v FROM base").Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_io_i INSTEAD OF INSERT ON bv
		BEGIN INSERT INTO base(id, v) VALUES (NEW.id, NEW.v); END`).Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_io_u INSTEAD OF UPDATE ON bv
		BEGIN UPDATE base SET v = NEW.v WHERE id = OLD.id; END`).Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER trg_io_d INSTEAD OF DELETE ON bv
		BEGIN DELETE FROM base WHERE id = OLD.id; END`).Error)

	require.NoError(t, gdb.Exec("INSERT INTO bv VALUES (1, 'x')").Error)
	require.Equal(t, "x", gormStr(t, gdb, "SELECT v FROM base WHERE id = 1"))
	require.NoError(t, gdb.Exec("UPDATE bv SET v = 'y' WHERE id = 1").Error)
	require.Equal(t, "y", gormStr(t, gdb, "SELECT v FROM base WHERE id = 1"))
	require.NoError(t, gdb.Exec("DELETE FROM bv WHERE id = 1").Error)
	require.Equal(t, int64(0), gormInt(t, gdb, "SELECT count(*) FROM base"))
}

// TestGORM_RawAlterRenames covers the sqlite_schema SQL rewrites that ALTER
// TABLE RENAME applies to dependent indexes, views and triggers.
func TestGORM_RawAlterRenames(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.Exec("CREATE TABLE rt(id INTEGER PRIMARY KEY, v TEXT)").Error)
	require.NoError(t, gdb.Exec("CREATE INDEX rt_idx ON rt(v)").Error)
	require.NoError(t, gdb.Exec("CREATE VIEW rt_view AS SELECT id, v FROM rt").Error)
	require.NoError(t, gdb.Exec("CREATE TABLE rt_audit(v TEXT)").Error)
	require.NoError(t, gdb.Exec(`
		CREATE TRIGGER rt_trg AFTER INSERT ON rt
		BEGIN INSERT INTO rt_audit(v) VALUES (NEW.v); END`).Error)

	// RENAME TO rewrites the index, view and trigger SQL.
	require.NoError(t, gdb.Exec("ALTER TABLE rt RENAME TO rt2").Error)
	require.NoError(t, gdb.Exec("INSERT INTO rt2 VALUES (1, 'a')").Error)
	require.Equal(t, "a", gormStr(t, gdb, "SELECT v FROM rt_view"))
	require.Equal(t, "a", gormStr(t, gdb, "SELECT v FROM rt_audit"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT count(*) FROM rt2 WHERE v = 'a'"))
	require.Error(t, gdb.Exec("INSERT INTO rt VALUES (2, 'b')").Error)

	// RENAME COLUMN rewrites the view and trigger references too.
	require.NoError(t, gdb.Exec("ALTER TABLE rt2 RENAME COLUMN v TO w").Error)
	require.Equal(t, "a", gormStr(t, gdb, "SELECT w FROM rt_view"))
	require.NoError(t, gdb.Exec("INSERT INTO rt2 VALUES (2, 'c')").Error)
	require.Equal(t, "c", gormStr(t, gdb, "SELECT v FROM rt_audit"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT count(*) FROM rt2 WHERE w = 'c'"))
}

// TestGORM_RawUnistrAndCast covers unistr() escapes and CAST edge cases.
func TestGORM_RawUnistrAndCast(t *testing.T) {
	gdb := openGORM(t)

	require.Equal(t, "ü", gormStr(t, gdb, "SELECT unistr('\\00FC')"))
	require.Equal(t, "A", gormStr(t, gdb, "SELECT unistr('\\u0041')"))
	require.Equal(t, "😀", gormStr(t, gdb, "SELECT unistr('\\U0001F600')"))
	require.Equal(t, "\\", gormStr(t, gdb, "SELECT unistr('\\\\')"))
	require.Error(t, gdb.Raw("SELECT unistr('\\12')").Scan(&[]any{}).Error)

	// CAST with exponent notation and mixed text.
	require.Equal(t, "1500", gormStr(t, gdb, "SELECT CAST('1.5e3' AS REAL)"))
	require.Equal(t, "0.5", gormStr(t, gdb, "SELECT CAST('  +0.5e0  ' AS REAL)"))
	require.Equal(t, "123", gormStr(t, gdb, "SELECT CAST('123abc' AS REAL)"))
	require.Equal(t, "0", gormStr(t, gdb, "SELECT CAST('abc' AS REAL)"))
	require.Equal(t, "42", gormStr(t, gdb, "SELECT CAST(42.9 AS INTEGER)"))
	require.Equal(t, "42", gormStr(t, gdb, "SELECT CAST(42 AS REAL)"))
	require.Equal(t, "3", gormStr(t, gdb, "SELECT CAST(3.7 AS INTEGER)"))
	require.Equal(t, int64(1), gormInt(t, gdb, "SELECT CAST('1e2' AS INTEGER)"))
	require.Equal(t, "xyz", gormStr(t, gdb, "SELECT CAST(X'78797A' AS TEXT)"))
}

// TestGORM_RawPrintfFormats sweeps the printf format family: integer,
// float, exponent, generic, char, string, width/precision and flags.
func TestGORM_RawPrintfFormats(t *testing.T) {
	gdb := openGORM(t)

	require.Equal(t, "42", gormStr(t, gdb, "SELECT printf('%d', 42)"))
	require.Equal(t, "42", gormStr(t, gdb, "SELECT printf('%i', 42)"))
	require.Equal(t, "52", gormStr(t, gdb, "SELECT printf('%o', 42)"))
	require.Equal(t, "42", gormStr(t, gdb, "SELECT printf('%u', 42)"))
	require.Equal(t, "2a", gormStr(t, gdb, "SELECT printf('%x', 42)"))
	require.Equal(t, "2A", gormStr(t, gdb, "SELECT printf('%X', 42)"))
	require.Equal(t, "-42", gormStr(t, gdb, "SELECT printf('%d', -42)"))
	require.Equal(t, "+42", gormStr(t, gdb, "SELECT printf('%+d', 42)"))
	require.Equal(t, "0042", gormStr(t, gdb, "SELECT printf('%04d', 42)"))
	require.Equal(t, "42  |", gormStr(t, gdb, "SELECT printf('%-4d|', 42)"))
	require.Equal(t, "0x2a", gormStr(t, gdb, "SELECT printf('%#x', 42)"))

	require.Equal(t, "3.140000", gormStr(t, gdb, "SELECT printf('%f', 3.14)"))
	require.Equal(t, "3.14", gormStr(t, gdb, "SELECT printf('%.2f', 3.14159)"))
	require.Equal(t, "1.500000e+03", gormStr(t, gdb, "SELECT printf('%e', 1500.0)"))
	require.Equal(t, "123", gormStr(t, gdb, "SELECT printf('%g', 123.0)"))
	require.Equal(t, "1e-05", gormStr(t, gdb, "SELECT printf('%g', 0.00001)"))
	require.Equal(t, "1,234,567.89", gormStr(t, gdb, "SELECT printf('%,.2f', 1234567.891)"))
	require.Equal(t, "  3.14", gormStr(t, gdb, "SELECT printf('%6.2f', 3.14159)"))
	require.Equal(t, "Inf", gormStr(t, gdb, "SELECT printf('%f', 1e999)"))
	require.Equal(t, "A", gormStr(t, gdb, "SELECT printf('%c', 'ABC')"))
	require.Equal(t, "ab", gormStr(t, gdb, "SELECT printf('%.2s', 'abcd')"))
	require.Equal(t, "  ab", gormStr(t, gdb, "SELECT printf('%4s', 'ab')"))
	require.Equal(t, "ab  |", gormStr(t, gdb, "SELECT printf('%-4s|', 'ab')"))
	require.Equal(t, "100%", gormStr(t, gdb, "SELECT printf('100%%')"))
}

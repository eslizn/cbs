package driver_test

// Gap-closing battery tests (task 52) part 28: CAST/unistr/quote tails,
// datetime numeric modifiers, hash-join key-shape tails and aggregate
// value edges.

import (
	"testing"
)

func TestBattery28_CastUnistrQuote(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT CAST('-12' AS INTEGER)",
		"SELECT CAST('+12' AS INTEGER)",
		"SELECT CAST('- 12' AS INTEGER)",
		"SELECT CAST('  -12' AS INTEGER)",
		"SELECT CAST('12.0' AS REAL)",
		"SELECT CAST('-12.5' AS REAL)",
		"SELECT CAST('1e5' AS INTEGER)",
		"SELECT CAST('0x10' AS REAL)",
		"SELECT CAST(12.0 AS INTEGER)",
		"SELECT CAST(-12.7 AS INTEGER)",
		"SELECT CAST(x'31' AS INTEGER)",
		"SELECT CAST(x'31' AS TEXT)",
		"SELECT CAST(1 AS BLOB)",
		"SELECT CAST(1.5 AS BLOB)",
		"SELECT CAST(1 AS NUMERIC)",
		"SELECT CAST('1.5' AS NUMERIC)",
		"SELECT unistr('\\u0041')",
		"SELECT unistr('\\U0001F600')",
		"SELECT unistr('\\+000041')",
		"SELECT unistr('a\\\\b')",
		"SELECT unistr('plain')",
		"SELECT unistr('')",
		"SELECT unistr('\\u4E2D')",
	)
	batteryQErr(t, db, "SELECT unistr('\\uZZZZ')", "")
	batteryQErr(t, db, "SELECT unistr('\\uD800')", "")
	batteryQErr(t, db, "SELECT unistr('\\u123')", "")
	batteryQErr(t, db, "SELECT unistr('abc\\')", "")
	batteryScan(t, db,
		"SELECT quote(NULL)",
		"SELECT quote(x'00ff')",
		"SELECT quote('a' || char(1) || 'b')",
		"SELECT quote(1)",
		"SELECT quote(1.5)",
		"SELECT quote('simple')",
		"SELECT quote('it''s')",
	)
}

func TestBattery28_DatetimeNumericModifiers(t *testing.T) {
	db := batteryDB(t)
	batteryScan(t, db,
		"SELECT date('2000-01-01', '-2001-02-03')",
		"SELECT datetime('2000-01-01', '+2001-02-03 04:05:06')",
		"SELECT date('2000-01-01', '+2000-12-31')",
		"SELECT date('2000-01-01', '-2000-12-31')",
		"SELECT date('2000-01-01', '+12:34:56')",
		"SELECT date('2000-01-01', '-12:34:56')",
		"SELECT date('2000-01-01', '+12:34')",
		"SELECT date('2000-01-01', '+2.5 days')",
		"SELECT date('2000-01-01', '1.5 hours')",
		"SELECT date('2000-01-01', '-0.5 minutes')",
		"SELECT date('2000-01-01', '+0.5 seconds')",
		"SELECT date('2000-01-01', '+1 months')",
		"SELECT date('2000-01-01', '+1 years')",
		"SELECT datetime('2000-01-01 12:00:00', '+1.5 hours')",
		"SELECT date('2000-01-01', '+0000-00-00')",
		"SELECT date('2000-01-01', '-0001-00-00')",
	)
	batteryScan(t, db, "SELECT date('2000-01-01', '+abc')")
	batteryScan(t, db, "SELECT date('2000-01-01', '+1-2-3')")
}

func TestBattery28_HashJoinKeyShapes(t *testing.T) {
	db := batteryDB(t)
	batteryOK(t, db,
		"CREATE TABLE hj_a(x, v TEXT)",
		"CREATE TABLE hj_b(x, w TEXT)",
		"INSERT INTO hj_a VALUES (1, 'a1'), (2, 'a2'), ('text', 'a3'), (3, 'a4'), (4, 'a5')",
		"INSERT INTO hj_b VALUES (1, 'b1'), (2, 'b2'), ('text', 'b3'), (3, 'b4'), (5, 'b5')",
	)
	batteryVal(t, db, "SELECT count(*) FROM hj_a JOIN hj_b ON hj_a.x = hj_b.x", int64(4))
	// Float keys that are integral convert to the int fast path.
	batteryOK(t, db,
		"CREATE TABLE fj_a(x REAL)",
		"CREATE TABLE fj_b(x REAL)",
		"INSERT INTO fj_a VALUES (1.0), (2.0), (3.5), (NULL)",
		"INSERT INTO fj_b VALUES (1.0), (2.0), (3.5), (NULL), (6.0)",
	)
	batteryVal(t, db, "SELECT count(*) FROM fj_a JOIN fj_b ON fj_a.x = fj_b.x", int64(3))
	// Many rows to grow the value-block arena.
	batteryOK(t, db,
		"CREATE TABLE big_a(x INTEGER, y INTEGER, z TEXT)",
		"CREATE TABLE big_b(x INTEGER, y INTEGER, z TEXT)",
	)
	for i := 0; i < 300; i++ {
		batteryOK(t, db,
			"INSERT INTO big_a VALUES ("+itoa(i)+", "+itoa(i*2)+", 'row-"+itoa(i)+"')",
			"INSERT INTO big_b VALUES ("+itoa(i)+", "+itoa(i*2)+", 'row-"+itoa(i)+"')",
		)
	}
	batteryVal(t, db, "SELECT count(*) FROM big_a JOIN big_b ON big_a.x = big_b.x", int64(300))
	// Multi-column key join (string hash path).
	batteryVal(t, db, "SELECT count(*) FROM hj_a JOIN hj_b ON hj_a.x = hj_b.x AND hj_a.v = hj_b.w", int64(0))
}

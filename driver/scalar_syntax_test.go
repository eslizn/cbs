package driver_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestScalar_Length(t *testing.T) {
	db, ctx := setupScalarDB(t)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT length(name) FROM t WHERE id=1").Scan(&n))
	require.Equal(t, int64(5), n)
	var nn sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT length(NULL)").Scan(&nn))
	require.False(t, nn.Valid)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT octet_length('hé')").Scan(&n))
	require.Equal(t, int64(3), n)
}

func TestScalar_UpperLower(t *testing.T) {
	db, ctx := setupScalarDB(t)
	var u, l string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT upper(name), lower(name) FROM t WHERE id=1").Scan(&u, &l))
	require.Equal(t, "ALICE", u)
	require.Equal(t, "alice", l)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT upper('éa'), lower('ÉA')").Scan(&u, &l))
	require.Equal(t, "éA", u)
	require.Equal(t, "Éa", l)
}

func TestScalar_Abs(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT abs(-42)").Scan(&n))
	require.Equal(t, int64(42), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT abs(0)").Scan(&n))
	require.Equal(t, int64(0), n)
	require.Error(t, db.QueryRowContext(ctx, "SELECT abs(-9223372036854775808)").Scan(&n))
}

func TestScalar_Sign(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sign('-1.25')").Scan(&n))
	require.Equal(t, int64(-1), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sign(0.1)").Scan(&n))
	require.Equal(t, int64(1), n)
	var absent sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sign('not a number')").Scan(&absent))
	require.False(t, absent.Valid)
}

func TestScalar_Trim(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT trim('  hello  ')").Scan(&s))
	require.Equal(t, "hello", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT trim('xxhelloxx', 'x')").Scan(&s))
	require.Equal(t, "hello", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT trim(char(9)||' hello '||char(10))").Scan(&s))
	require.Equal(t, "\t hello \n", s)
}

func TestScalar_Round(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var f float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT round(3.14159, 2)").Scan(&f))
	require.InDelta(t, 3.14, f, 0.01)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT round('3.5')").Scan(&f))
	require.Equal(t, 4.0, f)
	var absent sql.NullFloat64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT round(3.14, NULL)").Scan(&absent))
	require.False(t, absent.Valid)
}

func TestScalar_MathBasics(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var ceil, ceiling, floor, pi float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT ceil(1.2), ceiling('-1.2'), floor('1.8'), pi()").Scan(&ceil, &ceiling, &floor, &pi))
	require.Equal(t, 2.0, ceil)
	require.Equal(t, -1.0, ceiling)
	require.Equal(t, 1.0, floor)
	require.InDelta(t, 3.141592653589793, pi, 1e-15)
	var absent sql.NullFloat64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT floor('not a number')").Scan(&absent))
	require.False(t, absent.Valid)
}

func TestScalar_MathUnary(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var sqrt, exp, ln, log10, log float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sqrt(9), exp(0), ln(exp(1)), log10(100), log(100)").Scan(&sqrt, &exp, &ln, &log10, &log))
	require.Equal(t, 3.0, sqrt)
	require.Equal(t, 1.0, exp)
	require.InDelta(t, 1.0, ln, 1e-12)
	require.Equal(t, 2.0, log10)
	require.Equal(t, 2.0, log)
	var absent sql.NullFloat64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sqrt(-1)").Scan(&absent))
	require.False(t, absent.Valid)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT ln(0)").Scan(&absent))
	require.False(t, absent.Valid)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT log2(8)").Scan(&log10))
	require.Equal(t, 3.0, log10)
}

func TestScalar_MathBinary(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var pow, power, log float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pow(2,3), power(2,3), log(2,8)").Scan(&pow, &power, &log))
	require.Equal(t, 8.0, pow)
	require.Equal(t, 8.0, power)
	require.Equal(t, 3.0, log)
	var absent sql.NullFloat64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT log(1,8)").Scan(&absent))
	require.False(t, absent.Valid)
}

func TestScalar_MathTrigonometry(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var radians, degrees, sin, cos, atan2 float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT radians(180), degrees(pi()), sin(0), cos(0), atan2(1,0)").Scan(&radians, &degrees, &sin, &cos, &atan2))
	require.InDelta(t, 3.141592653589793, radians, 1e-15)
	require.InDelta(t, 180.0, degrees, 1e-12)
	require.Equal(t, 0.0, sin)
	require.Equal(t, 1.0, cos)
	require.InDelta(t, 3.141592653589793/2, atan2, 1e-15)
	var absent sql.NullFloat64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT acos(2)").Scan(&absent))
	require.False(t, absent.Valid)
	var sinh, cosh, tanh float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sinh(0), cosh(0), tanh(0)").Scan(&sinh, &cosh, &tanh))
	require.Equal(t, 0.0, sinh)
	require.Equal(t, 1.0, cosh)
	require.Equal(t, 0.0, tanh)
	var asinh, acosh, atanh float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT asinh(0), acosh(1), atanh(0)").Scan(&asinh, &acosh, &atanh))
	require.Equal(t, 0.0, asinh)
	require.Equal(t, 0.0, acosh)
	require.Equal(t, 0.0, atanh)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT acosh(0)").Scan(&absent))
	require.False(t, absent.Valid)
}

func TestScalar_MathModTrunc(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var mod, trunc float64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT mod(-5,2), trunc(-3.14159)").Scan(&mod, &trunc))
	require.Equal(t, -1.0, mod)
	require.Equal(t, -3.0, trunc)
	var absent sql.NullFloat64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT mod(1,0)").Scan(&absent))
	require.False(t, absent.Valid)
	require.Error(t, db.QueryRowContext(ctx, "SELECT trunc(1,2)").Scan(&trunc))
}

func TestScalar_Likelihood(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var value int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT likelihood(7, 0.125)").Scan(&value))
	require.Equal(t, int64(7), value)
	var absent sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT likelihood(NULL, 0.5)").Scan(&absent))
	require.False(t, absent.Valid)
}

func TestScalar_Coalesce(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT coalesce(NULL, NULL, 42)").Scan(&n))
	require.Equal(t, int64(42), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT ifnull(NULL, 99)").Scan(&n))
	require.Equal(t, int64(99), n)
	// The malformed ESCAPE expression is not evaluated after a decisive
	// iif/coalesce branch has been chosen.
	require.NoError(t, db.QueryRowContext(ctx, "SELECT iif(1, 7, 'x' LIKE 'x' ESCAPE 'xx')").Scan(&n))
	require.Equal(t, int64(7), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT coalesce(8, 'x' LIKE 'x' ESCAPE 'xx')").Scan(&n))
	require.Equal(t, int64(8), n)
}

func TestScalar_IIFVariadicAndLazy(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var value sql.NullInt64

	// A two-argument call has an implicit NULL default.
	require.NoError(t, db.QueryRowContext(ctx, "SELECT iif(0, 7)").Scan(&value))
	require.False(t, value.Valid)
	// Later pairs and the default are evaluated only if needed.
	require.NoError(t, db.QueryRowContext(ctx, "SELECT iif(0, 1, 1, 9, 'x' LIKE 'x' ESCAPE 'xx')").Scan(&value))
	require.True(t, value.Valid)
	require.Equal(t, int64(9), value.Int64)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT if(0, 1, 0, 2, 11)").Scan(&value))
	require.True(t, value.Valid)
	require.Equal(t, int64(11), value.Int64)
}

func TestScalar_Instr(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT instr('hello world', 'world')").Scan(&n))
	require.Equal(t, int64(7), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT instr('hello', 'x')").Scan(&n))
	require.Equal(t, int64(0), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT instr('héllo', 'l')").Scan(&n))
	require.Equal(t, int64(3), n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT instr(x'00ff01', x'ff01')").Scan(&n))
	require.Equal(t, int64(2), n)
}

func TestScalar_Replace(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT replace('hello world', 'world', 'sql')").Scan(&s))
	require.Equal(t, "hello sql", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT hex(replace(x'00ff00',x'ff',x'aa'))").Scan(&s))
	require.Equal(t, "00AA00", s)
}

func TestScalar_Concat(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var value string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT concat('a', NULL, 'b')").Scan(&value))
	require.Equal(t, "ab", value)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT concat(NULL)").Scan(&value))
	require.Equal(t, "", value)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT concat_ws('-', 'a', NULL, 'b')").Scan(&value))
	require.Equal(t, "a-b", value)
	var nullable sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, "SELECT concat_ws(NULL, 'a')").Scan(&nullable))
	require.False(t, nullable.Valid)
}

func TestScalar_Hex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT hex('AB')").Scan(&s))
	require.Equal(t, "4142", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT hex(x'00ff')").Scan(&s))
	require.Equal(t, "00FF", s)
}

func TestScalar_Unhex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var b []byte
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unhex('4142')").Scan(&b))
	require.Equal(t, []byte("AB"), b)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unhex('41-42', '-')").Scan(&b))
	require.Equal(t, []byte("AB"), b)
	var absent []byte
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unhex('41-42')").Scan(&absent))
	require.Nil(t, absent)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unhex('f')").Scan(&absent))
	require.Nil(t, absent)
}

func TestScalar_Quote(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quote(NULL)").Scan(&s))
	require.Equal(t, "NULL", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quote(42)").Scan(&s))
	require.Equal(t, "42", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quote('it''s')").Scan(&s))
	require.Equal(t, "'it''s'", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quote(x'00ff')").Scan(&s))
	require.Equal(t, "X'00FF'", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT quote(1.0)").Scan(&s))
	require.Equal(t, "1.0", s)
}

func TestScalar_Typeof(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT typeof(42)").Scan(&s))
	require.Equal(t, "integer", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT typeof('hello')").Scan(&s))
	require.Equal(t, "text", s)
}

func TestScalar_Substr(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT substr('hello world', 1, 5)").Scan(&s))
	require.Equal(t, "hello", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT substr('hello', -2)").Scan(&s))
	require.Equal(t, "lo", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT substr('hello', 0, 3)").Scan(&s))
	require.Equal(t, "he", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT hex(substr(x'010203', 0, 3))").Scan(&s))
	require.Equal(t, "0102", s)
}

func TestScalar_Printf(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT printf('x=%d', 42)").Scan(&s))
	require.Equal(t, "x=42", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT format('x=%d', 42)").Scan(&s))
	require.Equal(t, "x=42", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT printf('%q', 'it''s')").Scan(&s))
	require.Equal(t, "it''s", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT printf('%d', NULL)").Scan(&s))
	require.Equal(t, "0", s)
}

func TestScalar_Cast(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT CAST('42' AS INTEGER)").Scan(&n))
	require.Equal(t, int64(42), n)
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT CAST(42 AS TEXT)").Scan(&s))
	require.Equal(t, "42", s)
}

func TestScalar_Unicode(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unicode('A')").Scan(&n))
	require.Equal(t, int64(65), n)
	var absent sql.NullInt64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unicode('')").Scan(&absent))
	require.False(t, absent.Valid)
}

func TestScalar_Unistr(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var value string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT unistr('A\0042\u0043\+000044\U00000045\\')`).Scan(&value))
	require.Equal(t, "ABCDE\\", value)
	var absent sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unistr(NULL)").Scan(&absent))
	require.False(t, absent.Valid)
	require.Error(t, db.QueryRowContext(ctx, `SELECT unistr('\12')`).Scan(&value))
}

func TestScalar_UnistrQuote(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var value string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unistr_quote('it''s')").Scan(&value))
	require.Equal(t, "'it''s'", value)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT unistr_quote(char(65,10,92,66))").Scan(&value))
	require.Equal(t, `unistr('A\u000a\\B')`, value)
}

func TestScalar_Char(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT char(65, 66, 67)").Scan(&s))
	require.Equal(t, "ABC", s)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT hex(char(65.9, '66', NULL))").Scan(&s))
	require.Equal(t, "414200", s)
}

func TestScalar_Zeroblob(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var b []byte
	require.NoError(t, db.QueryRowContext(ctx, "SELECT zeroblob(3)").Scan(&b))
	require.Equal(t, []byte{0, 0, 0}, b)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT zeroblob('3')").Scan(&b))
	require.Equal(t, []byte{0, 0, 0}, b)
}

func TestScalar_Randomblob(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var b []byte
	require.NoError(t, db.QueryRowContext(ctx, "SELECT randomblob(8)").Scan(&b))
	require.Len(t, b, 8)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT randomblob(0)").Scan(&b))
	require.Len(t, b, 1)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT randomblob('3')").Scan(&b))
	require.Len(t, b, 3)
}

func TestSyntax_CaseWhen(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (-1),(0),(5)"))
	rows, err := db.QueryContext(ctx, "SELECT CASE WHEN v<0 THEN 'neg' WHEN v=0 THEN 'zero' ELSE 'pos' END FROM t ORDER BY v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"neg"}, {"zero"}, {"pos"}}, got)
}

func TestSyntax_SimpleCaseNullDoesNotMatch(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var value string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT CASE NULL WHEN NULL THEN 'matched' ELSE 'other' END").Scan(&value))
	require.Equal(t, "other", value)
}

func TestSyntax_IsDistinctFrom(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var b bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 1 IS DISTINCT FROM 2").Scan(&b))
	require.True(t, b)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT NULL IS DISTINCT FROM NULL").Scan(&b))
	require.False(t, b)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 1 IS DISTINCT FROM NULL").Scan(&b))
	require.True(t, b)
}

func TestSyntax_IsTrueFalseUsesTruthiness(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var nullTrue, nullFalse, nonzeroTrue, zeroFalse, notTrue, notFalse bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT NULL IS TRUE, NULL IS FALSE, 2 IS TRUE, 0 IS FALSE, NULL IS NOT TRUE, NULL IS NOT FALSE").Scan(&nullTrue, &nullFalse, &nonzeroTrue, &zeroFalse, &notTrue, &notFalse))
	require.False(t, nullTrue)
	require.False(t, nullFalse)
	require.True(t, nonzeroTrue)
	require.True(t, zeroFalse)
	require.True(t, notTrue)
	require.True(t, notFalse)
}

func TestSyntax_BitShiftNegativeCountsReverseDirection(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var leftNegative, rightNegative, leftLarge, rightLarge int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 8 << -1, 8 >> -1, 1 << 64, -1 >> 64").Scan(&leftNegative, &rightNegative, &leftLarge, &rightLarge))
	require.Equal(t, int64(4), leftNegative)
	require.Equal(t, int64(16), rightNegative)
	require.Equal(t, int64(0), leftLarge)
	require.Equal(t, int64(-1), rightLarge)
}

func TestSyntax_BetweenNullShortCircuitsFalse(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var between bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 0 BETWEEN NULL AND -1").Scan(&between))
	require.False(t, between)
	// No false comparison exists in the second expression, so it remains NULL.
	// Scan separately into a nullable value to preserve the distinction.
	var nullable sql.NullBool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 3 NOT BETWEEN 1 AND NULL").Scan(&nullable))
	require.False(t, nullable.Valid)
}

func TestSyntax_Glob(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var b bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'hello' GLOB 'h*o'").Scan(&b))
	require.True(t, b)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'Hello' GLOB 'hello'").Scan(&b))
	require.False(t, b)
}

func TestSyntax_Between(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var b bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 5 BETWEEN 1 AND 10").Scan(&b))
	require.True(t, b)
	_, err := db.ExecContext(ctx, "CREATE TABLE between_values(v INTEGER)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO between_values VALUES (1), (5), (11)")
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM between_values WHERE v BETWEEN 2 AND 10").Scan(&count))
	require.Equal(t, 1, count)
}

func TestSyntax_Like(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var b bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'hello' LIKE 'h%o'").Scan(&b))
	require.True(t, b)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'hello' NOT LIKE 'x%'").Scan(&b))
	require.True(t, b)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'é' LIKE 'É'").Scan(&b))
	require.False(t, b)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'a%b' LIKE 'a!%b' ESCAPE ?", "!").Scan(&b))
	require.True(t, b)
	err := db.QueryRowContext(ctx, "SELECT 'a%b' LIKE 'a!%b' ESCAPE ?", "!!").Scan(&b)
	require.Error(t, err)
	var nullable sql.NullBool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'a%b' LIKE 'a!%b' ESCAPE NULL").Scan(&nullable))
	require.False(t, nullable.Valid)
}

func TestSyntax_Concat(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var s string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'hello' || ' ' || 'world'").Scan(&s))
	require.Equal(t, "hello world", s)
}

func TestSyntax_Modulo(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 10 % 3").Scan(&n))
	require.Equal(t, int64(1), n)
}

func TestSyntax_DefaultValue(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER, name TEXT DEFAULT 'anon')"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t(id) VALUES (1)"))
	var name string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT name FROM t WHERE id=1").Scan(&name))
	require.Equal(t, "anon", name)
}

func TestSyntax_NullsFirst(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (2),(NULL),(1)"))
	rows, err := db.QueryContext(ctx, "SELECT v FROM t ORDER BY v NULLS FIRST")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"<NULL>"}, {"1"}, {"2"}}, got)
}

func setupScalarDB(t *testing.T) (*sql.DB, context.Context) {
	dsn, _ := rwDSN(t)
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER, name TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'Alice'), (2, 'BOB'), (3, ' spaced ')"))
	return db, ctx
}

func TestDml_ReturningInsert(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER, s TEXT)"))
	rows, err := db.QueryContext(ctx, "INSERT INTO t VALUES (42, 'hello') RETURNING v, s")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"42", "hello"}}, got)
}

func TestDml_Upsert_UniqueColumn(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER UNIQUE, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 10)"))
	_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (1, 99) ON CONFLICT(id) DO UPDATE SET v = 99")
	require.NoError(t, err)
	var v int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v FROM t WHERE id=1").Scan(&v))
	require.Equal(t, int64(99), v)
}

func TestDml_Upsert_UniqueIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "CREATE UNIQUE INDEX idx_id ON t(id)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 10)"))
	_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (1, 99) ON CONFLICT(id) DO UPDATE SET v = 99")
	require.NoError(t, err)
	var v int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v FROM t WHERE id=1").Scan(&v))
	require.Equal(t, int64(99), v)
}

func TestDml_InsertSelect(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE src(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO src VALUES (1),(2),(3)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE dst(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO dst SELECT v FROM src WHERE v > 1"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dst").Scan(&n))
	require.Equal(t, int64(2), n)
}

func TestDdl_AlterRename(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(a INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1),(2)"))
	require.NoError(t, exec0(db, ctx, "ALTER TABLE t RENAME TO t2"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t2").Scan(&n))
	require.Equal(t, int64(2), n)
}

func TestDdl_CreateView(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1),(2),(3)"))
	require.NoError(t, exec0(db, ctx, "CREATE VIEW v AS SELECT v FROM t WHERE v > 1"))
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM v").Scan(&n))
	require.Equal(t, int64(2), n)
}

func TestDml_ReturningUpdate(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER, s TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'a'), (2, 'b'), (3, 'c')"))
	rows, err := db.QueryContext(ctx, "UPDATE t SET v = v * 10 WHERE v > 1 RETURNING v, s")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"20", "b"}, {"30", "c"}}, got)
}

func TestDml_ReturningDelete(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER, s TEXT)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'a'), (2, 'b'), (3, 'c')"))
	rows, err := db.QueryContext(ctx, "DELETE FROM t WHERE v > 1 RETURNING v, s")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"2", "b"}, {"3", "c"}}, got)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n))
	require.Equal(t, int64(1), n)
}

func TestDml_InsertSelectReturning(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE src(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO src VALUES (1),(2),(3)"))
	require.NoError(t, exec0(db, ctx, "CREATE TABLE dst(v INTEGER)"))
	rows, err := db.QueryContext(ctx, "INSERT INTO dst SELECT v FROM src WHERE v > 1 RETURNING v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"2"}, {"3"}}, got)
}

func TestDml_ReturningUpdateAll(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1),(2),(3)"))
	// UPDATE without WHERE → all rows
	rows, err := db.QueryContext(ctx, "UPDATE t SET v = v * 10 RETURNING v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"10"}, {"20"}, {"30"}}, got)
}

func TestDml_ReturningDeleteAll(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1),(2),(3)"))
	// DELETE without WHERE → all rows
	rows, err := db.QueryContext(ctx, "DELETE FROM t RETURNING v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1"}, {"2"}, {"3"}}, got)
	var n int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n))
	require.Equal(t, int64(0), n)
}

func TestDml_MultiRowInsertReturning(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(v INTEGER, s TEXT)"))
	rows, err := db.QueryContext(ctx, "INSERT INTO t VALUES (1,'a'), (2,'b'), (3,'c') RETURNING v, s")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1", "a"}, {"2", "b"}, {"3", "c"}}, got)
}

func TestDml_Upsert_ExcludedRef(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER UNIQUE, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 10)"))
	_, err := db.ExecContext(ctx, "INSERT INTO t VALUES (1, 99) ON CONFLICT(id) DO UPDATE SET v = excluded.v + 1")
	require.NoError(t, err)
	var v int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v FROM t WHERE id=1").Scan(&v))
	require.Equal(t, int64(100), v)
}

// TestDml_ReturningWithWhere exercises the shared scanTableRowsWithFilter
// backbone: DELETE/UPDATE RETURNING with a WHERE clause must only return
// rows that matched the predicate (not all rows in the table).
func TestDml_ReturningWithWhere(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER, v TEXT)"))

	// Populate 5 rows: id=1..5, v='keep'/'del'/'keep'/'del'/'keep'.
	for i := 1; i <= 5; i++ {
		s := "keep"
		if i%2 == 0 {
			s = "del"
		}
		require.NoError(t, exec0(db, ctx, fmt.Sprintf("INSERT INTO t VALUES (%d,'%s')", i, s)))
	}

	// DELETE RETURNING with WHERE: only even rows should be returned.
	rows, err := db.QueryContext(ctx, "DELETE FROM t WHERE v='del' RETURNING id, v")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	// Two rows deleted (id=2,4).
	require.Equal(t, [][]string{{"2", "del"}, {"4", "del"}}, got)

	// Verify remaining rows: id=1,3,5.
	var ids []int64
	r, err := db.QueryContext(ctx, "SELECT id FROM t ORDER BY id")
	require.NoError(t, err)
	defer r.Close()
	for r.Next() {
		var id int64
		require.NoError(t, r.Scan(&id))
		ids = append(ids, id)
	}
	require.Equal(t, []int64{1, 3, 5}, ids)

	// UPDATE RETURNING with WHERE: only update keep rows.
	rows2, err := db.QueryContext(ctx, "UPDATE t SET v='updated' WHERE id=1 RETURNING id, v")
	require.NoError(t, err)
	defer rows2.Close()
	got2 := rowsToStrings(t, rows2)
	require.Equal(t, [][]string{{"1", "updated"}}, got2)

	// 0-row UPDATE / DELETE / INSERT ... RETURNING must return 0 rows (SQLite semantics).
	rows3, err := db.QueryContext(ctx, "UPDATE t SET v='x' WHERE id=99 RETURNING id")
	require.NoError(t, err)
	defer rows3.Close()
	got3 := rowsToStrings(t, rows3)
	require.Empty(t, got3)

	rows4, err := db.QueryContext(ctx, "DELETE FROM t WHERE id=99 RETURNING id")
	require.NoError(t, err)
	defer rows4.Close()
	require.Empty(t, rowsToStrings(t, rows4))

	rows5, err := db.QueryContext(ctx, "INSERT INTO t(id, v) SELECT id, v FROM t WHERE id=99 RETURNING id")
	require.NoError(t, err)
	defer rows5.Close()
	require.Empty(t, rowsToStrings(t, rows5))
}

// TestDml_ReturningNoWhere exercises DELETE/UPDATE RETURNING without WHERE,
// which must scan all rows (matchAll branch in scanTableRowsWithFilter).
func TestDml_ReturningNoWhere(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(x INTEGER)"))

	// Insert 3 rows.
	for i := 1; i <= 3; i++ {
		require.NoError(t, exec0(db, ctx, fmt.Sprintf("INSERT INTO t VALUES (%d)", i)))
	}

	// DELETE all without WHERE — RETURNING must return every row.
	rows, err := db.QueryContext(ctx, "DELETE FROM t RETURNING x")
	require.NoError(t, err)
	defer rows.Close()
	got := rowsToStrings(t, rows)
	require.Equal(t, [][]string{{"1"}, {"2"}, {"3"}}, got)

	// INSERT new rows, then UPDATE all without WHERE.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (10)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (20)"))

	rows2, err := db.QueryContext(ctx, "UPDATE t SET x = x * 10 RETURNING x")
	require.NoError(t, err)
	defer rows2.Close()
	got2 := rowsToStrings(t, rows2)
	require.Equal(t, [][]string{{"100"}, {"200"}}, got2)
}

// TestDml_UpsertTypeCoercion verifies that UPSERT correctly handles type
// differences between inserted and existing values (M6.x fix).
func TestDml_UpsertTypeCoercion(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(k INTEGER UNIQUE, v INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 10)"))

	// UPDATE with literal string that coerces to integer.
	_, err := db.ExecContext(ctx,
		"INSERT INTO t VALUES (1, '99') ON CONFLICT(k) DO UPDATE SET v = excluded.v + 1")
	require.NoError(t, err)

	var v int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v FROM t WHERE k=1").Scan(&v))
	require.Equal(t, int64(100), v)
}

// TestDDL_CreateIndex verifies CREATE INDEX creates a secondary index on a
// fresh table. The index is usable for lookups after creation.
func TestDDL_CreateIndex(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT)"))

	// Creating an explicit index on v should succeed.
	require.NoError(t, exec0(db, ctx, "CREATE INDEX idx_t_v ON t(v)"))

	// After index creation, the table should still be queryable.
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (1, 'a'), (2, 'b')"))
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&count))
	require.Equal(t, 2, count)

	// The index is usable for lookups (the planner will use it).
	var v string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT v FROM t WHERE v='a'").Scan(&v))
	require.Equal(t, "a", v)
}

// TestDDL_DropTableCascade verifies that dropping a table also removes its
// metadata from the catalog, and subsequent references yield errors.
func TestDDL_DropTableCascade(t *testing.T) {
	dsn, _ := rwDSN(t)
	db, _ := sql.Open("sqlite", dsn)
	defer db.Close()
	ctx := context.Background()

	require.NoError(t, exec0(db, ctx, "CREATE TABLE t(x INTEGER)"))
	require.NoError(t, exec0(db, ctx, "INSERT INTO t VALUES (42)"))

	// Drop the table.
	require.NoError(t, exec0(db, ctx, "DROP TABLE t"))

	// After DROP, the table should not be queryable.
	_, err := db.QueryContext(ctx, "SELECT * FROM t")
	require.Error(t, err)
	require.Contains(t, err.Error(), "table not found")
}

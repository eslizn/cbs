package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_ScalarEdgeCases sweeps the formatting, numeric and
// control-flow scalar functions with edge-case arguments on both engines
// and requires identical results (values, storage classes and errors).
func TestReferenceTracer_ScalarEdgeCases(t *testing.T) {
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

	cases := []struct {
		id  string
		sql string
	}{
		// ---- printf / format formatting edge cases. ----
		{id: "printf.basic", sql: "SELECT printf('%d %i %u', -42, 42, -1)"},
		{id: "printf.float", sql: "SELECT printf('%f %e %g', 3.14159, 3.14159, 3.14159)"},
		{id: "printf.float_upper", sql: "SELECT printf('%F %E %G', 3.14159, 3.14159, 3.14159)"},
		{id: "printf.hex", sql: "SELECT printf('%x %X %o', 255, 255, 8)"},
		{id: "printf.char", sql: "SELECT printf('%c %c', 65, 9731)"},
		{id: "printf.string", sql: "SELECT printf('%s|%s', 'hello', NULL)"},
		{id: "printf.width", sql: "SELECT printf('[%5d][%-5d][%05d]', 42, 42, 42)"},
		{id: "printf.width_float", sql: "SELECT printf('[%8.2f][%-8.2f][%08.2f]', 3.14159, 3.14159, 3.14159)"},
		{id: "printf.star", sql: "SELECT printf('[%*d][%.*f]', 6, 42, 3, 2.71828)"},
		{id: "printf.precision_int", sql: "SELECT printf('[%.5d][%.0d]', 42, 42)"},
		{id: "printf.precision_str", sql: "SELECT printf('[%.3s][%.0s]', 'hello', 'hello')"},
		{id: "printf.percent", sql: "SELECT printf('100%% %d', 1)"},
		{id: "printf.blob", sql: "SELECT printf('%s', X'414243')"},
		{id: "printf.q", sql: "SELECT printf('%q', 'it''s')"},
		{id: "printf.quote", sql: "SELECT printf('%Q', 'it''s')"},
		{id: "printf.bad_spec", sql: "SELECT printf('%z', 1)"},
		{id: "printf.unknown", sql: "SELECT printf('abc %d def', 7)"},
		{id: "printf.no_args", sql: "SELECT printf('x')"},
		{id: "printf.extra_args", sql: "SELECT printf('%d', 1, 2, 3)"},
		{id: "printf.missing_arg", sql: "SELECT printf('%d %d', 1)"},
		{id: "printf.int_overflow", sql: "SELECT printf('%d', 9223372036854775807)"},
		{id: "printf.neg_zero", sql: "SELECT printf('%d %f', 0.0, -0.0)"},
		{id: "printf.inf_nan", sql: "SELECT printf('%f %f', 1e308 * 10, 0.0/0.0)"},
		{id: "printf.g_small", sql: "SELECT printf('%g', 0.0001)"},
		{id: "printf.g_big", sql: "SELECT printf('%g', 12345678901234567890.0)"},
		{id: "format.alias", sql: "SELECT format('%s-%d', 'k', 9)"},
		{id: "format.null_ws", sql: "SELECT format('%s', NULL)"},

		// ---- quote / hex / unhex. ----
		{id: "quote.string", sql: "SELECT quote('it''s a \"test\"')"},
		{id: "quote.null", sql: "SELECT quote(NULL)"},
		{id: "quote.int", sql: "SELECT quote(42), quote(-7)"},
		{id: "quote.real", sql: "SELECT quote(3.5), quote(1e100), quote(0.0)"},
		{id: "quote.blob", sql: "SELECT quote(X'000102FF')"},
		{id: "quote.unicode", sql: "SELECT quote('héllo ☃')"},
		{id: "hex.string", sql: "SELECT hex('ABC'), hex('')"},
		{id: "hex.int", sql: "SELECT hex(255), hex(0)"},
		{id: "hex.real", sql: "SELECT hex(1.5)"},
		{id: "hex.null", sql: "SELECT hex(NULL)"},
		{id: "unhex.valid", sql: "SELECT hex(unhex('414243')), unhex('')"},
		{id: "unhex.odd", sql: "SELECT hex(unhex('ABC'))"},
		{id: "unhex.invalid", sql: "SELECT hex(unhex('4G42'))"},
		{id: "unhex.lower", sql: "SELECT hex(unhex('abcd'))"},
		{id: "unhex.null", sql: "SELECT unhex(NULL)"},
		{id: "unhex.arg2", sql: "SELECT hex(unhex('414243', 'ok'))"},
		{id: "unhex.bad_arg2", sql: "SELECT hex(unhex('4G42', 'fallback'))"},

		// ---- round / numeric edge cases. ----
		{id: "round.basic", sql: "SELECT round(2.5), round(-2.5), round(3.14159, 2)"},
		{id: "round.neg_digits", sql: "SELECT round(1234.5678, -2), round(1234.5678, -1), round(1234.5678, -3)"},
		{id: "round.zero_digits", sql: "SELECT round(5.5, 0), round(4.5, 0), round(-5.5, 0)"},
		{id: "round.huge_digits", sql: "SELECT round(1.234, 100), round(1.234, -100)"},
		{id: "round.int_input", sql: "SELECT round(5), round(5, 1), typeof(round(5))"},
		{id: "round.half", sql: "SELECT round(0.5), round(1.5), round(2.5), round(3.5), round(4.5)"},
		{id: "round.neg_half", sql: "SELECT round(-0.5), round(-1.5), round(-2.5)"},
		{id: "round.big", sql: "SELECT round(123456789012345678901234567890.0, 2)"},
		{id: "round.text", sql: "SELECT round('3.14159'), round('abc'), round('12.7', 1)"},
		{id: "round.null", sql: "SELECT round(NULL), round(NULL, 2)"},
		{id: "sign.variants", sql: "SELECT sign(-5), sign(0), sign(7), sign(0.0), sign(-0.5), sign(1e308)"},
		{id: "sign.text", sql: "SELECT sign('-3'), sign('x'), sign('3.5')"},
		{id: "sign.null", sql: "SELECT sign(NULL)"},
		{id: "abs.min", sql: "SELECT abs(-9223372036854775808), typeof(abs(-9223372036854775808))"},
		{id: "abs.max", sql: "SELECT abs(9223372036854775807)"},
		{id: "abs.float", sql: "SELECT abs(-3.14), abs(0.0), abs(-0.0)"},
		{id: "abs.text", sql: "SELECT abs('-4'), abs('x'), abs('4.5')"},
		{id: "abs.null", sql: "SELECT abs(NULL)"},
		{id: "mod.basic", sql: "SELECT mod(7, 3), mod(-7, 3), mod(7, -3), mod(-7, -3)"},
		{id: "mod.float", sql: "SELECT mod(7.5, 2.0), mod(7.5, 2)"},
		{id: "mod.zero", sql: "SELECT mod(5, 0)"},
		{id: "mod.null", sql: "SELECT mod(NULL, 2), mod(5, NULL)"},
		{id: "trunc.basic", sql: "SELECT trunc(7.9), trunc(-7.9), trunc(0.0)"},
		{id: "trunc.int", sql: "SELECT trunc(5), typeof(trunc(5.5))"},
		{id: "trunc.null", sql: "SELECT trunc(NULL)"},

		// ---- string functions. ----
		{id: "upper.unicode", sql: "SELECT upper('héllo'), upper('abcXYZ'), upper('')"},
		{id: "upper.blob", sql: "SELECT hex(upper(X'616243'))"},
		{id: "lower.unicode", sql: "SELECT lower('HÉLLO'), lower('ABCxyz'), lower('')"},
		{id: "upper.null", sql: "SELECT upper(NULL)"},
		{id: "length.unicode", sql: "SELECT length('héllo'), length('☃')"},
		{id: "length.int", sql: "SELECT length(12345), length(-1)"},
		{id: "length.real", sql: "SELECT length(3.14)"},
		{id: "length.null", sql: "SELECT length(NULL)"},
		{id: "octet.unicode", sql: "SELECT octet_length('héllo'), length('héllo')"},
		{id: "octet.blob", sql: "SELECT octet_length(X'0001FF')"},
		{id: "instr.found", sql: "SELECT instr('hello world', 'world'), instr('hello', 'l')"},
		{id: "instr.missing", sql: "SELECT instr('hello', 'xyz'), instr('hello', '')"},
		{id: "instr.unicode", sql: "SELECT instr('héllo', 'llo'), instr('héllo', 'é')"},
		{id: "instr.blob", sql: "SELECT instr(X'00010203', X'0203'), instr(X'00010203', X'FF')"},
		{id: "instr.mixed", sql: "SELECT instr('abc', X'6263'), instr(X'616263', 'bc')"},
		{id: "instr.null", sql: "SELECT instr(NULL, 'a'), instr('a', NULL)"},
		{id: "instr.num", sql: "SELECT instr(12345, '34')"},
		{id: "replace.basic", sql: "SELECT replace('aaa', 'a', 'b'), replace('abc', '', 'x')"},
		{id: "replace.missing", sql: "SELECT replace('abc', 'z', 'x'), replace('abc', 'b', '')"},
		{id: "replace.unicode", sql: "SELECT replace('héllo', 'é', 'e')"},
		{id: "replace.null", sql: "SELECT replace(NULL, 'a', 'b'), replace('a', NULL, 'b'), replace('a', 'b', NULL)"},
		{id: "substr.basic", sql: "SELECT substr('hello world', 7), substr('hello world', 7, 5)"},
		{id: "substr.neg_start", sql: "SELECT substr('hello world', -5), substr('hello world', -5, 3)"},
		{id: "substr.zero_start", sql: "SELECT substr('hello world', 0), substr('hello world', 0, 3)"},
		{id: "substr.neg_len", sql: "SELECT substr('hello world', 3, -2)"},
		{id: "substr.huge", sql: "SELECT substr('hello', 2, 100), substr('hello', 100), substr('hello', -100)"},
		{id: "substr.unicode", sql: "SELECT substr('héllo☃', 2, 3)"},
		{id: "substr.blob", sql: "SELECT hex(substr(X'0001020304', 2, 2))"},
		{id: "substr.null", sql: "SELECT substr(NULL, 1), substr('abc', NULL), substr('abc', 1, NULL)"},
		{id: "substring.alias", sql: "SELECT substring('hello world', 7, 5), substring('hello', 2)"},
		{id: "substr.zero_len", sql: "SELECT substr('hello', 2, 0), substr('hello', 1, 0)"},
		{id: "trim.basic", sql: "SELECT trim('  hi  '), ltrim('  hi  '), rtrim('  hi  ')"},
		{id: "trim.charset", sql: "SELECT trim('xxhixx', 'x'), trim('xyhixy', 'xy')"},
		{id: "trim.unicode_charset", sql: "SELECT trim('ééhéé', 'é')"},
		{id: "trim.all_chars", sql: "SELECT trim('abc', 'abc'), trim('abc', 'cba')"},
		{id: "trim.empty", sql: "SELECT trim('', 'x'), trim('hi', ''), trim('hi', NULL)"},
		{id: "trim.null", sql: "SELECT trim(NULL), ltrim(NULL), rtrim(NULL, 'x')"},
		{id: "trim.blob", sql: "SELECT hex(trim(X'202068692020'))"},
		{id: "char.basic", sql: "SELECT char(65, 66, 67), char(9731)"},
		{id: "char.zero_neg", sql: "SELECT char(0), char(-1), char(255)"},
		{id: "char.null", sql: "SELECT char(65, NULL, 66)"},
		{id: "char.float", sql: "SELECT char(65.9), char('66')"},
		{id: "unicode.basic", sql: "SELECT unicode('A'), unicode('☃'), unicode('é')"},
		{id: "unicode.empty", sql: "SELECT unicode('')"},
		{id: "unicode.null", sql: "SELECT unicode(NULL)"},
		{id: "concat.basic", sql: "SELECT concat('a', 'b', 'c'), concat('a', NULL, 'c')"},
		{id: "concat.types", sql: "SELECT concat(1, 2.5, X'4142'), concat(NULL, NULL)"},
		{id: "concat_ws.basic", sql: "SELECT concat_ws('-', 'a', 'b', 'c'), concat_ws('-', 'a', NULL, 'c')"},
		{id: "concat_ws.types", sql: "SELECT concat_ws(',', 1, 2.5, X'4142')"},
		{id: "concat_ws.empty_sep", sql: "SELECT concat_ws('', 'a', 'b'), concat_ws(NULL, 'a', 'b')"},

		// ---- control flow / laziness. ----
		{id: "coalesce.lazy", sql: "SELECT coalesce(NULL, 1/0, 2)"},
		{id: "coalesce.types", sql: "SELECT coalesce(NULL, NULL, 'x'), typeof(coalesce(NULL, NULL, 3.5))"},
		{id: "ifnull.lazy", sql: "SELECT ifnull(NULL, 1/0), ifnull(5, 1/0)"},
		{id: "nullif.eq", sql: "SELECT nullif(5, 5), nullif(5, 6), nullif('a', 'a'), nullif('a', 'A')"},
		{id: "nullif.null", sql: "SELECT nullif(NULL, 5), nullif(5, NULL)"},
		{id: "iif.lazy", sql: "SELECT iif(1, 'yes', 1/0), iif(0, 1/0, 'no'), iif(NULL, 'a', 'b')"},
		{id: "iif.variadic", sql: "SELECT iif(0, 'a', 'b', 'c'), iif(1, 'a', 'b', 'c')"},
		{id: "if.basic", sql: "SELECT if(1, 't', 'f'), if(0, 't', 'f'), if(NULL, 't', 'f')"},
		{id: "if.variadic", sql: "SELECT if(0, 'a', 'b', 'c')"},
		{id: "likely.identity", sql: "SELECT likely(1), unlikely(0), likelihood(7, 0.5), typeof(likely(NULL))"},
		{id: "typeof.variants", sql: "SELECT typeof(NULL), typeof(1), typeof(1.5), typeof('s'), typeof(X'01')"},

		// ---- new in this task: version/compile options/zeroblob. ----
		{id: "sqlite_version", sql: "SELECT sqlite_version()"},
		{id: "sqlite_source_id", sql: "SELECT sqlite_source_id()"},
		{id: "compileopt_used", sql: "SELECT sqlite_compileoption_used('THREADSAFE'), sqlite_compileoption_used('DQS'), sqlite_compileoption_used('ENABLE_FTS5'), sqlite_compileoption_used('SQLITE_ENABLE_RTREE'), sqlite_compileoption_used('NOPE'), sqlite_compileoption_used('THREAD')"},
		{id: "compileopt_used_null", sql: "SELECT sqlite_compileoption_used(NULL)"},
		{id: "compileopt_get", sql: "SELECT sqlite_compileoption_get(0), sqlite_compileoption_get(16), sqlite_compileoption_get(45), sqlite_compileoption_get(46), sqlite_compileoption_get(-1), sqlite_compileoption_get(99)"},
		{id: "zeroblob.sizes", sql: "SELECT hex(zeroblob(3)), hex(zeroblob(0)), hex(zeroblob(-1)), length(zeroblob(10))"},
		{id: "zeroblob.types", sql: "SELECT typeof(zeroblob(4)), typeof(zeroblob('5')), typeof(zeroblob(NULL))"},
		{id: "zeroblob.big", sql: "SELECT length(zeroblob(100000))"},

		// ---- error agreement. ----
		{id: "error.printf_neg_star", sql: "SELECT printf('%*d', -1, 5)"},
		{id: "error.char_noargs", sql: "SELECT char()"},
		{id: "error.unicode_twoargs", sql: "SELECT unicode('a', 'b')"},
		{id: "error.abs_twoargs", sql: "SELECT abs(1, 2)"},
		{id: "error.length_noargs", sql: "SELECT length()"},
		{id: "error.instr_onearg", sql: "SELECT instr('a')"},
		{id: "error.substr_onearg", sql: "SELECT substr('a')"},
		{id: "error.quote_twoargs", sql: "SELECT quote('a', 'b')"},
		{id: "error.coalesce_onearg", sql: "SELECT coalesce(1)"},
		{id: "error.ifnull_onearg", sql: "SELECT ifnull(1)"},
		{id: "error.concat_noargs", sql: "SELECT concat()"},
		{id: "error.concat_ws_onearg", sql: "SELECT concat_ws('-')"},
		{id: "error.zeroblob_twoargs", sql: "SELECT zeroblob(1, 2)"},
		{id: "error.sqlite_version_arg", sql: "SELECT sqlite_version(1)"},
		{id: "error.compileopt_get_noargs", sql: "SELECT sqlite_compileoption_get()"},
	}

	for _, c := range cases {
		compareSuccessOrError(t, ctx, "scalar."+c.id, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: c.sql})
	}
}

package exec

import (
	cryptorand "crypto/rand"
	"math"
	"math/rand/v2"
	"strings"

	"github.com/eslizn/cbs/engine/format"
)

// isIdentChar reports whether c is an identifier character in SQLite's
// sense (used for sqlite_compileoption_used prefix matching).
func isIdentChar(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func sqliteRandomInt64(next func() int64) int64 {
	value := next()
	if value == math.MinInt64 {
		value++
	}
	return value
}

// compileOptionList mirrors the compile-time options reported by the
// pinned SQLite 3.53.4 reference build (PRAGMA compile_options and
// sqlite_compileoption_get). The COMPILER entry reflects the reference
// build environment; the remaining entries are stable feature flags.
var compileOptionList = []string{
	"ATOMIC_INTRINSICS=1",
	"COMPILER=gcc-12.3.1 20230912 (TencentOS 12.3.1.8-3)",
	"DEFAULT_AUTOVACUUM",
	"DEFAULT_CACHE_SIZE=-2000",
	"DEFAULT_FILE_FORMAT=4",
	"DEFAULT_JOURNAL_SIZE_LIMIT=-1",
	"DEFAULT_MMAP_SIZE=0",
	"DEFAULT_PAGE_SIZE=4096",
	"DEFAULT_PCACHE_INITSZ=20",
	"DEFAULT_RECURSIVE_TRIGGERS",
	"DEFAULT_SECTOR_SIZE=4096",
	"DEFAULT_SYNCHRONOUS=2",
	"DEFAULT_WAL_AUTOCHECKPOINT=1000",
	"DEFAULT_WAL_SYNCHRONOUS=2",
	"DEFAULT_WORKER_THREADS=0",
	"DIRECT_OVERFLOW_READ",
	"DQS=0",
	"ENABLE_COLUMN_METADATA",
	"ENABLE_FTS3",
	"ENABLE_FTS4",
	"ENABLE_FTS5",
	"ENABLE_MATH_FUNCTIONS",
	"ENABLE_RTREE",
	"ENABLE_UPDATE_DELETE_LIMIT",
	"MALLOC_SOFT_LIMIT=1024",
	"MAX_ATTACHED=10",
	"MAX_COLUMN=2000",
	"MAX_COMPOUND_SELECT=500",
	"MAX_DEFAULT_PAGE_SIZE=8192",
	"MAX_EXPR_DEPTH=1000",
	"MAX_FUNCTION_ARG=1000",
	"MAX_LENGTH=1000000000",
	"MAX_LIKE_PATTERN_LENGTH=50000",
	"MAX_MMAP_SIZE=0x7fff0000",
	"MAX_PAGE_COUNT=0xfffffffe",
	"MAX_PAGE_SIZE=65536",
	"MAX_SQL_LENGTH=1000000000",
	"MAX_TRIGGER_DEPTH=1000",
	"MAX_VARIABLE_NUMBER=32766",
	"MAX_VDBE_OP=250000000",
	"MAX_WORKER_THREADS=8",
	"MUTEX_PTHREADS",
	"OMIT_LOAD_EXTENSION",
	"SYSTEM_MALLOC",
	"TEMP_STORE=1",
	"THREADSAFE=1",
}

func init() {
	registerScalar(&ScalarSpec{
		Name: "LAST_INSERT_ROWID", MinArgs: 0, MaxArgs: 0,
		ContextFn: func(eval *EvalContext, args []format.Value) (format.Value, error) {
			return format.Value{Kind: format.ValueInt, Int: eval.Runtime.LastInsertRowID()}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "CHANGES", MinArgs: 0, MaxArgs: 0,
		ContextFn: func(eval *EvalContext, args []format.Value) (format.Value, error) {
			return format.Value{Kind: format.ValueInt, Int: eval.Runtime.Changes()}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "TOTAL_CHANGES", MinArgs: 0, MaxArgs: 0,
		ContextFn: func(eval *EvalContext, args []format.Value) (format.Value, error) {
			return format.Value{Kind: format.ValueInt, Int: eval.Runtime.TotalChanges()}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "RANDOM", MinArgs: 0, MaxArgs: 0,
		Fn: func(args []format.Value) (format.Value, error) {
			// SQLite deliberately excludes INT64_MIN because its absolute
			// value cannot be represented as a signed 64-bit integer.
			value := sqliteRandomInt64(rand.Int64)
			return format.Value{Kind: format.ValueInt, Int: value}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "SQLITE_VERSION", MinArgs: 0, MaxArgs: 0,
		Fn: func(args []format.Value) (format.Value, error) {
			return format.Value{Kind: format.ValueText, Bytes: []byte("3.53.4")}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "SQLITE_SOURCE_ID", MinArgs: 0, MaxArgs: 0,
		Fn: func(args []format.Value) (format.Value, error) {
			return format.Value{Kind: format.ValueText, Bytes: []byte("2026-07-24 19:02:57 bf7c7f30031888f4e796e429ab3978879485813aaca6f641c7b33e4e09459bcc")}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "SQLITE_COMPILEOPTION_GET", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			n, ok := coerceInt(args[0])
			if !ok || n < 0 || int(n) >= len(compileOptionList) {
				return format.Value{Kind: format.ValueNull}, nil
			}
			return format.Value{Kind: format.ValueText, Bytes: []byte(compileOptionList[n])}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "SQLITE_COMPILEOPTION_USED", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			if args[0].Kind == format.ValueNull {
				return format.Value{Kind: format.ValueNull}, nil
			}
			option := valueToText(args[0])
			if len(option) >= 7 && strings.EqualFold(option[:7], "SQLITE_") {
				option = option[7:]
			}
			// Mirror sqlite3_compileoption_used: a prefix match where the
			// next character of the registered option is not an
			// identifier character (so THREADSAFE matches THREADSAFE=1,
			// but THREAD does not).
			for _, registered := range compileOptionList {
				n := len(option)
				if n <= len(registered) && strings.EqualFold(option, registered[:n]) &&
					(n == len(registered) || !isIdentChar(registered[n])) {
					return format.Value{Kind: format.ValueInt, Int: 1}, nil
				}
			}
			return format.Value{Kind: format.ValueInt, Int: 0}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "ZEROBLOB", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			n, ok := coerceInt(args[0])
			if !ok || n < 1 {
				n = 0
			}
			return format.Value{Kind: format.ValueBlob, Bytes: make([]byte, n)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "RANDOMBLOB", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			n, ok := coerceInt(args[0])
			if !ok || n < 1 {
				n = 1
			}
			b := make([]byte, n)
			if n > 0 {
				if _, err := cryptorand.Read(b); err != nil {
					return format.Value{Kind: format.ValueNull}, err
				}
			}
			return format.Value{Kind: format.ValueBlob, Bytes: b}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "ZEROBLOB", MinArgs: 1, MaxArgs: 1,
		Fn: func(args []format.Value) (format.Value, error) {
			n, ok := coerceInt(args[0])
			if !ok || n < 0 {
				n = 0
			}
			return format.Value{Kind: format.ValueBlob, Bytes: make([]byte, n)}, nil
		},
	})
	registerScalar(&ScalarSpec{
		Name: "SQLITE_VERSION", MinArgs: 0, MaxArgs: 0,
		Fn: func(args []format.Value) (format.Value, error) {
			return format.Value{Kind: format.ValueText, Bytes: []byte("3.53.4")}, nil
		},
	})
}

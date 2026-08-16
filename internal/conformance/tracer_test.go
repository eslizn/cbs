package conformance_test

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"fmt"
	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
	"os"
	"sync"
)

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate conformance package")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

var (
	cbsRunnerOnce sync.Once
	cbsRunnerPath string
	cbsRunnerErr  error
)

// buildCBSRunner builds the CBS conformance runner once per test binary
// and returns its path. A fresh `go build` per test costs ~1.5s each
// (~40 callers); the cached binary is read-only and safe to share.
func buildCBSRunner(t *testing.T, ctx context.Context) string {
	t.Helper()
	cbsRunnerOnce.Do(func() {
		dir, err := os.MkdirTemp("", "cbs-conformance-runner-*")
		if err != nil {
			cbsRunnerErr = err
			return
		}
		output := filepath.Join(dir, "cbs-conformance-runner")
		// On Windows `go build -o` appends .exe to the output path.
		if runtime.GOOS == "windows" {
			output += ".exe"
		}
		cmd := exec.CommandContext(ctx, "go", "build", "-o", output, "./internal/conformance/runner")
		cmd.Dir = repositoryRoot(t)
		var data []byte
		data, cbsRunnerErr = cmd.CombinedOutput()
		if cbsRunnerErr != nil {
			cbsRunnerErr = fmt.Errorf("build CBS runner: %v\n%s", cbsRunnerErr, data)
			return
		}
		cbsRunnerPath = output
	})
	if cbsRunnerErr != nil {
		t.Fatal(cbsRunnerErr)
	}
	return cbsRunnerPath
}

func TestReferenceTracer_TableUniqueAndCompositePrimaryKey(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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

	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(a TEXT UNIQUE, b INTEGER, c INTEGER, PRIMARY KEY(b,c), UNIQUE(c,a))"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	autoindexes := protocol.Request{Op: "query", SQL: "SELECT name,sql FROM sqlite_schema WHERE type='index' ORDER BY name"}
	compareSuccess(t, "constraint.autoindex_schema", mustCall(t, ctx, referenceClient, autoindexes), mustCall(t, ctx, cbsClient, autoindexes))
	for _, request := range []protocol.Request{{Op: "exec", SQL: "INSERT INTO t VALUES('one',1,1),('two',1,2),(NULL,NULL,4),(NULL,NULL,4)"}} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	query := protocol.Request{Op: "query", SQL: "SELECT a,b,c FROM t ORDER BY b,c,a"}
	compareSuccess(t, "constraint.composite_primary_key", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareErrors(t, ctx, "constraint.composite_primary_key_duplicate", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES('three',1,1)"})
	compareErrors(t, ctx, "constraint.column_unique_duplicate", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES('one',2,3)"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "reopen"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "reopen"})
	compareErrors(t, ctx, "constraint.reopen_enforcement", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES('four',1,1)"})
}

func TestReferenceTracer_NumericBoundaryCollationNull(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	referencePath := filepath.Join(dir, "reference.db")
	cbsPath := filepath.Join(dir, "cbs.db")
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: referencePath, Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "rwc"})

	positive := protocol.Request{Op: "query", SQL: "SELECT typeof(NULL) AS null_type,NULL AS null_value,typeof(42) AS int_type,42 AS int_value,typeof(1.5) AS real_type,1.5 AS real_value,typeof('a') AS text_type,'a' AS text_value,typeof(x'00ff') AS blob_type,x'00ff' AS blob_value"}
	compareSuccess(t, "select.literal_storage_classes", mustCall(t, ctx, referenceClient, positive), mustCall(t, ctx, cbsClient, positive))

	boundary := protocol.Request{
		Op:  "query",
		SQL: "SELECT typeof(?) AS int_type,? AS int_value,typeof(?) AS real_type,? AS real_value,typeof(?) AS text_type,? AS text_value",
		Args: []protocol.Value{
			protocol.Integer(-1 << 63), protocol.Integer(-1 << 63),
			protocol.Real(-0.0), protocol.Real(-0.0),
			protocol.Text(string([]byte{'x', 0, 'y'})), protocol.Text(string([]byte{'x', 0, 'y'})),
		},
	}
	compareSuccess(t, "select.bound_parameters", mustCall(t, ctx, referenceClient, boundary), mustCall(t, ctx, cbsClient, boundary))

	compareErrors(t, ctx, "select.invalid_syntax", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT FROM"})

	for caseID, request := range map[string]protocol.Request{
		"value.numeric_boundary":  {Op: "query", SQL: "SELECT 9007199254740993 > 9007199254740992.0 AS exact_cmp"},
		"value.storage_order":     {Op: "query", SQL: "SELECT 'z' < x'61' AS text_before_blob"},
		"value.null_truth":        {Op: "query", SQL: "SELECT NULL IS NULL AS is_null,NULL IN (1,NULL) AS in_null"},
		"scalar.unhex":            {Op: "query", SQL: "SELECT unhex('4142') AS plain,unhex('41-42','-') AS ignored,unhex('41-42') AS invalid,unhex('f') AS odd,hex(unhex('41a2','a')) AS hex_ignore"},
		"scalar.hex_quote":        {Op: "query", SQL: "SELECT hex(x'00ff') AS hex_value,quote('it''s') AS text_quote,quote(x'00ff') AS blob_quote,quote(1.0) AS real_quote,quote(1.5) AS fractional_quote"},
		"scalar.concat":           {Op: "query", SQL: "SELECT concat('a',NULL,'b') AS joined,concat(NULL) AS empty,concat_ws('-', 'a',NULL,'b') AS with_separator,concat_ws(NULL,'a') AS null_separator,concat_ws('-',NULL,NULL) AS no_parts"},
		"scalar.octet_length":     {Op: "query", SQL: "SELECT length('hé') AS characters,octet_length('hé') AS bytes,octet_length(x'00ff') AS blob_bytes"},
		"scalar.ascii_case":       {Op: "query", SQL: "SELECT upper('éa') AS upper_value,lower('ÉA') AS lower_value,'é' LIKE 'É' AS unicode_like,'a' LIKE 'A' AS ascii_like"},
		"scalar.instr":            {Op: "query", SQL: "SELECT instr('héllo','l') AS text_position,instr(x'00ff01',x'ff01') AS blob_position"},
		"scalar.format":           {Op: "query", SQL: "SELECT printf('x=%d',42) AS printf_value,format('x=%d',42) AS format_value,printf('%q','it''s') AS quoted,printf('%d',NULL) AS null_integer"},
		"scalar.sign":             {Op: "query", SQL: "SELECT sign('-1.25') AS negative,sign(0.1) AS positive,sign('not a number') AS invalid"},
		"scalar.unicode":          {Op: "query", SQL: "SELECT unicode('A') AS ascii_code,unicode('') AS empty_value"},
		"scalar.unistr":           {Op: "query", SQL: `SELECT unistr('A\0042\u0043\+000044\U00000045\\') AS decoded,unistr(NULL) AS null_value`},
		"scalar.unistr_quote":     {Op: "query", SQL: "SELECT unistr_quote('it''s') AS plain,unistr_quote(char(65,10,92,66)) AS escaped"},
		"scalar.char":             {Op: "query", SQL: "SELECT hex(char(65.9,'66',NULL)) AS coerced"},
		"scalar.trim":             {Op: "query", SQL: "SELECT trim(char(9)||' hello '||char(10)) AS default_trim,trim('xxhelloxx','x') AS custom_trim"},
		"scalar.replace":          {Op: "query", SQL: "SELECT hex(replace(x'00ff00',x'ff',x'aa')) AS blob_replace,replace('hello world','world','sql') AS text_replace"},
		"scalar.substr":           {Op: "query", SQL: "SELECT substr('hello',0,3) AS text_zero,hex(substr(x'010203',0,3)) AS blob_zero"},
		"scalar.round":            {Op: "query", SQL: "SELECT round(3.14159,2) AS rounded,round(3.14,NULL) AS null_precision,round('3.5') AS text_real"},
		"scalar.blobs":            {Op: "query", SQL: "SELECT length(zeroblob('3')) AS zero_text,length(randomblob(0)) AS random_min,length(randomblob('3')) AS random_text"},
		"scalar.math_basics":      {Op: "query", SQL: "SELECT ceil(1.2) AS ceil_value,ceiling(-1.2) AS ceiling_value,floor('1.8') AS floor_value,pi() AS pi_value,floor('not a number') AS invalid"},
		"scalar.math_unary":       {Op: "query", SQL: "SELECT sqrt(9) AS sqrt_value,exp(0) AS exp_value,ln(exp(1)) AS ln_value,log10(100) AS log10_value,log2(8) AS log2_value,log(100) AS log_value,sqrt(-1) AS invalid_sqrt,ln(0) AS invalid_ln,exp(1000) AS overflow_exp"},
		"scalar.math_binary":      {Op: "query", SQL: "SELECT pow(2,3) AS pow_value,power(2,3) AS power_value,log(2,8) AS log_base,log(1,8) AS invalid_log,pow(-1,0.5) AS invalid_pow"},
		"scalar.math_trig":        {Op: "query", SQL: "SELECT radians(180) AS radians_value,degrees(pi()) AS degrees_value,sin(0) AS sin_value,cos(0) AS cos_value,atan2(1,0) AS atan2_value,acos(2) AS invalid_acos,sinh(0) AS sinh_value,cosh(0) AS cosh_value,tanh(0) AS tanh_value,asinh(0) AS asinh_value,acosh(1) AS acosh_value,atanh(0) AS atanh_value,acosh(0) AS invalid_acosh"},
		"scalar.math_mod_trunc":   {Op: "query", SQL: "SELECT mod(-5,2) AS mod_value,trunc(-3.14159) AS trunc_value,mod(1,0) AS invalid_mod"},
		"expression.simple_case":  {Op: "query", SQL: "SELECT CASE NULL WHEN NULL THEN 'matched' ELSE 'other' END AS null_case,CASE 2 WHEN 2 THEN 'matched' ELSE 'other' END AS equal_case"},
		"expression.is_boolean":   {Op: "query", SQL: "SELECT NULL IS TRUE AS null_true,NULL IS FALSE AS null_false,2 IS TRUE AS nonzero_true,0 IS FALSE AS zero_false"},
		"expression.bit_shift":    {Op: "query", SQL: "SELECT 8 << -1 AS left_negative,8 >> -1 AS right_negative,1 << 64 AS left_large,-1 >> 64 AS right_large"},
		"expression.distinct":     {Op: "query", SQL: "SELECT NULL IS DISTINCT FROM NULL AS null_equal,1 IS DISTINCT FROM NULL AS null_unequal,1 IS NOT DISTINCT FROM 1 AS equal"},
		"expression.in_null":      {Op: "query", SQL: "SELECT 1 IN () AS empty_in,1 NOT IN () AS empty_not_in,2 IN (1,NULL) AS null_in,2 NOT IN (1,NULL) AS null_not_in,1 IN (1,NULL) AS matched_in"},
		"expression.between_null": {Op: "query", SQL: "SELECT 1 BETWEEN NULL AND 2 AS null_lower,3 BETWEEN 1 AND NULL AS null_upper,0 BETWEEN NULL AND -1 AS false_lower,3 NOT BETWEEN 1 AND NULL AS null_not_between"},
		"expression.like_escape":  {Op: "query", SQL: "SELECT 'a%b' LIKE 'a!%b' ESCAPE NULL AS null_escape,'a%b' LIKE 'a!%b' ESCAPE '!' AS matching_escape"},
		"scalar.likelihood":       {Op: "query", SQL: "SELECT likelihood(7,0.125) AS value,likelihood(NULL,0.5) AS null_value"},
	} {
		compareSuccess(t, caseID, mustCall(t, ctx, referenceClient, request), mustCall(t, ctx, cbsClient, request))
	}
	counters := protocol.Request{Op: "query", SQL: "SELECT last_insert_rowid() AS rowid,changes() AS changes_count,total_changes() AS total_count,sqlite_version() AS version"}
	compareSuccess(t, "runtime.connection_counters", mustCall(t, ctx, referenceClient, counters), mustCall(t, ctx, cbsClient, counters))
	compareErrors(t, ctx, "runtime.function_arity", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT changes(1)"})
	compareErrors(t, ctx, "scalar.abs_integer_overflow", referenceClient, cbsClient, protocol.Request{Op: "query", SQL: "SELECT abs(-9223372036854775808)"})

	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE semantic_values(v)"},
		{Op: "exec", SQL: "INSERT INTO semantic_values VALUES(?)", Args: []protocol.Value{protocol.Integer(1)}},
		{Op: "exec", SQL: "INSERT INTO semantic_values VALUES(?)", Args: []protocol.Value{protocol.Real(1)}},
		{Op: "exec", SQL: "INSERT INTO semantic_values VALUES(?)", Args: []protocol.Value{protocol.Text("z")}},
		{Op: "exec", SQL: "INSERT INTO semantic_values VALUES(?)", Args: []protocol.Value{protocol.Blob([]byte("a"))}},
		{Op: "exec", SQL: "INSERT INTO semantic_values VALUES(NULL)"},
		{Op: "exec", SQL: "INSERT INTO semantic_values VALUES(?)", Args: []protocol.Value{protocol.Integer(-1 << 63)}},
		{Op: "exec", SQL: "CREATE TABLE nocase_values(v TEXT COLLATE NOCASE)"},
		{Op: "exec", SQL: "INSERT INTO nocase_values VALUES('b'),('A'),('a')"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE index_probe(a INTEGER, b TEXT UNIQUE, c INTEGER)"},
		{Op: "exec", SQL: "CREATE INDEX index_probe_a ON index_probe(a)"},
		{Op: "exec", SQL: "CREATE INDEX index_probe_c_partial ON index_probe(c) WHERE c > 0"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	indexList := protocol.Request{Op: "query", SQL: "PRAGMA index_list(index_probe)"}
	compareSuccess(t, "pragma.index_list", mustCall(t, ctx, referenceClient, indexList), mustCall(t, ctx, cbsClient, indexList))
	indexInfo := protocol.Request{Op: "query", SQL: "PRAGMA index_info(index_probe_a)"}
	compareSuccess(t, "pragma.index_info", mustCall(t, ctx, referenceClient, indexInfo), mustCall(t, ctx, cbsClient, indexInfo))
	indexXInfo := protocol.Request{Op: "query", SQL: "PRAGMA index_xinfo(index_probe_a)"}
	compareSuccess(t, "pragma.index_xinfo", mustCall(t, ctx, referenceClient, indexXInfo), mustCall(t, ctx, cbsClient, indexXInfo))
	tableInfo := protocol.Request{Op: "query", SQL: "PRAGMA table_info(index_probe)"}
	compareSuccess(t, "pragma.table_info", mustCall(t, ctx, referenceClient, tableInfo), mustCall(t, ctx, cbsClient, tableInfo))
	for _, request := range []protocol.Request{{Op: "exec", SQL: "CREATE TABLE xinfo_probe(a INTEGER, b INTEGER GENERATED ALWAYS AS (a+1) VIRTUAL, c INTEGER GENERATED ALWAYS AS (a+2) STORED)"}} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	tableXInfo := protocol.Request{Op: "query", SQL: "PRAGMA table_xinfo(xinfo_probe)"}
	compareSuccess(t, "pragma.table_xinfo", mustCall(t, ctx, referenceClient, tableXInfo), mustCall(t, ctx, cbsClient, tableXInfo))
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE fk_probe_parent(a INTEGER, b INTEGER, PRIMARY KEY(a,b))"},
		{Op: "exec", SQL: "CREATE TABLE fk_probe_child(x INTEGER, y INTEGER, FOREIGN KEY(x,y) REFERENCES fk_probe_parent(a,b) MATCH SIMPLE ON UPDATE CASCADE ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	foreignKeyList := protocol.Request{Op: "query", SQL: "PRAGMA foreign_key_list(fk_probe_child)"}
	compareSuccess(t, "pragma.foreign_key_list", mustCall(t, ctx, referenceClient, foreignKeyList), mustCall(t, ctx, cbsClient, foreignKeyList))
	for _, request := range []protocol.Request{{Op: "exec", SQL: "INSERT INTO fk_probe_child VALUES(7,8)"}} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	foreignKeyCheck := protocol.Request{Op: "query", SQL: "PRAGMA foreign_key_check(fk_probe_child)"}
	compareSuccess(t, "pragma.foreign_key_check", mustCall(t, ctx, referenceClient, foreignKeyCheck), mustCall(t, ctx, cbsClient, foreignKeyCheck))
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "BEGIN"},
		{Op: "exec", SQL: "PRAGMA defer_foreign_keys=ON"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	deferForeignKeys := protocol.Request{Op: "query", SQL: "PRAGMA defer_foreign_keys"}
	compareSuccess(t, "pragma.defer_foreign_keys.active", mustCall(t, ctx, referenceClient, deferForeignKeys), mustCall(t, ctx, cbsClient, deferForeignKeys))
	for _, request := range []protocol.Request{{Op: "exec", SQL: "ROLLBACK"}} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	compareSuccess(t, "pragma.defer_foreign_keys.reset", mustCall(t, ctx, referenceClient, deferForeignKeys), mustCall(t, ctx, cbsClient, deferForeignKeys))
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "PRAGMA foreign_keys=OFF"},
		{Op: "exec", SQL: "BEGIN"},
		{Op: "exec", SQL: "PRAGMA foreign_keys=ON"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	foreignKeys := protocol.Request{Op: "query", SQL: "PRAGMA foreign_keys"}
	compareSuccess(t, "pragma.foreign_keys.transaction_ignored", mustCall(t, ctx, referenceClient, foreignKeys), mustCall(t, ctx, cbsClient, foreignKeys))
	for _, request := range []protocol.Request{{Op: "exec", SQL: "ROLLBACK"}} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	for caseID, request := range map[string]protocol.Request{
		"pragma.collation_list": {Op: "query", SQL: "PRAGMA collation_list"},
	} {
		compareSuccess(t, caseID, mustCall(t, ctx, referenceClient, request), mustCall(t, ctx, cbsClient, request))
	}
	for caseID, request := range map[string]protocol.Request{
		"order.storage_classes": {Op: "query", SQL: "SELECT typeof(v) AS storage_type,v FROM semantic_values ORDER BY v"},
		"order.desc_boundary":   {Op: "query", SQL: "SELECT typeof(v) AS storage_type,v FROM semantic_values ORDER BY v DESC"},
		"distinct.numeric":      {Op: "query", SQL: "SELECT DISTINCT v FROM semantic_values WHERE typeof(v) IN ('integer','real') ORDER BY v"},
		"group.numeric":         {Op: "query", SQL: "SELECT v,count(*) AS n FROM semantic_values GROUP BY v ORDER BY v"},
		"collation.nocase_sort": {Op: "query", SQL: "SELECT v FROM nocase_values ORDER BY v"},
		"collation.nocase_eq":   {Op: "query", SQL: "SELECT count(*) AS n FROM nocase_values WHERE v='a'"},
	} {
		compareSuccess(t, caseID, mustCall(t, ctx, referenceClient, request), mustCall(t, ctx, cbsClient, request))
	}

	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(id INTEGER PRIMARY KEY, value TEXT)"},
		{Op: "exec", SQL: "INSERT INTO t(id,value) VALUES(?,?)", Args: []protocol.Value{protocol.Integer(1), protocol.Text("alpha")}},
		{Op: "exec", SQL: "INSERT INTO t(id,value) VALUES(?,?)", Args: []protocol.Value{protocol.Integer(2), protocol.Text("beta")}},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	query := protocol.Request{Op: "query", SQL: "SELECT id,value,typeof(id) AS id_type,typeof(value) AS value_type FROM t ORDER BY id"}
	compareSuccess(t, "table.create_insert_select", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))

	mustCall(t, ctx, referenceClient, protocol.Request{Op: "reopen"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "reopen"})
	compareSuccess(t, "table.reopen", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))

	// The official reference must be able to open and query the file last written
	// by CBS, including any WAL that remains after CBS closes it.
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "ro"})
	interoperable := mustCall(t, ctx, referenceClient, query)
	if len(interoperable.Rows) != 2 {
		t.Fatalf("official SQLite read CBS file: rows=%d, want 2", len(interoperable.Rows))
	}
}

func TestReferenceTracer_Savepoint(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	steps := []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(v INTEGER)"},
		{Op: "exec", SQL: "SAVEPOINT MixedCase"},
		{Op: "exec", SQL: "INSERT INTO t VALUES(1)"},
		{Op: "exec", SQL: "SAVEPOINT nested"},
		{Op: "exec", SQL: "INSERT INTO t VALUES(2)"},
		{Op: "exec", SQL: "ROLLBACK TO mixedcase"},
		{Op: "exec", SQL: "INSERT INTO t VALUES(3)"},
		{Op: "exec", SQL: "RELEASE MIXEDCASE"},
	}
	for _, request := range steps {
		referenceResponse := mustCall(t, ctx, referenceClient, request)
		cbsResponse := mustCall(t, ctx, cbsClient, request)
		if referenceResponse.Autocommit != cbsResponse.Autocommit {
			t.Fatalf("%s autocommit differs: reference=%v CBS=%v", request.SQL, referenceResponse.Autocommit, cbsResponse.Autocommit)
		}
	}
	query := protocol.Request{Op: "query", SQL: "SELECT v FROM t ORDER BY v"}
	compareSuccess(t, "savepoint.rollback_to_release", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareErrors(t, ctx, "savepoint.missing", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "ROLLBACK TO absent"})
}

func TestReferenceTracer_DefaultNotNullCheckConstraint(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	create := protocol.Request{Op: "exec", SQL: "CREATE TABLE t(id INTEGER PRIMARY KEY, n INTEGER DEFAULT (40+2), v TEXT NOT NULL DEFAULT 'fallback', CHECK(n > 0))"}
	mustCall(t, ctx, referenceClient, create)
	mustCall(t, ctx, cbsClient, create)

	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "INSERT INTO t DEFAULT VALUES"},
		{Op: "exec", SQL: "INSERT INTO t(n,v) VALUES(NULL,'explicit')"},
		{Op: "exec", SQL: "INSERT OR REPLACE INTO t(n,v) VALUES(7,NULL)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	query := protocol.Request{Op: "query", SQL: "SELECT id,n,v FROM t ORDER BY id"}
	compareSuccess(t, "schema.default_constraint", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareSuccess(t, "schema.not_null_constraint", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareSuccess(t, "schema.not_null_replace_default", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareSuccess(t, "schema.check_constraint", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "reopen"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "reopen"})
	compareSuccess(t, "schema.default_constraint_reopen", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareErrors(t, ctx, "schema.check_constraint_error", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t(n,v) VALUES(-1,'bad')"})
	compareSuccess(t, "schema.check_constraint_atomic", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
}

func TestReferenceTracer_AutoIncrement(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT UNIQUE)"},
		{Op: "exec", SQL: "INSERT INTO t(v) VALUES('one'),('two')"},
		{Op: "exec", SQL: "DELETE FROM t WHERE id=2"},
		{Op: "exec", SQL: "INSERT INTO t(v) VALUES('three')"},
		{Op: "exec", SQL: "INSERT OR REPLACE INTO t(v) VALUES('three')"},
		{Op: "exec", SQL: "BEGIN"},
		{Op: "exec", SQL: "SAVEPOINT s"},
		{Op: "exec", SQL: "INSERT INTO t(v) VALUES('rolled_back')"},
		{Op: "exec", SQL: "ROLLBACK TO s"},
		{Op: "exec", SQL: "RELEASE s"},
		{Op: "exec", SQL: "COMMIT"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	query := protocol.Request{Op: "query", SQL: "SELECT id,v FROM t ORDER BY id"}
	compareSuccess(t, "schema.autoincrement", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	sequence := protocol.Request{Op: "query", SQL: "SELECT name,seq FROM sqlite_sequence"}
	compareSuccess(t, "schema.sqlite_sequence", mustCall(t, ctx, referenceClient, sequence), mustCall(t, ctx, cbsClient, sequence))
}

func TestReferenceTracer_ConflictMutationPipeline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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

	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(v INTEGER UNIQUE, note TEXT)"},
		{Op: "exec", SQL: "INSERT INTO t VALUES(1,'one')"},
		{Op: "exec", SQL: "INSERT OR IGNORE INTO t VALUES(2,'two'),(1,'ignored'),(3,'three')"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	query := protocol.Request{Op: "query", SQL: "SELECT v,note FROM t ORDER BY v"}
	compareSuccess(t, "conflict.ignore", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareErrors(t, ctx, "conflict.abort", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(4,'four'),(1,'abort')"})
	compareSuccess(t, "conflict.abort_atomic", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareErrors(t, ctx, "conflict.fail", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT OR FAIL INTO t VALUES(4,'four'),(1,'fail'),(5,'five')"})
	compareSuccess(t, "conflict.fail_prefix", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "INSERT OR REPLACE INTO t VALUES(2,'replaced')"},
		{Op: "exec", SQL: "INSERT INTO t VALUES(3,'upserted') ON CONFLICT(v) DO UPDATE SET note=excluded.note"},
		{Op: "exec", SQL: "INSERT INTO t VALUES(3,'ignored') ON CONFLICT(v) DO NOTHING"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	compareSuccess(t, "conflict.replace_upsert", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
}

func TestReferenceTracer_ChangesLastInsertRowIDTotalChanges(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	counters := protocol.Request{Op: "query", SQL: "SELECT last_insert_rowid() AS last_id,changes() AS change_count,total_changes() AS total_count"}
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(v INTEGER UNIQUE)"},
		{Op: "exec", SQL: "CREATE TABLE audit(v INTEGER)"},
		{Op: "exec", SQL: "CREATE TRIGGER tr AFTER INSERT ON t BEGIN INSERT INTO audit VALUES(NEW.v); END"},
		{Op: "exec", SQL: "INSERT INTO t VALUES(1)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	compareSuccess(t, "changes.trigger", mustCall(t, ctx, referenceClient, counters), mustCall(t, ctx, cbsClient, counters))
	compareErrors(t, ctx, "changes.fail", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT OR FAIL INTO t VALUES(2),(1),(3)"})
	compareSuccess(t, "changes.after_fail", mustCall(t, ctx, referenceClient, counters), mustCall(t, ctx, cbsClient, counters))
	compareErrors(t, ctx, "changes.abort", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(4),(1),(5)"})
	compareSuccess(t, "changes.after_abort", mustCall(t, ctx, referenceClient, counters), mustCall(t, ctx, cbsClient, counters))
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "SAVEPOINT s"},
		{Op: "exec", SQL: "INSERT INTO t VALUES(9)"},
		{Op: "exec", SQL: "ROLLBACK TO s"},
		{Op: "exec", SQL: "RELEASE s"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	compareSuccess(t, "changes.after_savepoint_rollback", mustCall(t, ctx, referenceClient, counters), mustCall(t, ctx, cbsClient, counters))
}

func TestReferenceTracer_RowIDIntegerPrimaryKey(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	referencePath := filepath.Join(dir, "reference.db")
	cbsPath := filepath.Join(dir, "cbs.db")
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: referencePath, Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "rwc"})
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE t(id INTEGER PRIMARY KEY, value TEXT)"},
		{Op: "exec", SQL: "INSERT INTO t(value) VALUES('auto')"},
		{Op: "exec", SQL: "INSERT INTO t(id,value) VALUES(NULL,'null'),(0,'zero'),(-5,'negative')"},
		{Op: "exec", SQL: "INSERT INTO t(rowid,value) VALUES(100,'hidden')"},
		{Op: "exec", SQL: "UPDATE t SET id=9 WHERE id=0"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	query := protocol.Request{Op: "query", SQL: "SELECT id,rowid,_rowid_,oid,value FROM t ORDER BY rowid"}
	compareSuccess(t, "rowid.alias_and_update", mustCall(t, ctx, referenceClient, query), mustCall(t, ctx, cbsClient, query))
	compareErrors(t, ctx, "rowid.duplicate", referenceClient, cbsClient, protocol.Request{Op: "exec", SQL: "INSERT INTO t VALUES(9,'duplicate')"})
	for _, request := range []protocol.Request{
		{Op: "exec", SQL: "CREATE TABLE table_pk(id INTEGER, PRIMARY KEY(id))"},
		{Op: "exec", SQL: "INSERT INTO table_pk DEFAULT VALUES"},
		{Op: "exec", SQL: "CREATE TABLE desc_pk(id INTEGER PRIMARY KEY DESC)"},
		{Op: "exec", SQL: "INSERT INTO desc_pk VALUES(8)"},
	} {
		mustCall(t, ctx, referenceClient, request)
		mustCall(t, ctx, cbsClient, request)
	}
	compareSuccess(t, "rowid.table_primary_key", mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "SELECT id,rowid FROM table_pk"}), mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "SELECT id,rowid FROM table_pk"}))
	compareSuccess(t, "rowid.desc_exception", mustCall(t, ctx, referenceClient, protocol.Request{Op: "query", SQL: "SELECT id,rowid FROM desc_pk"}), mustCall(t, ctx, cbsClient, protocol.Request{Op: "query", SQL: "SELECT id,rowid FROM desc_pk"}))

	mustCall(t, ctx, cbsClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "close"})
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: cbsPath, Mode: "ro"})
	interoperable := mustCall(t, ctx, referenceClient, query)
	if len(interoperable.Rows) != 5 {
		t.Fatalf("official SQLite rowid read of CBS file: rows=%d, want 5", len(interoperable.Rows))
	}
}

func mustCall(t *testing.T, ctx context.Context, client *protocol.Client, request protocol.Request) protocol.Response {
	t.Helper()
	response, err := client.Call(ctx, request)
	if err != nil {
		t.Fatalf("%s %q: %v", request.Op, request.SQL, err)
	}
	return response
}

func compareSuccess(t *testing.T, caseID string, referenceResponse, cbsResponse protocol.Response) {
	t.Helper()
	if !reflect.DeepEqual(referenceResponse.Rows, cbsResponse.Rows) {
		t.Fatalf("%s rows differ\nreference: %#v\nCBS:       %#v", caseID, referenceResponse.Rows, cbsResponse.Rows)
	}
	if len(referenceResponse.Columns) != len(cbsResponse.Columns) {
		t.Fatalf("%s column count differs: reference=%d CBS=%d", caseID, len(referenceResponse.Columns), len(cbsResponse.Columns))
	}
	for i := range referenceResponse.Columns {
		if referenceResponse.Columns[i].Name != cbsResponse.Columns[i].Name {
			t.Fatalf("%s column %d name differs: reference=%q CBS=%q", caseID, i, referenceResponse.Columns[i].Name, cbsResponse.Columns[i].Name)
		}
	}
}

func compareErrors(t *testing.T, ctx context.Context, caseID string, referenceClient, cbsClient *protocol.Client, request protocol.Request) {
	t.Helper()
	_, referenceErr := referenceClient.Call(ctx, request)
	_, cbsErr := cbsClient.Call(ctx, request)
	var referenceRemote, cbsRemote *protocol.RemoteError
	if !errors.As(referenceErr, &referenceRemote) || !errors.As(cbsErr, &cbsRemote) {
		t.Fatalf("%s expected remote errors: reference=%v CBS=%v", caseID, referenceErr, cbsErr)
	}
	if referenceRemote.Code != cbsRemote.Code {
		t.Fatalf("%s primary error differs: reference=%d CBS=%d", caseID, referenceRemote.Code, cbsRemote.Code)
	}
}

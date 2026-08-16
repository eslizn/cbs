package corpus_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/corpus"
	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
	"sync"
)

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate corpus package")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

var (
	cbsRunnerOnce sync.Once
	cbsRunnerPath string
	cbsRunnerErr  error
)

// buildCBSRunner builds the CBS conformance runner once per test binary
// and returns its path. A fresh `go build` per test costs ~1.5s each;
// the cached binary is read-only and safe to share across tests.
func buildCBSRunner(t *testing.T, ctx context.Context) string {
	t.Helper()
	cbsRunnerOnce.Do(func() {
		dir, err := os.MkdirTemp("", "cbs-conformance-runner-*")
		if err != nil {
			cbsRunnerErr = err
			return
		}
		output := filepath.Join(dir, "cbs-conformance-runner")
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

// TestCorpusDifferential runs every pinned public sqllogictest workload
// differentially: each record executes against the official SQLite 3.53.4
// reference runner and against CBS, and results, storage classes, ordering
// and error categories must match. Out-of-scope cases are classified
// exclusions; nothing is skipped.
func TestCorpusDifferential(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)

	for _, name := range corpusFiles(t) {
		name := name
		t.Run(name, func(t *testing.T) {
			runCorpusFile(t, ctx, name, referenceRunner, cbsRunner)
		})
	}
}

func corpusFiles(t *testing.T) []string {
	t.Helper()
	root := filepath.Join(repositoryRoot(t), "internal", "conformance", "corpus", "testdata")
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".test") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	return files
}

func runCorpusFile(t *testing.T, ctx context.Context, name, referenceRunner, cbsRunner string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repositoryRoot(t), "internal", "conformance", "corpus", "testdata", filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := corpus.Parse(name, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Records) == 0 {
		t.Logf("%s: no runnable records for engine %q", name, corpus.Engine)
		return
	}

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
	mustOpen(t, ctx, referenceClient, refPath)
	mustOpen(t, ctx, cbsClient, cbsPath)

	excluded := 0
	run := 0
	for _, record := range parsed.Records {
		if reason, assertion := corpus.Classify(name, record.Line, record.SQL); reason != "" {
			excluded++
			if assertion != "" {
				assertExcluded(t, ctx, record, assertion, cbsClient)
			}
			continue
		}
		run++
		compareRecord(t, ctx, record, referenceClient, cbsClient)
	}

	// Final committed state must be intact on both engines.
	compareQuery(t, ctx, name+":final-integrity", "PRAGMA integrity_check", "", referenceClient, cbsClient)

	t.Logf("%s: %d records run, %d classified out-of-scope exclusions", name, run, excluded)
}

// assertExcluded verifies the CBS behavior promised by an exclusion's
// Assert declaration (see corpus.Exclusion).
func assertExcluded(t *testing.T, ctx context.Context, record corpus.Record, assertion string, cbsClient *protocol.Client) {
	t.Helper()
	op := "exec"
	if record.Kind == corpus.Query {
		op = "query"
	}
	resp, err := cbsClient.Call(ctx, protocol.Request{Op: op, SQL: record.SQL})
	if strings.HasPrefix(assertion, "error ") {
		if err == nil {
			t.Fatalf("%s: exclusion expected error %q, CBS succeeded", record.ID(), assertion)
		}
		var remote *protocol.RemoteError
		if !errors.As(err, &remote) || !strings.Contains(remote.Message, strings.TrimPrefix(assertion, "error ")) {
			t.Fatalf("%s: exclusion error mismatch: want %q, got %v", record.ID(), assertion, err)
		}
		return
	}
	if strings.HasPrefix(assertion, "rows ") {
		if err != nil {
			t.Fatalf("%s: exclusion expected rows, CBS failed: %v", record.ID(), err)
		}
		var got []string
		for _, row := range resp.Rows {
			var parts []string
			for _, v := range row {
				s, e := valueString(v)
				if e != nil {
					t.Fatalf("%s: row encode: %v", record.ID(), e)
				}
				parts = append(parts, s)
			}
			got = append(got, strings.Join(parts, "\t"))
		}
		want := strings.Split(strings.TrimPrefix(assertion, "rows "), "\n")
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("%s: exclusion rows mismatch: want %q, got %q", record.ID(), want, got)
		}
		return
	}
	t.Fatalf("%s: malformed exclusion assertion %q", record.ID(), assertion)
}

func mustOpen(t *testing.T, ctx context.Context, client *protocol.Client, path string) {
	t.Helper()
	if _, err := client.Call(ctx, protocol.Request{Op: "open", Path: path, Mode: "rwc"}); err != nil {
		t.Fatal(err)
	}
}

func compareRecord(t *testing.T, ctx context.Context, record corpus.Record, referenceClient, cbsClient *protocol.Client) {
	t.Helper()
	id := record.ID()
	switch record.Kind {
	case corpus.StatementOK, corpus.StatementError:
		_, refErr := referenceClient.Call(ctx, protocol.Request{Op: "exec", SQL: record.SQL})
		_, cbsErr := cbsClient.Call(ctx, protocol.Request{Op: "exec", SQL: record.SQL})
		if record.Kind == corpus.StatementOK {
			if refErr != nil || cbsErr != nil {
				t.Fatalf("%s: statement ok failed\nSQL: %s\nreference: %v\nCBS: %v", id, record.SQL, refErr, cbsErr)
			}
			// SQLite's sqlite3_changes() keeps the last DML count across
			// DDL statements (CREATE INDEX after an INSERT reports 1);
			// database/sql RowsAffected for DDL is engine-specific and
			// sqllogictest never compares change counts, so only success
			// is compared here.
			return
		}
		if refErr == nil || cbsErr == nil {
			t.Fatalf("%s: statement error mismatch\nSQL: %s\nreference err: %v\nCBS err: %v", id, record.SQL, refErr, cbsErr)
		}
		var refRemote, cbsRemote *protocol.RemoteError
		if !errors.As(refErr, &refRemote) || !errors.As(cbsErr, &cbsRemote) {
			t.Fatalf("%s: expected remote errors: reference=%v CBS=%v", id, refErr, cbsErr)
		}
		if refRemote.Code != cbsRemote.Code {
			t.Fatalf("%s: error code differs: reference=%d CBS=%d\nSQL: %s", id, refRemote.Code, cbsRemote.Code, record.SQL)
		}
		if pattern := record.ErrorPattern; pattern != "" && !patternMatches(pattern, refRemote.Message) {
			t.Fatalf("%s: reference message %q does not match pattern %q", id, refRemote.Message, pattern)
		}
	case corpus.Query:
		compareQuery(t, ctx, id, record.SQL, record.SortMode, referenceClient, cbsClient)
	default:
		t.Fatalf("%s: unknown record kind %d", id, record.Kind)
	}
}

func compareQuery(t *testing.T, ctx context.Context, id, sql, sortMode string, referenceClient, cbsClient *protocol.Client) {
	t.Helper()
	refResponse, refErr := referenceClient.Call(ctx, protocol.Request{Op: "query", SQL: sql})
	cbsResponse, cbsErr := cbsClient.Call(ctx, protocol.Request{Op: "query", SQL: sql})
	if refErr != nil || cbsErr != nil {
		// Query records whose embedded expectations are empty (upstream
		// TBD placeholders) can still fail on both engines; the contract
		// is that CBS fails exactly like the reference.
		var refRemote, cbsRemote *protocol.RemoteError
		if !errors.As(refErr, &refRemote) || !errors.As(cbsErr, &cbsRemote) {
			t.Fatalf("%s: query failure asymmetry\nSQL: %s\nreference: %v\nCBS: %v", id, sql, refErr, cbsErr)
		}
		if refRemote.Code != cbsRemote.Code {
			t.Fatalf("%s: query error code differs: reference=%d CBS=%d\nSQL: %s", id, refRemote.Code, cbsRemote.Code, sql)
		}
		return
	}
	refRows, err := stringRows(refResponse.Rows)
	if err != nil {
		t.Fatalf("%s: reference row encode: %v", id, err)
	}
	cbsRows, err := stringRows(cbsResponse.Rows)
	if err != nil {
		t.Fatalf("%s: CBS row encode: %v", id, err)
	}
	if len(refResponse.Columns) != len(cbsResponse.Columns) {
		t.Fatalf("%s: column count differs: reference=%d CBS=%d\nSQL: %s", id, len(refResponse.Columns), len(cbsResponse.Columns), sql)
	}
	switch sortMode {
	case "rowsort":
		sort.Slice(refRows, func(i, j int) bool { return rowKey(refRows[i]) < rowKey(refRows[j]) })
		sort.Slice(cbsRows, func(i, j int) bool { return rowKey(cbsRows[i]) < rowKey(cbsRows[j]) })
	case "valuesort":
		refRows = sortedValues(refRows)
		cbsRows = sortedValues(cbsRows)
	}
	if !reflect.DeepEqual(refRows, cbsRows) {
		t.Fatalf("%s: rows differ (sort=%q)\nSQL: %s\nreference: %v\nCBS: %v", id, sortMode, sql, refRows, cbsRows)
	}
}

func patternMatches(pattern, message string) bool {
	if re, err := regexp.Compile(pattern); err == nil {
		return re.MatchString(message)
	}
	return strings.Contains(message, pattern)
}

func rowKey(row []string) string { return strings.Join(row, "\x1f") }

func sortedValues(rows [][]string) [][]string {
	var values []string
	for _, row := range rows {
		values = append(values, row...)
	}
	sort.Strings(values)
	result := make([][]string, 0, len(values))
	for _, v := range values {
		result = append(result, []string{v})
	}
	return result
}

func stringRows(rows [][]protocol.Value) ([][]string, error) {
	result := make([][]string, len(rows))
	for i, row := range rows {
		result[i] = make([]string, len(row))
		for j, value := range row {
			s, err := valueString(value)
			if err != nil {
				return nil, err
			}
			result[i][j] = s
		}
	}
	return result, nil
}

// valueString renders a protocol value in the canonical sqllogictest form.
// Both engines are rendered with the same function, so exact values
// (including REAL bit patterns) compare identically.
func valueString(value protocol.Value) (string, error) {
	switch value.Type {
	case "null":
		return "NULL", nil
	case "integer":
		return value.Integer, nil
	case "real":
		bits, err := strconv.ParseUint(value.RealBits, 16, 64)
		if err != nil {
			return "", fmt.Errorf("bad real bits %q: %w", value.RealBits, err)
		}
		return strconv.FormatFloat(math.Float64frombits(bits), 'g', -1, 64), nil
	case "text":
		data, err := value.Bytes()
		if err != nil {
			return "", err
		}
		return string(data), nil
	case "blob":
		data, err := value.Bytes()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("X\x27%x\x27", data), nil
	default:
		return "", fmt.Errorf("unexpected value type %q", value.Type)
	}
}

func TestCorpusParserRejectsMalformed(t *testing.T) {
	t.Parallel()
	if _, err := corpus.Parse("bad.test", []byte("statement maybe\nSELECT 1\n")); err == nil {
		t.Fatal("expected parse error for unknown statement kind")
	}
	if _, err := corpus.Parse("bad.test", []byte("query I\nSELECT 1\n----\n1\n")); err == nil {
		t.Fatal("expected parse error for malformed query header")
	}
}

func TestCorpusParserEngineFiltering(t *testing.T) {
	t.Parallel()
	data := []byte("onlyif mssql\nhalt\nstatement ok\nCREATE TABLE t(a)\n\nskipif mysql\nskipif oracle\nquery I nosort\nSELECT 1\n----\n1\n")
	f, err := corpus.Parse("filter.test", data)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Records) != 2 {
		t.Fatalf("records = %d, want 2", len(f.Records))
	}
	if f.Records[0].Kind != corpus.StatementOK || f.Records[0].SQL != "CREATE TABLE t(a)" {
		t.Fatalf("unexpected first record: %+v", f.Records[0])
	}
	if f.Records[1].Kind != corpus.Query || f.Records[1].SQL != "SELECT 1" {
		t.Fatalf("unexpected record: %+v", f.Records[0])
	}
}

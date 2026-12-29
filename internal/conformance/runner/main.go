// Command runner exposes CBS through the compatibility
// JSON-lines protocol. It is a test helper, not a production command.
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/internal/conformance/protocol"
)

type prepared struct {
	stmt *sql.Stmt
	sql  string
}

type runner struct {
	db           *sql.DB
	path         string
	mode         string
	nextHandle   int
	prepared     map[int]prepared
	totalChanges int64
	lastInsertID int64
	autocommit   bool
	explicitTx   bool
	savepoints   []string
}

func main() {
	r := &runner{nextHandle: 1000, prepared: make(map[int]prepared), autocommit: true}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var request protocol.Request
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			_ = encoder.Encode(protocol.Response{ID: request.ID, Code: 1, ExtendedCode: 1, Message: "invalid JSON request: " + err.Error()})
			continue
		}
		response, keepRunning := r.handle(context.Background(), request)
		_ = encoder.Encode(response)
		if !keepRunning {
			break
		}
	}
	_ = r.close()
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func (r *runner) base(id int64) protocol.Response {
	return protocol.Response{
		ID:              id,
		OK:              true,
		LastInsertRowID: strconv.FormatInt(r.lastInsertID, 10),
		TotalChanges:    r.totalChanges,
		Autocommit:      r.autocommit,
		Columns:         []protocol.Column{},
		Rows:            [][]protocol.Value{},
	}
}

func failure(id int64, err error) protocol.Response {
	structured := errs.As("", err)
	return protocol.Response{
		ID:                id,
		OK:                false,
		Code:              int(structured.Code),
		ExtendedCode:      int(structured.ExtendedCode),
		Message:           err.Error(),
		Retryable:         structured.Retryable,
		TransactionEffect: structured.TxEffect.String(),
	}
}

func (r *runner) handle(ctx context.Context, request protocol.Request) (protocol.Response, bool) {
	switch request.Op {
	case "open":
		if err := r.open(request.Path, request.Mode); err != nil {
			return failure(request.ID, err), true
		}
		return r.base(request.ID), true
	case "close":
		if err := r.close(); err != nil {
			return failure(request.ID, err), true
		}
		return r.base(request.ID), true
	case "reopen":
		path, mode := r.path, r.mode
		if err := r.close(); err != nil {
			return failure(request.ID, err), true
		}
		if err := r.open(path, mode); err != nil {
			return failure(request.ID, err), true
		}
		return r.base(request.ID), true
	case "exec":
		return r.exec(ctx, request), true
	case "query":
		return r.query(ctx, request, nil), true
	case "prepare":
		if r.db == nil {
			return failure(request.ID, errors.New("database is not open")), true
		}
		stmt, err := r.db.PrepareContext(ctx, request.SQL)
		if err != nil {
			return failure(request.ID, err), true
		}
		r.nextHandle++
		r.prepared[r.nextHandle] = prepared{stmt: stmt, sql: request.SQL}
		response := r.base(request.ID)
		response.Handle = r.nextHandle
		return response, true
	case "step":
		item, ok := r.prepared[request.Handle]
		if !ok {
			return failure(request.ID, errors.New("unknown prepared handle")), true
		}
		if returnsRows(item.sql) {
			request.SQL = item.sql
			return r.query(ctx, request, item.stmt), true
		}
		return r.execPrepared(ctx, request, item.stmt), true
	case "reset":
		if _, ok := r.prepared[request.Handle]; !ok {
			return failure(request.ID, errors.New("unknown prepared handle")), true
		}
		return r.base(request.ID), true
	case "finalize":
		item, ok := r.prepared[request.Handle]
		if !ok {
			return failure(request.ID, errors.New("unknown prepared handle")), true
		}
		delete(r.prepared, request.Handle)
		if err := item.stmt.Close(); err != nil {
			return failure(request.ID, err), true
		}
		return r.base(request.ID), true
	case "checkpoint":
		return failure(request.ID, errors.New("CBS checkpoint protocol is not implemented")), true
	case "shutdown":
		return r.base(request.ID), false
	default:
		return failure(request.ID, fmt.Errorf("unknown operation %q", request.Op)), true
	}
}

func (r *runner) open(path, mode string) error {
	if path == "" {
		return errors.New("database path is required")
	}
	if mode == "" {
		mode = "rwc"
	}
	dsn := path
	switch mode {
	case "ro", "rw", "rwc":
		dsn += "?mode=" + mode
	default:
		return fmt.Errorf("unknown open mode %q", mode)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return err
	}
	r.db = db
	r.path = path
	r.mode = mode
	r.autocommit = true
	r.explicitTx = false
	r.savepoints = nil
	return nil
}

func (r *runner) close() error {
	for handle, item := range r.prepared {
		_ = item.stmt.Close()
		delete(r.prepared, handle)
	}
	if r.db == nil {
		return nil
	}
	err := r.db.Close()
	r.db = nil
	r.autocommit = true
	r.explicitTx = false
	r.savepoints = nil
	return err
}

func requestArgs(values []protocol.Value) ([]any, error) {
	args := make([]any, len(values))
	for i, value := range values {
		var converted any
		switch value.Type {
		case "null":
			converted = nil
		case "integer":
			integer, err := strconv.ParseInt(value.Integer, 10, 64)
			if err != nil {
				return nil, err
			}
			converted = integer
		case "real":
			bits, err := strconv.ParseUint(value.RealBits, 16, 64)
			if err != nil {
				return nil, err
			}
			converted = math.Float64frombits(bits)
		case "text", "blob":
			bytes, err := hex.DecodeString(value.BytesHex)
			if err != nil {
				return nil, err
			}
			if value.Type == "text" {
				converted = string(bytes)
			} else {
				converted = bytes
			}
		default:
			return nil, fmt.Errorf("unknown argument type %q", value.Type)
		}
		if value.Name != "" {
			converted = sql.Named(strings.TrimLeft(value.Name, ":@$"), converted)
		}
		args[i] = converted
	}
	return args, nil
}

func (r *runner) exec(ctx context.Context, request protocol.Request) protocol.Response {
	if r.db == nil {
		return failure(request.ID, errors.New("database is not open"))
	}
	args, err := requestArgs(request.Args)
	if err != nil {
		return failure(request.ID, err)
	}
	upper := strings.ToUpper(request.SQL)
	if strings.Contains(upper, " RETURNING ") || isPragmaRead(upper) {
		// Statements that produce result rows (RETURNING, PRAGMA reads)
		// surface them through the query path.
		request.Args = request.Args[:0]
		return r.query(ctx, request, nil)
	}
	result, err := r.db.ExecContext(ctx, request.SQL, args...)
	if err != nil {
		return failure(request.ID, err)
	}
	return r.recordResult(request.ID, request.SQL, result)
}

func (r *runner) execPrepared(ctx context.Context, request protocol.Request, stmt *sql.Stmt) protocol.Response {
	args, err := requestArgs(request.Args)
	if err != nil {
		return failure(request.ID, err)
	}
	result, err := stmt.ExecContext(ctx, args...)
	if err != nil {
		return failure(request.ID, err)
	}
	return r.recordResult(request.ID, "", result)
}

func (r *runner) recordResult(id int64, statement string, result sql.Result) protocol.Response {
	rows, _ := result.RowsAffected()
	lastID, _ := result.LastInsertId()
	r.totalChanges += rows
	if lastID != 0 {
		r.lastInsertID = lastID
	}
	r.trackTransaction(statement)
	response := r.base(id)
	response.Changes = rows
	return response
}

func (r *runner) query(ctx context.Context, request protocol.Request, stmt *sql.Stmt) protocol.Response {
	if r.db == nil {
		return failure(request.ID, errors.New("database is not open"))
	}
	args, err := requestArgs(request.Args)
	if err != nil {
		return failure(request.ID, err)
	}
	var rows *sql.Rows
	if stmt == nil {
		rows, err = r.db.QueryContext(ctx, request.SQL, args...)
	} else {
		rows, err = stmt.QueryContext(ctx, args...)
	}
	if err != nil {
		return failure(request.ID, err)
	}
	defer rows.Close()
	columns, err := rows.ColumnTypes()
	if err != nil {
		return failure(request.ID, err)
	}
	response := r.base(request.ID)
	response.Columns = make([]protocol.Column, len(columns))
	for i, column := range columns {
		response.Columns[i] = protocol.Column{Name: column.Name()}
		if databaseType := column.DatabaseTypeName(); databaseType != "" {
			response.Columns[i].DeclType = &databaseType
		}
	}
	for rows.Next() {
		values := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return failure(request.ID, err)
		}
		row := make([]protocol.Value, len(values))
		for i, value := range values {
			row[i], err = responseValue(value)
			if err != nil {
				return failure(request.ID, err)
			}
		}
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return failure(request.ID, err)
	}
	return response
}

func responseValue(value any) (protocol.Value, error) {
	switch value := value.(type) {
	case nil:
		return protocol.Null(), nil
	case int64:
		return protocol.Integer(value), nil
	case float64:
		return protocol.Real(value), nil
	case string:
		return protocol.Text(value), nil
	case []byte:
		return protocol.Blob(value), nil
	default:
		return protocol.Value{}, fmt.Errorf("unsupported result type %T", value)
	}
}

func returnsRows(statement string) bool {
	upper := strings.ToUpper(strings.TrimSpace(statement))
	if strings.Contains(upper, " RETURNING ") {
		return true
	}
	for _, prefix := range []string{"SELECT", "VALUES", "PRAGMA", "EXPLAIN"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	if strings.HasPrefix(upper, "WITH") {
		// WITH may prefix a SELECT (rows) or DML (no rows). Strip the
		// parenthesized CTE bodies and check the leading keyword.
		rest := strings.TrimSpace(stripParens(upper))
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "WITH"))
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "RECURSIVE"))
		return strings.HasPrefix(rest, "SELECT")
	}
	return false
}

// isPragmaRead reports whether the statement is a PRAGMA read (no '='
// assignment) that returns one row, or a busy_timeout assignment (which
// also returns the value).
func isPragmaRead(upper string) bool {
	if !strings.HasPrefix(strings.TrimSpace(upper), "PRAGMA") {
		return false
	}
	if strings.Contains(upper, "BUSY_TIMEOUT") {
		return true
	}
	return !strings.Contains(upper, "=")
}

// stripParens removes every balanced parenthesized group, keeping the
// text outside them (used to find the body keyword after a WITH list).
func stripParens(s string) string {
	depth := 0
	var out []byte
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				out = append(out, s[i])
			}
		}
	}
	return string(out)
}

func (r *runner) trackTransaction(statement string) {
	upper := strings.ToUpper(strings.TrimSpace(statement))
	switch {
	case strings.HasPrefix(upper, "BEGIN"):
		r.explicitTx = true
		r.autocommit = false
	case strings.HasPrefix(upper, "SAVEPOINT"):
		fields := strings.Fields(upper)
		if len(fields) >= 2 {
			r.savepoints = append(r.savepoints, fields[len(fields)-1])
		}
		r.autocommit = false
	case strings.HasPrefix(upper, "ROLLBACK TO"):
		// ROLLBACK TO keeps the named savepoint and transaction active.
		fields := strings.Fields(upper)
		if len(fields) >= 3 {
			name := fields[len(fields)-1]
			for i := len(r.savepoints) - 1; i >= 0; i-- {
				if r.savepoints[i] == name {
					r.savepoints = r.savepoints[:i+1]
					break
				}
			}
		}
		r.autocommit = false
	case strings.HasPrefix(upper, "RELEASE"):
		fields := strings.Fields(upper)
		if len(fields) >= 2 {
			name := fields[len(fields)-1]
			for i := len(r.savepoints) - 1; i >= 0; i-- {
				if r.savepoints[i] == name {
					r.savepoints = r.savepoints[:i]
					break
				}
			}
		}
		r.autocommit = !r.explicitTx && len(r.savepoints) == 0
	case strings.HasPrefix(upper, "COMMIT"), strings.HasPrefix(upper, "END"), strings.HasPrefix(upper, "ROLLBACK"):
		r.explicitTx = false
		r.savepoints = nil
		r.autocommit = true
	}
}

var _ io.Writer = os.Stdout

// Command cbs is a CLI for interactive SQLite database access, similar to
// the sqlite3 CLI. It opens a local SQLite .db file or a CBS container and
// provides a REPL for SQL queries.
//
// Usage:
//
//	cbs -s /path/to/file.db
//	cbs --source s3:///path/to/container?db=app.db&mode=rw
//	cbs daemon [options]
//
// Meta-commands (dot-prefixed):
//
//	.tables, .schema, .indexes, .databases, .help, .quit
//	.schema [table]  show CREATE TABLE SQL for one table
//	.indexes [table] list indexes for a table
//	.databases       list attached databases
//	.help            show help
//	.quit / .exit    exit
package main

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"unicode"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/internal/logging"
	"github.com/eslizn/cbs/sql/lexer"
)

func main() {
	if err := newCommand().Run(context.Background(), os.Args); err != nil {
		logging.New(os.Stderr, slog.LevelInfo, "cbs").Error("command failed", "error", err)
		os.Exit(1)
	}
}

type repl struct {
	db *sql.DB
}

func (r *repl) runScanner() {
	ctx := context.Background()
	scanner := bufio.NewScanner(os.Stdin)
	// Allow long SQL lines (default is 64 KiB).
	scanner.Buffer(make([]byte, 0, 1<<20), 16<<20)
	var buf strings.Builder
	prompt := "cbs> "

	fmt.Fprint(os.Stdout, prompt)
	for scanner.Scan() {
		line := scanner.Text()

		// Meta-commands start with dot only at the beginning of a new command.
		if strings.HasPrefix(line, ".") && buf.Len() == 0 {
			if r.handleDot(ctx, line) {
				return
			}
			fmt.Fprint(os.Stdout, prompt)
			continue
		}

		// Continuation prompt for multi-line input.
		if buf.Len() > 0 {
			fmt.Fprint(os.Stdout, "  ...> ")
		}

		buf.WriteString(line)
		buf.WriteByte('\n')

		// Execute when buffer ends with a complete statement.
		s := strings.TrimSpace(buf.String())
		if stmtComplete(s) {
			stmts := splitStmts(s)
			for _, sqlText := range stmts {
				sqlText = strings.TrimSpace(sqlText)
				if sqlText != "" {
					r.execute(ctx, sqlText)
				}
			}
			buf.Reset()
			fmt.Fprint(os.Stdout, prompt)
		}
	}

	// Execute any remaining un-terminated SQL (for piped input without
	// trailing semicolon).
	if buf.Len() > 0 {
		s := strings.TrimSpace(buf.String())
		stmts := splitStmts(s)
		for _, sqlText := range stmts {
			sqlText = strings.TrimSpace(sqlText)
			if sqlText != "" {
				r.execute(ctx, sqlText)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "Input error: %v\n", err)
	}

	fmt.Fprintln(os.Stdout)
}

// handleDot executes a dot meta-command and returns true if the REPL should exit.
func (r *repl) handleDot(ctx context.Context, line string) bool {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return false
	}
	cmd := strings.ToLower(parts[0])
	switch cmd {
	case ".quit", ".exit":
		fmt.Fprintln(os.Stdout, "Bye.")
		return true
	case ".tables":
		r.queryRows(ctx, "SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name")
	case ".schema":
		if len(parts) > 1 {
			name := parts[1]
			// Only allow valid identifier characters to prevent SQL injection.
			if !isValidIdent(name) {
				fmt.Fprintf(os.Stdout, "Error: invalid table name %q\n", name)
				return false
			}
			r.queryRows(ctx, fmt.Sprintf("SELECT sql FROM sqlite_schema WHERE name='%s'", name))
		} else {
			r.queryRows(ctx, "SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY name")
		}
	case ".indexes":
		if len(parts) > 1 {
			name := parts[1]
			if !isValidIdent(name) {
				fmt.Fprintf(os.Stdout, "Error: invalid table name %q\n", name)
				return false
			}
			r.queryRows(ctx, fmt.Sprintf("SELECT name FROM sqlite_schema WHERE type='index' AND tbl_name='%s' ORDER BY name", name))
		} else {
			r.queryRows(ctx, "SELECT name, tbl_name FROM sqlite_schema WHERE type='index' ORDER BY tbl_name, name")
		}
	case ".databases":
		r.queryRows(ctx, "PRAGMA database_list")

	case ".help":
		fmt.Fprintln(os.Stdout, "CBS CLI — interactive CBS database access.")
		fmt.Fprintln(os.Stdout)
		fmt.Fprintln(os.Stdout, "Meta-commands:")
		fmt.Fprintln(os.Stdout, "  .tables          list all tables")
		fmt.Fprintln(os.Stdout, "  .schema [name]   show CREATE TABLE SQL")
		fmt.Fprintln(os.Stdout, "  .indexes [name]  list indexes")
		fmt.Fprintln(os.Stdout, "  .databases       list attached databases")
		fmt.Fprintln(os.Stdout, "  .help            show this help")
		fmt.Fprintln(os.Stdout, "  .quit / .exit    exit")
		fmt.Fprintln(os.Stdout)
		fmt.Fprintln(os.Stdout, "Type SQL statements ending with ; to execute them.")
	default:
		fmt.Fprintf(os.Stdout, "Unknown command: %s  (use .help for help)\n", cmd)
	}
	return false
}

func (r *repl) execute(ctx context.Context, sqlText string) {
	if isQueryStmt(sqlText) {
		r.queryRows(ctx, sqlText)
		return
	}

	res, err := r.db.ExecContext(ctx, sqlText)
	if err != nil {
		fmt.Fprintf(os.Stdout, "Error: %v\n", err)
		return
	}
	n, err := res.RowsAffected()
	if err == nil && n > 0 {
		fmt.Fprintf(os.Stdout, "%d row(s) affected\n", n)
	} else {
		fmt.Fprintln(os.Stdout, "OK")
	}
}

// isQueryStmt reports whether sqlText returns result rows (handling leading
// comments, WITH ... DML, and DML ... RETURNING).
func isQueryStmt(sqlText string) bool {
	l := lexer.New(sqlText)
	first := l.Next()
	if first.Kind == lexer.TokEOF {
		return false
	}
	if first.Kind == lexer.TokLParen {
		return true
	}
	if first.Kind != lexer.TokKeyword {
		return false
	}
	switch first.UpperValue() {
	case "SELECT", "VALUES", "PRAGMA", "EXPLAIN":
		return true
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return hasTopLevelReturning(l)
	case "WITH":
		// Skip CTE definitions (at paren depth 0) until the main statement verb.
		depth := 0
		for {
			tk := l.Next()
			if tk.Kind == lexer.TokEOF {
				return false
			}
			switch tk.Kind {
			case lexer.TokLParen:
				depth++
			case lexer.TokRParen:
				if depth > 0 {
					depth--
				}
			case lexer.TokKeyword:
				if depth != 0 {
					continue
				}
				switch tk.UpperValue() {
				case "SELECT", "VALUES":
					return true
				case "INSERT", "UPDATE", "DELETE", "REPLACE":
					return hasTopLevelReturning(l)
				}
			}
		}
	}
	return false
}

func hasTopLevelReturning(l *lexer.Lexer) bool {
	depth := 0
	for {
		tk := l.Next()
		if tk.Kind == lexer.TokEOF {
			return false
		}
		switch tk.Kind {
		case lexer.TokLParen:
			depth++
		case lexer.TokRParen:
			if depth > 0 {
				depth--
			}
		case lexer.TokKeyword:
			if depth == 0 && tk.UpperValue() == "RETURNING" {
				return true
			}
		}
	}
}

// scanStmts scans s into individual statements respecting quotes, comments,
// and CREATE TRIGGER ... BEGIN ... END blocks, and reports whether s ends
// cleanly at a top-level statement terminator.
func scanStmts(s string) ([]string, bool) {
	var stmts []string
	var current strings.Builder

	// Track per-statement trigger state so semicolons inside
	// CREATE [TEMP|TEMPORARY] TRIGGER ... BEGIN ... END; do not split.
	var stmtHead []string
	isTrigger := false
	inTriggerBody := false
	caseDepth := 0
	inQuote := byte(0) // '\'', '"', '`', or '['
	inLineComment := false
	inBlockComment := false
	endedWithSemi := false

	resetStmt := func() {
		current.Reset()
		stmtHead = stmtHead[:0]
		isTrigger = false
		inTriggerBody = false
		caseDepth = 0
	}

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inLineComment {
			current.WriteByte(ch)
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			current.WriteByte(ch)
			if ch == '*' && i+1 < len(s) && s[i+1] == '/' {
				current.WriteByte('/')
				i++
				inBlockComment = false
			}
			continue
		}
		if inQuote != 0 {
			current.WriteByte(ch)
			if inQuote == '[' {
				if ch == ']' {
					inQuote = 0
				}
			} else if ch == inQuote {
				if i+1 < len(s) && s[i+1] == inQuote {
					current.WriteByte(s[i+1])
					i++
				} else {
					inQuote = 0
				}
			}
			continue
		}
		if ch == '-' && i+1 < len(s) && s[i+1] == '-' {
			inLineComment = true
			current.WriteString("--")
			i++
			continue
		}
		if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
			inBlockComment = true
			current.WriteString("/*")
			i++
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' || ch == '[' {
			inQuote = ch
			endedWithSemi = false
			current.WriteByte(ch)
			continue
		}
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' {
			start := i
			for i+1 < len(s) {
				n := s[i+1]
				if (n >= 'a' && n <= 'z') || (n >= 'A' && n <= 'Z') || (n >= '0' && n <= '9') || n == '_' {
					i++
				} else {
					break
				}
			}
			word := s[start : i+1]
			upper := strings.ToUpper(word)
			current.WriteString(word)
			endedWithSemi = false
			if len(stmtHead) < 3 {
				stmtHead = append(stmtHead, upper)
				if stmtHead[0] == "CREATE" &&
					((len(stmtHead) >= 2 && stmtHead[1] == "TRIGGER") ||
						(len(stmtHead) >= 3 && (stmtHead[1] == "TEMP" || stmtHead[1] == "TEMPORARY") && stmtHead[2] == "TRIGGER")) {
					isTrigger = true
				}
			}
			if isTrigger {
				switch upper {
				case "BEGIN":
					if !inTriggerBody {
						inTriggerBody = true
					}
				case "CASE":
					if inTriggerBody {
						caseDepth++
					}
				case "END":
					if inTriggerBody {
						if caseDepth > 0 {
							caseDepth--
						} else {
							inTriggerBody = false
						}
					}
				}
			}
			continue
		}
		if ch == ';' && !inTriggerBody {
			stmts = append(stmts, current.String())
			resetStmt()
			endedWithSemi = true
			continue
		}
		if ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			endedWithSemi = false
		}
		current.WriteByte(ch)
	}
	if current.Len() > 0 {
		stmts = append(stmts, current.String())
	}
	complete := endedWithSemi && inQuote == 0 && !inBlockComment && !inTriggerBody
	return stmts, complete
}

// splitStmts splits s into individual SQL statements on top-level semicolons,
// respecting string literals, quoted identifiers, comments, and triggers.
func splitStmts(s string) []string {
	stmts, _ := scanStmts(s)
	return stmts
}

// stmtComplete reports whether s ends with a complete top-level statement.
func stmtComplete(s string) bool {
	_, complete := scanStmts(s)
	return complete
}

func (r *repl) queryRows(ctx context.Context, query string) {
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		fmt.Fprintf(os.Stdout, "Error: %v\n", err)
		return
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		fmt.Fprintf(os.Stdout, "Error: %v\n", err)
		return
	}

	// Read all rows into string slices.
	var data [][]string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			fmt.Fprintf(os.Stdout, "Error: %v\n", err)
			return
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			row[i] = fmtValue(v)
		}
		data = append(data, row)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stdout, "Error: %v\n", err)
		return
	}

	if len(data) == 0 {
		fmt.Fprintln(os.Stdout, "(empty)")
		return
	}

	// Compute column widths.
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = displayWidth(c)
	}
	for _, row := range data {
		for i, v := range row {
			if w := displayWidth(v); w > widths[i] {
				widths[i] = w
			}
		}
	}

	// Print header.
	printRow(os.Stdout, cols, widths)
	printSep(os.Stdout, widths)
	for _, row := range data {
		printRow(os.Stdout, row, widths)
	}
}

func fmtValue(v any) string {
	switch t := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return string(t)
	case int64:
		return fmt.Sprintf("%d", t)
	case float64:
		return fmt.Sprintf("%g", t)
	case string:
		return t
	default:
		return fmt.Sprintf("%v", t)
	}
}

func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		if r == '\t' {
			w += 4
		} else {
			w += runeWidth(r)
		}
	}
	return w
}

func runeWidth(r rune) int {
	if r < 0x20 || r == 0x7f {
		return 0
	}
	if r >= 0x1100 &&
		(r <= 0x115f || r == 0x2329 || r == 0x232a ||
			(r >= 0x2e80 && r <= 0xa4cf) ||
			(r >= 0xac00 && r <= 0xd7a3) ||
			(r >= 0xf900 && r <= 0xfaff) ||
			(r >= 0xff01 && r <= 0xff60) ||
			(r >= 0xffe0 && r <= 0xffe6) ||
			(r >= 0x20000 && r <= 0x2fffd) ||
			(r >= 0x30000 && r <= 0x3fffd)) {
		return 2
	}
	return 1
}

func printRow(w io.Writer, row []string, widths []int) {
	for i, v := range row {
		if i > 0 {
			fmt.Fprint(w, "  ")
		}
		fmt.Fprint(w, v)
		pad := widths[i] - displayWidth(v)
		if i < len(row)-1 {
			// Right-pad all but the last column.
			fmt.Fprint(w, strings.Repeat(" ", pad))
		}
	}
	fmt.Fprintln(w)
}

// encodePath percent-encodes characters that would break DSN parsing (?, &, %,
// #, space) but leaves slashes and other safe characters alone.
func encodePath(path string) string {
	var b strings.Builder
	for _, r := range path {
		switch r {
		case '?', '&', '%', '#', ' ':
			fmt.Fprintf(&b, "%%%02X", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// isValidIdent reports whether s contains only valid SQL identifier
// characters (letters, digits, underscores). Used to sanitise
// meta-command arguments.
func isValidIdent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return true
}

func printSep(w io.Writer, widths []int) {
	for i, wd := range widths {
		if i > 0 {
			fmt.Fprint(w, "  ")
		}
		fmt.Fprint(w, strings.Repeat("─", wd))
	}
	fmt.Fprintln(w)
}

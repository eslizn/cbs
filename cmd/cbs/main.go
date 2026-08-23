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

		// Meta-commands start with dot.
		if strings.HasPrefix(line, ".") {
			r.handleDot(ctx, line)
			buf.Reset()
			fmt.Fprint(os.Stdout, prompt)
			continue
		}

		// Continuation prompt for multi-line input.
		if buf.Len() > 0 {
			fmt.Fprint(os.Stdout, "  ...> ")
		}

		buf.WriteString(line)
		buf.WriteByte(' ')

		// Execute when statement ends with semicolon.
		s := strings.TrimSpace(buf.String())
		if strings.HasSuffix(s, ";") {
			// Split on semicolons to handle multiple statements per line.
			stmts := splitStmts(s)
			for _, sql := range stmts {
				sql = strings.TrimSpace(sql)
				if sql != "" {
					r.execute(ctx, sql)
				}
			}
			buf.Reset()
			fmt.Fprint(os.Stdout, prompt)
		}
	}

	// Execute any remaining un-terminated SQL (for piped input without
	// trailing semicolon).
	if buf.Len() > 0 {
		s := strings.TrimSpace(strings.TrimSuffix(buf.String(), ";"))
		stmts := splitStmts(s)
		for _, sql := range stmts {
			sql = strings.TrimSpace(sql)
			if sql != "" {
				r.execute(ctx, sql)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "Input error: %v\n", err)
	}

	fmt.Fprintln(os.Stdout)
}

func (r *repl) handleDot(ctx context.Context, line string) {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return
	}
	cmd := strings.ToLower(parts[0])
	switch cmd {
	case ".quit", ".exit":
		fmt.Fprintln(os.Stdout, "Bye.")
		os.Exit(0)
	case ".tables":
		r.queryRows(ctx, "SELECT name FROM sqlite_schema WHERE type='table' ORDER BY name")
	case ".schema":
		if len(parts) > 1 {
			name := parts[1]
			// Only allow valid identifier characters to prevent SQL injection.
			if !isValidIdent(name) {
				fmt.Fprintf(os.Stdout, "Error: invalid table name %q\n", name)
				return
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
				return
			}
			r.queryRows(ctx, fmt.Sprintf("SELECT name FROM sqlite_schema WHERE type='index' AND tbl_name='%s' ORDER BY name", name))
		} else {
			r.queryRows(ctx, "SELECT name, tbl_name FROM sqlite_schema WHERE type='index' ORDER BY tbl_name, name")
		}
	case ".databases":
		r.queryRows(ctx, "SELECT 'main' AS name")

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
}

func (r *repl) execute(ctx context.Context, sql string) {
	// Prefer Query for SELECT-like statements; fall back to Exec for DML.
	upper := strings.ToUpper(strings.TrimSpace(sql))
	if isSelect(upper) || isPragma(upper) || isExplain(upper) {
		r.queryRows(ctx, sql)
		return
	}

	res, err := r.db.ExecContext(ctx, sql)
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

// splitStmts splits s into individual SQL statements on semicolons,
// respecting single-quoted string literals (semicolons inside quotes
// are not statement terminators).
func splitStmts(s string) []string {
	var stmts []string
	var current strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\'' {
			// SQL escapes quotes by doubling them (''). If the next char is
			// also a quote, consume both without toggling the quote state.
			if i+1 < len(s) && s[i+1] == '\'' {
				current.WriteString("''")
				i++ // skip the second quote
				continue
			}
			inQuote = !inQuote
			current.WriteByte(ch)
			continue
		}
		if ch == ';' && !inQuote {
			stmts = append(stmts, current.String())
			current.Reset()
			continue
		}
		current.WriteByte(ch)
	}
	// Include trailing content (e.g. empty-string after final ;).
	if current.Len() > 0 || (len(s) > 0 && s[len(s)-1] == ';') {
		stmts = append(stmts, current.String())
	}
	return stmts
}

func isSelect(upper string) bool {
	return strings.HasPrefix(upper, "SELECT") ||
		strings.HasPrefix(upper, "WITH") ||
		strings.HasPrefix(upper, "VALUES") ||
		strings.HasPrefix(upper, "(")
}

func isPragma(upper string) bool {
	return strings.HasPrefix(upper, "PRAGMA")
}

func isExplain(upper string) bool {
	return strings.HasPrefix(upper, "EXPLAIN")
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

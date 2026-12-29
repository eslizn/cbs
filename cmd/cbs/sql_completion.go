package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/ergochat/readline"
)

var sqlKeywords = []string{
	"ABORT", "ACTION", "ADD", "AFTER", "ALL", "ALTER", "ANALYZE", "AND", "AS", "ASC",
	"ATTACH", "AUTOINCREMENT", "BEFORE", "BEGIN", "BETWEEN", "BY", "CASCADE", "CASE",
	"CAST", "CHECK", "COLLATE", "COLUMN", "COMMIT", "CONFLICT", "CONSTRAINT", "CREATE",
	"CROSS", "CURRENT", "CURRENT_DATE", "CURRENT_TIME", "CURRENT_TIMESTAMP", "DATABASE",
	"DEFAULT", "DEFERRABLE", "DEFERRED", "DELETE", "DESC", "DISTINCT", "DO", "DROP",
	"EACH", "ELSE", "END", "ESCAPE", "EXCEPT", "EXCLUDE", "EXCLUSIVE", "EXISTS", "EXPLAIN",
	"FAIL", "FILTER", "FIRST", "FOLLOWING", "FOR", "FOREIGN", "FROM", "FULL", "GENERATED",
	"GLOB", "GROUP", "GROUPS", "HAVING", "IF", "IGNORE", "IMMEDIATE", "IN", "INDEX", "INDEXED",
	"INITIALLY", "INNER", "INSERT", "INSTEAD", "INTERSECT", "INTO", "IS", "ISNULL", "JOIN",
	"KEY", "LAST", "LEFT", "LIKE", "LIMIT", "MATCH", "NATURAL", "NO", "NOT", "NOTHING",
	"NOTNULL", "NULL", "NULLS", "OF", "OFFSET", "ON", "OR", "ORDER", "OTHERS", "OUTER",
	"OVER", "PARTITION", "PLAN", "PRAGMA", "PRECEDING", "PRIMARY", "QUERY", "RAISE", "RANGE",
	"RECURSIVE", "REFERENCES", "REGEXP", "REINDEX", "RELEASE", "RENAME", "REPLACE", "RESTRICT",
	"RETURNING", "RIGHT", "ROLLBACK", "ROW", "ROWS", "SAVEPOINT", "SELECT", "SET", "TABLE",
	"TEMP", "TEMPORARY", "THEN", "TIES", "TO", "TRANSACTION", "TRIGGER", "UNBOUNDED", "UNION",
	"UNIQUE", "UPDATE", "USING", "VACUUM", "VALUES", "VIEW", "VIRTUAL", "WHEN", "WHERE",
	"WINDOW", "WITH", "WITHOUT",
}

var replCommands = []string{".databases", ".exit", ".help", ".indexes", ".quit", ".schema", ".tables"}

type sqlCompleter struct{ db *sql.DB }

func (r *repl) run() {
	if !isInteractiveInput(os.Stdin) {
		r.runScanner()
		return
	}

	history := ""
	if home, err := os.UserHomeDir(); err == nil {
		history = filepath.Join(home, ".cbs_history")
	}
	lineEditor, err := readline.NewFromConfig(&readline.Config{
		Prompt:            "cbs> ",
		HistoryFile:       history,
		HistorySearchFold: true,
		AutoComplete:      &sqlCompleter{db: r.db},
		InterruptPrompt:   "^C",
		EOFPrompt:         "exit",
		Undo:              true,
	})
	if err != nil {
		r.runScanner()
		return
	}
	defer lineEditor.Close()

	ctx := context.Background()
	var buf strings.Builder
	for {
		line, readErr := lineEditor.Readline()
		if readErr == readline.ErrInterrupt {
			buf.Reset()
			lineEditor.SetPrompt("cbs> ")
			continue
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			fmt.Fprintf(os.Stderr, "Input error: %v\n", readErr)
			break
		}
		if strings.HasPrefix(line, ".") && buf.Len() == 0 {
			if r.handleDot(ctx, line) {
				return
			}
			lineEditor.SetPrompt("cbs> ")
			continue
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
		s := strings.TrimSpace(buf.String())
		stmts, complete, pending := scanSQL(s)
		if complete {
			for _, stmt := range stmts {
				if stmt = strings.TrimSpace(stmt); stmt != "" {
					r.execute(ctx, stmt)
				}
			}
			buf.Reset()
			lineEditor.SetPrompt("cbs> ")
		} else if !pending && len(stmts) == 0 {
			buf.Reset()
			lineEditor.SetPrompt("cbs> ")
		} else {
			lineEditor.SetPrompt("  ...> ")
		}
	}
	if buf.Len() > 0 {
		for _, stmt := range splitStmts(strings.TrimSpace(buf.String())) {
			if stmt = strings.TrimSpace(stmt); stmt != "" {
				r.execute(ctx, stmt)
			}
		}
	}
}

func isInteractiveInput(file *os.File) bool {
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func (c *sqlCompleter) Do(line []rune, pos int) ([][]rune, int) {
	if pos < 0 || pos > len(line) {
		return nil, 0
	}
	text := string(line[:pos])
	if strings.Contains(text, "--") {
		return nil, 0
	}
	prefix := currentToken(text)
	trimmedLeft := strings.TrimLeftFunc(text, unicode.IsSpace)
	if strings.HasPrefix(trimmedLeft, ".") {
		if strings.IndexFunc(trimmedLeft, unicode.IsSpace) >= 0 {
			// After ".schema " or ".indexes ", complete schema object names.
			fields := strings.Fields(trimmedLeft)
			cmd := strings.ToLower(fields[0])
			if cmd == ".schema" || cmd == ".indexes" {
				return completeCandidates(c.schemaObjectCandidates(), prefix)
			}
			return nil, 0
		}
		commands := make([]string, len(replCommands))
		for i, command := range replCommands {
			commands[i] = strings.TrimPrefix(command, ".")
		}
		return completeCandidates(commands, prefix)
	}
	candidates := append([]string(nil), sqlKeywords...)
	candidates = append(candidates, c.schemaCandidates()...)
	return completeCandidates(uniqueStrings(candidates), prefix)
}

func (c *sqlCompleter) schemaObjectCandidates() []string {
	if c == nil || c.db == nil {
		return nil
	}
	rows, err := c.db.QueryContext(context.Background(), `SELECT name FROM sqlite_schema WHERE name IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var objects []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			objects = append(objects, name)
		}
	}
	return uniqueStrings(objects)
}

func currentToken(line string) string {
	runes := []rune(line)
	start := len(runes)
	for start > 0 && isIdentifierRune(runes[start-1]) {
		start--
	}
	return string(runes[start:])
}

func isIdentifierRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$'
}

func completeCandidates(candidates []string, prefix string) ([][]rune, int) {
	upperPrefix := strings.ToUpper(prefix)
	prefixRunes := []rune(prefix)
	result := make([][]rune, 0)
	for _, candidate := range candidates {
		candidateRunes := []rune(candidate)
		if !strings.HasPrefix(strings.ToUpper(candidate), upperPrefix) || len(candidateRunes) < len(prefixRunes) {
			continue
		}
		result = append(result, candidateRunes[len(prefixRunes):])
	}
	return result, len(prefixRunes)
}

func (c *sqlCompleter) schemaCandidates() []string {
	if c == nil || c.db == nil {
		return nil
	}
	rows, err := c.db.QueryContext(context.Background(), `SELECT name FROM sqlite_schema WHERE name IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil
	}
	var objects []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			continue
		}
		objects = append(objects, name)
	}
	rows.Close()
	names := append([]string(nil), objects...)
	for _, name := range objects {
		cols, err := c.db.QueryContext(context.Background(), `PRAGMA table_info(`+quoteIdentifier(name)+`)`)
		if err != nil {
			continue
		}
		for cols.Next() {
			var cid int
			var column string
			var ignored any
			if cols.Scan(&cid, &column, &ignored, &ignored, &ignored, &ignored) == nil {
				names = append(names, column)
			}
		}
		cols.Close()
	}
	return uniqueStrings(names)
}

func quoteIdentifier(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		key := strings.ToUpper(value)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

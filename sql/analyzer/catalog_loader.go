package analyzer

import (
	"fmt"
	"strings"

	"github.com/eslizn/cbs/sql/lexer"
)

// ParseCreateTable extracts the column list (name + declared type) from a
// CREATE TABLE statement. Needs the column-name + affinity-deriving
// type-name info; it ignores constraints, defaults, foreign keys, etc.
//
// Accepted shape (coarse):
//
//	CREATE TABLE [IF NOT EXISTS] [schema.]name
//	    (col1 [TYPE [LEN[,LEN]]] [constraints...],
//	     col2 ..., ...)
//	    [WITHOUT ROWID];
//
// Constraints can be column-level (NOT NULL, DEFAULT ..., PRIMARY KEY,
// REFERENCES, ...) or table-level (PRIMARY KEY (...), FOREIGN KEY ...,
// CHECK (...), UNIQUE (...)). We recognise table-level constraints by
// their leading keyword and skip them.
func ParseCreateTable(sql string) (string, []Column, error) {
	l := lexer.New(sql)

	if !expectKw(l, "CREATE") {
		return "", nil, fmt.Errorf("expected CREATE, got %s", peekValue(l))
	}
	// Ignore TEMP / TEMPORARY.
	switch peekUpper(l) {
	case "TEMP", "TEMPORARY":
		l.Next()
	}
	if !expectKw(l, "TABLE") {
		return "", nil, fmt.Errorf("expected TABLE")
	}
	// IF NOT EXISTS
	if peekUpper(l) == "IF" {
		l.Next()
		if !expectKw(l, "NOT") || !expectKw(l, "EXISTS") {
			return "", nil, fmt.Errorf("expected NOT EXISTS")
		}
	}
	// Table name (may be schema-qualified).
	tk := l.Next()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return "", nil, fmt.Errorf("expected table name")
	}
	name := tk.Value
	if l.Peek().Kind == lexer.TokDot {
		l.Next()
		nameTk := l.Next()
		if nameTk.Kind != lexer.TokIdent && nameTk.Kind != lexer.TokKeyword {
			return "", nil, fmt.Errorf("expected table name after '.'")
		}
		name = nameTk.Value
	}

	if l.Peek().Kind != lexer.TokLParen {
		return name, nil, fmt.Errorf("expected '(' after table name")
	}
	l.Next() // (

	var cols []Column
	for {
		if l.Peek().Kind == lexer.TokRParen {
			break
		}
		// Detect a table-level constraint vs a column definition.
		// Quoted identifiers (TokIdent) like "check" or "primary" are column
		// names, not table-level constraints.
		if l.Peek().Kind == lexer.TokKeyword && isTableConstraintStart(l.Peek().UpperValue()) {
			if err := skipColumnConstraints(l); err != nil {
				return name, cols, err
			}
			if l.Peek().Kind == lexer.TokComma {
				l.Next()
				continue
			}
			break
		}
		col, err := parseColumnDef(l)
		if err != nil {
			return name, cols, err
		}
		cols = append(cols, col)

		if l.Peek().Kind == lexer.TokComma {
			l.Next()
			continue
		}
		break
	}
	if l.Peek().Kind != lexer.TokRParen {
		return name, cols, fmt.Errorf("expected ')'")
	}
	return name, cols, nil
}

func isTableConstraintStart(upper string) bool {
	switch upper {
	case "PRIMARY", "FOREIGN", "UNIQUE", "CHECK", "CONSTRAINT":
		return true
	}
	return false
}

// parseColumnDef reads:
//
//	name [TYPE-NAME] [TYPE-LEN] [constraint-tokens...]
//
// and returns the (name, affinity). It then consumes anything up to the
// next "," or ")" at parenthesis depth 0.
func parseColumnDef(l *lexer.Lexer) (Column, error) {
	tk := l.Next()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return Column{}, fmt.Errorf("expected column name (got %s %q)", tk.Kind, tk.Value)
	}
	col := Column{Name: tk.Value}

	// Type name: zero or more keyword/ident tokens up until "(", "," or ")"
	// or until we recognise a constraint keyword.
	var typeWords []string
	for {
		next := l.Peek()
		if next.Kind == lexer.TokComma || next.Kind == lexer.TokRParen {
			break
		}
		if next.Kind == lexer.TokLParen {
			// Type length: ignore.
			l.Next()
			if err := skipBalancedAt(l); err != nil {
				return col, err
			}
			continue
		}
		if next.Kind != lexer.TokIdent && next.Kind != lexer.TokKeyword {
			break
		}
		upper := next.UpperValue()
		if next.Kind == lexer.TokKeyword && isColumnConstraintStart(upper) {
			break
		}
		typeWords = append(typeWords, upper)
		l.Next()
		// Type names like "DOUBLE PRECISION" are two words; we let the loop
		// continue collecting until it hits a constraint or punctuation.
	}
	col.Affinity = AffinityForDeclType(strings.Join(typeWords, " "))
	col.DeclType = strings.Join(typeWords, " ")

	// Scan column-level constraints up to the next "," or ")" at depth 0,
	// extracting any top-level COLLATE clause regardless of constraint order
	// (e.g., "TEXT NOT NULL COLLATE NOCASE").
	collation, err := scanColumnConstraints(l)
	if err != nil {
		return col, err
	}
	col.Collation = collation
	return col, nil
}

func isColumnConstraintStart(upper string) bool {
	switch upper {
	case "CONSTRAINT", "PRIMARY", "NOT", "NULL", "UNIQUE", "CHECK",
		"DEFAULT", "COLLATE", "REFERENCES", "GENERATED", "AUTOINCREMENT":
		return true
	}
	return false
}

// skipColumnConstraints consumes tokens until the next "," / ")" at depth 0.
func skipColumnConstraints(l *lexer.Lexer) error {
	_, err := scanColumnConstraints(l)
	return err
}

// scanColumnConstraints consumes tokens until the next "," / ")" at depth 0
// and returns the last top-level COLLATE name encountered (or "").
func scanColumnConstraints(l *lexer.Lexer) (string, error) {
	depth := 0
	collation := ""
	for {
		tk := l.Peek()
		switch tk.Kind {
		case lexer.TokEOF:
			return collation, nil
		case lexer.TokLParen:
			depth++
			l.Next()
		case lexer.TokRParen:
			if depth == 0 {
				return collation, nil
			}
			depth--
			l.Next()
		case lexer.TokComma:
			if depth == 0 {
				return collation, nil
			}
			l.Next()
		default:
			if depth == 0 && tk.Kind == lexer.TokKeyword && tk.UpperValue() == "COLLATE" {
				l.Next()
				nameTk := l.Peek()
				if nameTk.Kind == lexer.TokIdent || nameTk.Kind == lexer.TokKeyword {
					l.Next()
					collation = nameTk.UpperValue()
				}
				continue
			}
			l.Next()
		}
	}
}

// skipBalanced consumes a parenthesised group up to the matching paren at
// depth 0. The opening paren must already be consumed.
func skipBalancedAt(l *lexer.Lexer) error {
	depth := 1
	for depth > 0 {
		tk := l.Next()
		switch tk.Kind {
		case lexer.TokEOF:
			return fmt.Errorf("unbalanced parens")
		case lexer.TokLParen:
			depth++
		case lexer.TokRParen:
			depth--
		}
	}
	return nil
}

// helpers

func expectKw(l *lexer.Lexer, upper string) bool {
	tk := l.Peek()
	if tk.Kind == lexer.TokKeyword && tk.UpperValue() == upper {
		l.Next()
		return true
	}
	return false
}

func peekUpper(l *lexer.Lexer) string {
	tk := l.Peek()
	if tk.Kind == lexer.TokKeyword || tk.Kind == lexer.TokIdent {
		return tk.UpperValue()
	}
	return ""
}

func peekValue(l *lexer.Lexer) string {
	return l.Peek().Value
}

// ParseCreateIndex extracts (indexName, tableName, [columnNames], unique)
// from a CREATE INDEX statement. Used by Catalog to wire the index's
// column list against the owning table's column ordinals.
//
// Accepted shape:
//
//	CREATE [UNIQUE] INDEX [IF NOT EXISTS] [schema.]name ON table (col [,col]*) [WHERE ...]
//
// Expression-based or partial-with-complex-WHERE indexes are recognised
// (the WHERE clause is just skipped) but only column-name index keys are
// returned; if the parser sees anything other than a bare ident in the
// column list, the entire index is treated as unparseable and an empty
// columns slice is returned -- the catalog then skips it.
func ParseCreateIndex(sql string) (idxName, tableName string, columns []string, unique bool, err error) {
	l := lexer.New(sql)
	if !expectKw(l, "CREATE") {
		return "", "", nil, false, fmt.Errorf("expected CREATE, got %s", peekValue(l))
	}
	if peekUpper(l) == "UNIQUE" {
		unique = true
		l.Next()
	}
	if !expectKw(l, "INDEX") {
		return "", "", nil, false, fmt.Errorf("expected INDEX")
	}
	if peekUpper(l) == "IF" {
		l.Next()
		if !expectKw(l, "NOT") || !expectKw(l, "EXISTS") {
			return "", "", nil, false, fmt.Errorf("expected NOT EXISTS")
		}
	}
	tk := l.Next()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return "", "", nil, false, fmt.Errorf("expected index name")
	}
	idxName = tk.Value
	if l.Peek().Kind == lexer.TokDot {
		l.Next()
		nameTk := l.Next()
		if nameTk.Kind != lexer.TokIdent && nameTk.Kind != lexer.TokKeyword {
			return "", "", nil, false, fmt.Errorf("expected index name after '.'")
		}
		idxName = nameTk.Value
	}
	if !expectKw(l, "ON") {
		return "", "", nil, false, fmt.Errorf("expected ON")
	}
	tk = l.Next()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return "", "", nil, false, fmt.Errorf("expected table name after ON")
	}
	tableName = tk.Value

	if l.Peek().Kind != lexer.TokLParen {
		return "", "", nil, false, fmt.Errorf("expected '(' after table name")
	}
	l.Next()
	for {
		tk := l.Peek()
		if tk.Kind == lexer.TokRParen {
			l.Next()
			break
		}
		colTk := l.Next()
		if colTk.Kind != lexer.TokIdent && colTk.Kind != lexer.TokKeyword {
			// Expression index or unparseable -- bail out.
			return idxName, tableName, nil, unique, nil
		}
		columns = append(columns, colTk.Value)
		// Optional ASC/DESC and COLLATE -- we accept and ignore.
		for {
			next := l.Peek()
			if next.Kind == lexer.TokComma || next.Kind == lexer.TokRParen {
				break
			}
			if next.Kind != lexer.TokIdent && next.Kind != lexer.TokKeyword {
				break
			}
			l.Next()
		}
		if l.Peek().Kind == lexer.TokComma {
			l.Next()
			continue
		}
	}
	return idxName, tableName, columns, unique, nil
}

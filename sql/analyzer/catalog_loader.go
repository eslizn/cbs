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
		if isTableConstraintStart(peekUpper(l)) {
			if err := skipBalanced(l, lexer.TokRParen); err != nil {
				return name, cols, err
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
		if isColumnConstraintStart(upper) {
			break
		}
		typeWords = append(typeWords, upper)
		l.Next()
		// Type names like "DOUBLE PRECISION" are two words; we let the loop
		// continue collecting until it hits a constraint or punctuation.
	}
	col.Affinity = AffinityForDeclType(strings.Join(typeWords, " "))
	col.DeclType = strings.Join(typeWords, " ")

	// Extract COLLATE before skipping other column-level constraints.
	col.Collation = parseCollate(l)

	// Skip remaining column-level constraints (NOT NULL, DEFAULT ...,
	// PRIMARY KEY, REFERENCES table(col), CHECK (...)).
	if err := skipColumnConstraints(l); err != nil {
		return col, err
	}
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
	depth := 0
	for {
		tk := l.Peek()
		switch tk.Kind {
		case lexer.TokEOF:
			return nil
		case lexer.TokLParen:
			depth++
			l.Next()
		case lexer.TokRParen:
			if depth == 0 {
				return nil
			}
			depth--
			l.Next()
		case lexer.TokComma:
			if depth == 0 {
				return nil
			}
			l.Next()
		default:
			l.Next()
		}
	}
}

// parseCollate looks for "COLLATE <name>" at the current position and
// returns the collation name. Returns "" if no COLLATE clause is present.
func parseCollate(l *lexer.Lexer) string {
	if l.Peek().UpperValue() != "COLLATE" {
		return ""
	}
	l.Next() // consume COLLATE
	tk := l.Next()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		// malformed; leave it for skipColumnConstraints
		return ""
	}
	return tk.UpperValue()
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

// skipBalanced consumes tokens until the next stopAt at depth 0.
func skipBalanced(l *lexer.Lexer, stopAt lexer.Kind) error {
	depth := 0
	for {
		tk := l.Peek()
		switch tk.Kind {
		case lexer.TokEOF:
			return nil
		case lexer.TokLParen:
			depth++
			l.Next()
		case lexer.TokRParen:
			if depth == 0 {
				return nil
			}
			depth--
			l.Next()
		case stopAt:
			if depth == 0 {
				return nil
			}
			l.Next()
		default:
			l.Next()
		}
	}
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

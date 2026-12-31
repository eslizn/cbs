package parser

import (
	"math"
	"strings"

	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/lexer"
)

// parseInsert handles:
//
//	INSERT [OR REPLACE|IGNORE|ROLLBACK|ABORT|FAIL] INTO table ...
//	REPLACE INTO table ... (shorthand for INSERT OR REPLACE)
func (p *Parser) parseInsert() (*ast.InsertStmt, error) {
	// Handle REPLACE INTO as shorthand for INSERT OR REPLACE.
	if p.matchKeyword("REPLACE") {
		if !p.matchKeyword("INTO") {
			return nil, p.errorf("expected INTO after REPLACE")
		}
		tr, err := p.parseTableRef(false)
		if err != nil {
			return nil, err
		}
		is := &ast.InsertStmt{Table: tr, ConflictAction: "REPLACE"}
		err = p.parseInsertBody(is)
		return is, err
	}
	if !p.matchKeyword("INSERT") {
		return nil, p.errorf("expected INSERT")
	}
	// INSERT OR REPLACE / OR IGNORE / OR ROLLBACK / OR ABORT / OR FAIL
	conflictAction := ""
	if p.matchKeyword("OR") {
		tk := p.consume()
		switch strings.ToUpper(tk.Value) {
		case "REPLACE", "IGNORE", "ROLLBACK", "ABORT", "FAIL":
			conflictAction = strings.ToUpper(tk.Value)
		default:
			return nil, p.errorf("expected REPLACE, IGNORE, ROLLBACK, ABORT, or FAIL after OR (got %s)", tk.Value)
		}
	}
	if !p.matchKeyword("INTO") {
		return nil, p.errorf("expected INTO after INSERT")
	}
	tr, err := p.parseTableRef(false)
	if err != nil {
		return nil, err
	}
	is := &ast.InsertStmt{Table: tr, ConflictAction: conflictAction}
	err = p.parseInsertBody(is)
	return is, err
}

// parseInsertBody parses the column list, VALUES / SELECT / DEFAULT VALUES,
// ON CONFLICT, and RETURNING for INSERT.
func (p *Parser) parseInsertBody(is *ast.InsertStmt) error {
	// Optional column list.
	if p.peek().Kind == lexer.TokLParen {
		p.consume()
		for {
			tk := p.consume()
			if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
				return p.errorf("expected column name in INSERT col list")
			}
			is.Cols = append(is.Cols, tk.Value)
			if !p.match(lexer.TokComma) {
				break
			}
		}
		if !p.match(lexer.TokRParen) {
			return p.errorf("expected ')'")
		}
	}

	// INSERT ... DEFAULT VALUES
	if p.matchKeyword("DEFAULT") && p.matchKeyword("VALUES") {
		// DEFAULT VALUES inserts exactly one row. Represent it as an empty
		// value tuple so the normal INSERT pipeline can populate every column
		// from its default expression (or NULL when none is declared).
		is.DefaultValues = true
		is.Rows = append(is.Rows, nil)
		if p.matchKeyword("ON") && p.matchKeyword("CONFLICT") {
			uc, err := p.parseUpsertClause()
			if err != nil {
				return err
			}
			is.Upsert = uc
		}
		if p.matchKeyword("RETURNING") {
			cols, err := p.parseResultCols()
			if err != nil {
				return err
			}
			is.Returning = cols
		}
		return nil
	}

	if p.peek().Kind == lexer.TokKeyword && (p.peek().UpperValue() == "SELECT" || p.peek().UpperValue() == "WITH") {
		q, err := p.parseQuery()
		if err != nil {
			return err
		}
		is.Select = q
		if p.matchKeyword("ON") && p.matchKeyword("CONFLICT") {
			uc, err := p.parseUpsertClause()
			if err != nil {
				return err
			}
			is.Upsert = uc
		}
		if p.matchKeyword("RETURNING") {
			cols, err := p.parseResultCols()
			if err != nil {
				return err
			}
			is.Returning = cols
		}
		return nil
	}
	if !p.matchKeyword("VALUES") {
		return p.errorf("expected VALUES, SELECT, or DEFAULT VALUES")
	}
	for {
		if !p.match(lexer.TokLParen) {
			return p.errorf("expected '(' before VALUES tuple")
		}
		var row []ast.Expr
		for {
			e, err := p.parseExpr(0)
			if err != nil {
				return err
			}
			row = append(row, e)
			if !p.match(lexer.TokComma) {
				break
			}
		}
		if !p.match(lexer.TokRParen) {
			return p.errorf("expected ')' after VALUES tuple")
		}
		is.Rows = append(is.Rows, row)
		if !p.match(lexer.TokComma) {
			break
		}
	}
	if p.matchKeyword("ON") && p.matchKeyword("CONFLICT") {
		uc, err := p.parseUpsertClause()
		if err != nil {
			return err
		}
		is.Upsert = uc
	}
	if p.matchKeyword("RETURNING") {
		cols, err := p.parseResultCols()
		if err != nil {
			return err
		}
		is.Returning = cols
	}
	return nil
}

// parseUpdate handles:
//
//	UPDATE table SET col = expr [, col = expr]* [WHERE cond]
func (p *Parser) parseUpdate() (*ast.UpdateStmt, error) {
	if !p.matchKeyword("UPDATE") {
		return nil, p.errorf("expected UPDATE")
	}
	conflictAction := ""
	if p.matchKeyword("OR") {
		tk := p.consume()
		switch tk.UpperValue() {
		case "ROLLBACK", "ABORT", "FAIL", "IGNORE", "REPLACE":
			conflictAction = tk.UpperValue()
		default:
			return nil, p.errorf("expected ROLLBACK, ABORT, FAIL, IGNORE, or REPLACE after OR")
		}
	}
	tr, err := p.parseTableRef(false)
	if err != nil {
		return nil, err
	}
	us := &ast.UpdateStmt{Table: tr, ConflictAction: conflictAction}

	if !p.matchKeyword("SET") {
		return nil, p.errorf("expected SET")
	}
	for {
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected column name in SET")
		}
		col := tk.Value
		if !p.match(lexer.TokEQ) {
			return nil, p.errorf("expected '=' after column name")
		}
		expr, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		us.Sets = append(us.Sets, ast.UpdateSet{Column: col, Value: expr})
		if !p.match(lexer.TokComma) {
			break
		}
	}

	// UPDATE ... FROM <table-list> (SQLite 3.33+).
	if p.matchKeyword("FROM") {
		us.From, err = p.parseFromClause()
		if err != nil {
			return nil, err
		}
	}
	if p.matchKeyword("WHERE") {
		us.Where, err = p.parseExpr(0)
		if err != nil {
			return nil, err
		}
	}
	// SQLite 3.53.4 does not support ORDER BY / LIMIT on UPDATE.
	if p.matchKeyword("ORDER") || p.matchKeyword("LIMIT") {
		return nil, p.errorf("near %q: syntax error", p.peek().Value)
	}
	if p.matchKeyword("RETURNING") {
		cols, err := p.parseResultCols()
		if err != nil {
			return nil, err
		}
		us.Returning = cols
	}
	return us, nil
}

// parseDelete handles:
//
//	DELETE FROM table [WHERE cond] [ORDER BY ...] [LIMIT n]
func (p *Parser) parseDelete() (*ast.DeleteStmt, error) {
	if !p.matchKeyword("DELETE") {
		return nil, p.errorf("expected DELETE")
	}
	if !p.matchKeyword("FROM") {
		return nil, p.errorf("expected FROM after DELETE")
	}
	tr, err := p.parseTableRef(false)
	if err != nil {
		return nil, err
	}
	ds := &ast.DeleteStmt{Table: tr}
	if p.matchKeyword("WHERE") {
		ds.Where, err = p.parseExpr(0)
		if err != nil {
			return nil, err
		}
	}
	// SQLite 3.53.4 does not support ORDER BY / LIMIT on DELETE.
	if p.matchKeyword("ORDER") || p.matchKeyword("LIMIT") {
		return nil, p.errorf("near %q: syntax error", p.peek().Value)
	}
	if p.matchKeyword("RETURNING") {
		cols, err := p.parseResultCols()
		if err != nil {
			return nil, err
		}
		ds.Returning = cols
	}
	return ds, nil
}

// parseCreate handles:
//
//	CREATE TABLE [IF NOT EXISTS] name (col [TYPE [LEN]] [, col ...])
//	CREATE [UNIQUE] INDEX [IF NOT EXISTS] name ON table (col [, col ...])
//
// Other CREATE forms (VIEW, TRIGGER, ...) are not supported.
func (p *Parser) parseCreate() (ast.Stmt, error) {
	startTok := p.peek()
	if !p.matchKeyword("CREATE") {
		return nil, p.errorf("expected CREATE")
	}
	unique := false
	if p.matchKeyword("UNIQUE") {
		unique = true
	}
	temp := false
	if p.matchKeyword("TEMP") || p.matchKeyword("TEMPORARY") {
		temp = true
	}
	if p.matchKeyword("VIRTUAL") {
		if !p.matchKeyword("TABLE") {
			return nil, p.errorf("expected TABLE after VIRTUAL")
		}
		return p.parseCreateVirtualTable()
	}
	if p.matchKeyword("TABLE") {
		if unique {
			return nil, p.errorf("UNIQUE cannot precede TABLE")
		}
		stmt, err := p.parseCreateTableTail(startTok)
		if err != nil {
			return nil, err
		}
		cs := stmt.(*ast.CreateTableStmt)
		cs.Temp = temp
		return cs, nil
	}
	if p.matchKeyword("INDEX") {
		return p.parseCreateIndexTail(startTok, unique)
	}
	if p.matchKeyword("VIEW") {
		if unique {
			return nil, p.errorf("UNIQUE cannot precede VIEW")
		}
		stmt, err := p.parseCreateView(startTok)
		if err != nil {
			return nil, err
		}
		stmt.Temp = temp
		return stmt, nil
	}
	if p.matchKeyword("TRIGGER") {
		if unique {
			return nil, p.errorf("UNIQUE cannot precede TRIGGER")
		}
		return p.parseCreateTrigger(startTok)
	}
	return nil, p.errorf("only CREATE TABLE / INDEX / VIEW / TRIGGER are supported")
}

// parseCreateTableTail continues parsing after "CREATE TABLE" has been
// consumed. Split out from parseCreate so CREATE INDEX can share the
// startTok capture and error paths.
func (p *Parser) parseCreateTableTail(startTok lexer.Token) (ast.Stmt, error) {
	cs := &ast.CreateTableStmt{}
	if p.matchKeyword("IF") {
		if !p.matchKeyword("NOT") || !p.matchKeyword("EXISTS") {
			return nil, p.errorf("expected NOT EXISTS")
		}
		cs.IfNotExists = true
	}

	tk := p.consume()
	// SQLite accepts a string literal as a table name (compatibility
	// quirk; FTS5 shadow tables are created with 'quoted' names).
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword && tk.Kind != lexer.TokString {
		return nil, p.errorf("expected table name")
	}
	cs.Name = tk.Value

	// CREATE TABLE ... AS SELECT / WITH ...
	if p.matchKeyword("AS") {
		q, err := p.parseQuery()
		if err != nil {
			return nil, err
		}
		cs.AsSelect = q
		endTok := p.peek()
		cs.SQL = strings.TrimSpace(p.sourceSlice(startTok.Pos, endTok.Pos))
		return cs, nil
	}

	if !p.match(lexer.TokLParen) {
		return nil, p.errorf("expected '(' after table name")
	}

	// Parse column definitions and table-level constraints.
	for {
		if p.peek().Kind == lexer.TokRParen {
			break
		}

		// Check if the next token starts a table constraint.
		if p.isTableConstraintStart() {
			tc, err := p.parseTableConstraint()
			if err != nil {
				return nil, err
			}
			if tc != nil {
				cs.Constraints = append(cs.Constraints, *tc)
			}
		} else {
			col, err := p.parseColumnDef()
			if err != nil {
				return nil, err
			}
			cs.Cols = append(cs.Cols, col)
		}

		if !p.match(lexer.TokComma) {
			break
		}
	}

	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')'")
	}
	// Post-column-list table options, separated by optional commas.
	for {
		if p.matchKeyword("WITHOUT") {
			if !p.matchKeyword("ROWID") {
				return nil, p.errorf("expected ROWID after WITHOUT")
			}
			cs.WithoutRowid = true
		} else if p.matchKeyword("STRICT") {
			cs.Strict = true
		} else {
			break
		}
		p.match(lexer.TokComma)
	}
	endTok := p.peek()
	cs.SQL = strings.TrimSpace(p.sourceSlice(startTok.Pos, endTok.Pos))
	return cs, nil
}

// isTableConstraintStart checks whether the current token starts a table-level
// constraint keyword: PRIMARY KEY, UNIQUE, CHECK, FOREIGN KEY, CONSTRAINT.
func (p *Parser) isTableConstraintStart() bool {
	tk := p.peek()
	if tk.Kind != lexer.TokKeyword {
		return false
	}
	switch tk.UpperValue() {
	case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
		return true
	}
	return false
}

// parseTableConstraint parses a table-level constraint and returns it.
// Returns nil if the constraint is fully handled (e.g., PRIMARY KEY is
// silently consumed as metadata; actual PK enforcement is column-level).
func (p *Parser) parseTableConstraint() (*ast.TableConstraint, error) {
	constraintName := ""
	if p.matchKeyword("CONSTRAINT") {
		name := p.consume()
		if name.Kind != lexer.TokIdent && name.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected constraint name")
		}
		constraintName = name.Value
	}

	tk := p.peek()
	switch tk.UpperValue() {
	case "PRIMARY":
		// PRIMARY KEY (col1, col2, ...) — parsed for metadata, enforcement
		// happens via column-level PRIMARY KEY markers.
		p.consume() // PRIMARY
		if !p.matchKeyword("KEY") {
			return nil, p.errorf("expected KEY after PRIMARY")
		}
		if !p.match(lexer.TokLParen) {
			return nil, p.errorf("expected '('")
		}
		keys, err := p.parseConstraintKeys()
		if err != nil {
			return nil, err
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')'")
		}
		conflict, err := p.parseConflictClause()
		if err != nil {
			return nil, err
		}
		return &ast.TableConstraint{Name: constraintName, Type: "PRIMARY KEY", Cols: keyColumns(keys), Keys: keys, Conflict: conflict}, nil

	case "UNIQUE":
		// UNIQUE (col1, col2, ...)
		p.consume() // UNIQUE
		if !p.match(lexer.TokLParen) {
			return nil, p.errorf("expected '('")
		}
		keys, err := p.parseConstraintKeys()
		if err != nil {
			return nil, err
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')'")
		}
		conflict, err := p.parseConflictClause()
		if err != nil {
			return nil, err
		}
		return &ast.TableConstraint{Name: constraintName, Type: "UNIQUE", Cols: keyColumns(keys), Keys: keys, Conflict: conflict}, nil

	case "CHECK":
		// CHECK (expr)
		p.consume() // CHECK
		if !p.match(lexer.TokLParen) {
			return nil, p.errorf("expected '('")
		}
		expr, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')'")
		}
		conflict, err := p.parseConflictClause()
		if err != nil {
			return nil, err
		}
		return &ast.TableConstraint{Name: constraintName, Type: "CHECK", Expr: expr, Conflict: conflict}, nil

	case "FOREIGN":
		// FOREIGN KEY (col1, col2, ...) REFERENCES table (col1, col2, ...)
		//   [ON DELETE action] [ON UPDATE action]
		p.consume() // FOREIGN
		if !p.matchKeyword("KEY") {
			return nil, p.errorf("expected KEY after FOREIGN")
		}
		if !p.match(lexer.TokLParen) {
			return nil, p.errorf("expected '('")
		}
		cols, err := p.parseConstraintColumnList()
		if err != nil {
			return nil, err
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')'")
		}
		if !p.matchKeyword("REFERENCES") {
			return nil, p.errorf("expected REFERENCES")
		}
		refTk := p.consume()
		if refTk.Kind != lexer.TokIdent && refTk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected referenced table name")
		}
		tc := &ast.TableConstraint{
			Name:   constraintName,
			Type:   "FOREIGN KEY",
			Cols:   cols,
			RefTbl: refTk.Value,
		}
		// Optional referenced column list
		if p.peek().Kind == lexer.TokLParen {
			p.consume() // (
			refCols, err := p.parseConstraintColumnList()
			if err != nil {
				return nil, err
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')'")
			}
			tc.RefCols = refCols
		}
		// ON DELETE / ON UPDATE
		if err := p.parseFKTail(&tc.Match, &tc.Deferrable, &tc.InitiallyDeferred, &tc.OnDelete, &tc.OnUpdate); err != nil {
			return nil, err
		}
		return tc, nil

	default:
		// Should not reach here (isTableConstraintStart prevents it)
		return nil, p.errorf("unexpected constraint type: %s", tk.Value)
	}
}

func (p *Parser) parseConstraintKeys() ([]ast.IndexKey, error) {
	var keys []ast.IndexKey
	for {
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected column name")
		}
		key := ast.IndexKey{Column: tk.Value, Expr: &ast.ColumnRef{Column: tk.Value}}
		if p.matchKeyword("COLLATE") {
			collation := p.consume()
			if collation.Kind != lexer.TokIdent && collation.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected collation name")
			}
			key.Collate = collation.UpperValue()
		}
		if p.matchKeyword("DESC") {
			key.Desc = true
		} else {
			p.matchKeyword("ASC")
		}
		keys = append(keys, key)
		if !p.match(lexer.TokComma) {
			return keys, nil
		}
	}
}

func keyColumns(keys []ast.IndexKey) []string {
	columns := make([]string, len(keys))
	for i := range keys {
		columns[i] = keys[i].Column
	}
	return columns
}

func (p *Parser) parseConflictClause() (string, error) {
	if !p.matchKeyword("ON") {
		return "", nil
	}
	if !p.matchKeyword("CONFLICT") {
		return "", p.errorf("expected CONFLICT after ON")
	}
	action := p.consume().UpperValue()
	switch action {
	case "ROLLBACK", "ABORT", "FAIL", "IGNORE", "REPLACE":
		return action, nil
	default:
		return "", p.errorf("expected conflict action")
	}
}

// parseConstraintColumnList parses a comma-separated list of column names
// inside parentheses. Caller has already consumed the opening '('.
func (p *Parser) parseConstraintColumnList() ([]string, error) {
	var cols []string
	for {
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected column name")
		}
		cols = append(cols, tk.Value)
		if p.peek().Kind == lexer.TokComma {
			p.consume()
			continue
		}
		break
	}
	return cols, nil
}

// parseCreateIndexTail continues parsing after "CREATE [UNIQUE] INDEX" has
// been consumed.
//
//	CREATE [UNIQUE] INDEX [IF NOT EXISTS] [schema.]name ON table (col [,col]*)
//
// Column-key indexes preserve COLLATE, ASC/DESC and optional partial-index
// predicates. Expression keys are parsed so the driver can reject them with a
// precise unsupported error until physical expression-key encoding exists.
func (p *Parser) parseCreateIndexTail(startTok lexer.Token, unique bool) (*ast.CreateIndexStmt, error) {
	cs := &ast.CreateIndexStmt{Unique: unique}
	if p.matchKeyword("IF") {
		if !p.matchKeyword("NOT") || !p.matchKeyword("EXISTS") {
			return nil, p.errorf("expected NOT EXISTS")
		}
		cs.IfNotExists = true
	}

	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected index name")
	}
	cs.Name = tk.Value
	if p.match(lexer.TokDot) {
		nameTk := p.consume()
		if nameTk.Kind != lexer.TokIdent && nameTk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected index name after '.'")
		}
		cs.Name = nameTk.Value
	}

	if !p.matchKeyword("ON") {
		return nil, p.errorf("expected ON")
	}
	tk = p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected table name after ON")
	}
	cs.Table = tk.Value

	if !p.match(lexer.TokLParen) {
		return nil, p.errorf("expected '(' after table name")
	}
	for {
		// Parse as expression first, then extract column name if it's
		// a simple ColumnRef. This handles both simple column indexes
		// and expression indexes transparently.
		expr, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		key := ast.IndexKey{Expr: expr}
		// The expression parser now consumes a trailing COLLATE itself;
		// lift it into the key's collation field.
		if ce, ok := expr.(*ast.CollateExpr); ok {
			key.Collate = ce.Name
			expr = ce.Expr
			key.Expr = ce.Expr
		}
		// Extract column name for simple ColumnRef expressions.
		if cr, ok := expr.(*ast.ColumnRef); ok {
			key.Column = cr.Column
			cs.Columns = append(cs.Columns, cr.Column)
		}
		// Optional COLLATE (when the expression parser left it unconsumed).
		if key.Collate == "" && p.matchKeyword("COLLATE") {
			collTk := p.consume()
			if collTk.Kind != lexer.TokIdent && collTk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected collation name after COLLATE")
			}
			key.Collate = collTk.Value
		}
		// Optional ASC / DESC
		if p.matchKeyword("ASC") {
			key.Desc = false
		} else if p.matchKeyword("DESC") {
			key.Desc = true
		}
		cs.Keys = append(cs.Keys, key)
		if p.match(lexer.TokComma) {
			continue
		}
		break
	}
	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')'")
	}
	// Preserve partial-index predicate; execution decides whether it can
	// maintain the analyzed predicate.
	if p.matchKeyword("WHERE") {
		where, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		cs.Where = where
	}
	endTok := p.peek()
	cs.SQL = strings.TrimSpace(p.sourceSlice(startTok.Pos, endTok.Pos))
	return cs, nil
}

// parseColumnDef parses one column definition inside CREATE TABLE. Format:
//
//	colname [TYPE-NAME [(N) | (N,M)]] [constraint-tokens-we-skip]
func (p *Parser) parseColumnDef() (ast.ColumnDef, error) {
	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return ast.ColumnDef{}, p.errorf("expected column name")
	}
	col := ast.ColumnDef{Name: tk.Value}

	// Type words are zero-or-more keyword/ident tokens until "(", "," or ")"
	// or a recognised constraint keyword.
	var typeWords []string
	for {
		next := p.peek()
		if next.Kind == lexer.TokComma || next.Kind == lexer.TokRParen {
			break
		}
		if next.Kind == lexer.TokLParen {
			// Type length: skip to matching ')'.
			p.consume()
			if err := p.skipBalanced(); err != nil {
				return col, err
			}
			continue
		}
		if next.Kind != lexer.TokIdent && next.Kind != lexer.TokKeyword {
			break
		}
		upper := next.UpperValue()
		if next.Kind == lexer.TokKeyword && upper == "DEFAULT" {
			p.consume()
			defExpr, err := p.parseDefaultExpr()
			if err != nil {
				return col, err
			}
			col.Default = defExpr
			continue
		}
		if next.Kind == lexer.TokKeyword && isColumnConstraintStart(upper) {
			break
		}
		typeWords = append(typeWords, upper)
		p.consume()
	}
	col.Type = strings.Join(typeWords, " ")

	if err := p.parseColumnConstraints(&col); err != nil {
		return col, err
	}
	return col, nil
}

// parseDefaultExpr parses a SQLite column DEFAULT value: `(expr)`, a signed
// numeric literal (`+1`, `-1`), or a single literal/keyword primary without
// entering the infix expression loop (so trailing `NOT NULL` or `COLLATE`
// constraints are never swallowed).
func (p *Parser) parseDefaultExpr() (ast.Expr, error) {
	if p.match(lexer.TokLParen) {
		e, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')' after DEFAULT expression")
		}
		return e, nil
	}
	switch p.peek().Kind {
	case lexer.TokMinus:
		tk := p.consume()
		operand, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		if lit, ok := operand.(*ast.Literal); ok && lit.Kind == ast.LitFloat && lit.Raw == "9223372036854775808" {
			return &ast.Literal{Kind: ast.LitInt, Int: math.MinInt64, Raw: "-9223372036854775808"}, nil
		}
		if lit, ok := operand.(*ast.Literal); ok && lit.Kind == ast.LitInt && lit.Int == math.MinInt64 &&
			(strings.HasPrefix(lit.Raw, "0x") || strings.HasPrefix(lit.Raw, "0X")) {
			return nil, p.wrap(tk, "hex literal too big: -"+lit.Raw)
		}
		return &ast.UnaryOp{Op: "-", Expr: operand}, nil
	case lexer.TokPlus:
		p.consume()
		operand, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		return &ast.UnaryOp{Op: "+", Expr: operand}, nil
	}
	return p.parsePrimary()
}

func isColumnConstraintStart(upper string) bool {
	switch upper {
	case "CONSTRAINT", "PRIMARY", "NOT", "NULL", "UNIQUE", "CHECK",
		"DEFAULT", "COLLATE", "REFERENCES", "GENERATED", "AS", "AUTOINCREMENT":
		return true
	}
	return false
}

// parseColumnConstraints consumes column-level constraint keywords until
// ",", ")" or ";" at depth 0. Parses REFERENCES (FK) and UNIQUE constraints.
func (p *Parser) parseColumnConstraints(col *ast.ColumnDef) error {
	depth := 0
	for {
		tk := p.peek()
		switch tk.Kind {
		case lexer.TokEOF:
			return nil
		case lexer.TokSemicolon:
			if depth == 0 {
				return nil
			}
			p.consume()
		case lexer.TokLParen:
			depth++
			p.consume()
		case lexer.TokRParen:
			if depth == 0 {
				return nil
			}
			depth--
			p.consume()
		case lexer.TokComma:
			if depth == 0 {
				return nil
			}
			p.consume()
		default:
			if depth != 0 || (tk.Kind != lexer.TokKeyword && tk.Kind != lexer.TokIdent) {
				p.consume()
				continue
			}
			upper := tk.UpperValue()
			switch upper {
			case "UNIQUE":
				col.Unique = true
				p.consume()
				conflict, err := p.parseConflictClause()
				if err != nil {
					return err
				}
				col.UniqueConflict = conflict
			case "PRIMARY":
				p.consume()
				if !p.matchKeyword("KEY") {
					return p.errorf("expected KEY after PRIMARY")
				}
				col.PrimaryKey = true
				if p.matchKeyword("DESC") {
					col.PrimaryKeyDesc = true
				} else {
					p.matchKeyword("ASC")
				}
				conflict, err := p.parseConflictClause()
				if err != nil {
					return err
				}
				col.PrimaryKeyConflict = conflict
				if p.matchKeyword("AUTOINCREMENT") {
					col.AutoIncrement = true
				}
			case "NOT":
				p.consume()
				if !p.matchKeyword("NULL") {
					return p.errorf("expected NULL after NOT")
				}
				col.NotNull = true
				conflict, err := p.parseConflictClause()
				if err != nil {
					return err
				}
				col.NotNullConflict = conflict
			case "NULL":
				p.consume()
			case "CHECK":
				p.consume()
				if !p.match(lexer.TokLParen) {
					return p.errorf("expected '(' after CHECK")
				}
				expr, err := p.parseExpr(0)
				if err != nil {
					return err
				}
				if !p.match(lexer.TokRParen) {
					return p.errorf("expected ')' after CHECK")
				}
				col.Check = expr
				col.CheckName = col.ConstraintName
			case "DEFAULT":
				p.consume()
				expr, err := p.parseDefaultExpr()
				if err != nil {
					return err
				}
				col.Default = expr
			case "GENERATED":
				p.consume()
				p.matchKeyword("ALWAYS")
				if !p.matchKeyword("AS") || !p.match(lexer.TokLParen) {
					return p.errorf("expected AS (expr) after GENERATED")
				}
				expr, err := p.parseExpr(0)
				if err != nil {
					return err
				}
				if !p.match(lexer.TokRParen) {
					return p.errorf("expected ')' after generated expression")
				}
				col.Generated = expr
				if p.matchKeyword("STORED") {
					col.GeneratedStored = true
				} else {
					p.matchKeyword("VIRTUAL")
				}
			case "AS":
				// Shorthand generated-column syntax: col [type] AS (expr)
				// [STORED|VIRTUAL] (SQLite lang_createtable).
				p.consume()
				if !p.match(lexer.TokLParen) {
					return p.errorf("expected '(' after AS")
				}
				expr, err := p.parseExpr(0)
				if err != nil {
					return err
				}
				if !p.match(lexer.TokRParen) {
					return p.errorf("expected ')' after generated expression")
				}
				col.Generated = expr
				if p.matchKeyword("STORED") {
					col.GeneratedStored = true
				} else {
					p.matchKeyword("VIRTUAL")
				}
			case "CONSTRAINT":
				p.consume()
				name := p.consume()
				if name.Kind != lexer.TokIdent && name.Kind != lexer.TokKeyword {
					return p.errorf("expected constraint name")
				}
				col.ConstraintName = name.Value
			case "REFERENCES":
				p.consume() // consume REFERENCES
				// Parse parent table name
				parentTk := p.consume()
				if parentTk.Kind != lexer.TokIdent && parentTk.Kind != lexer.TokKeyword {
					return p.errorf("expected table name after REFERENCES")
				}
				col.RefTbl = parentTk.Value
				// Optional column list: (col1, col2, ...)
				if p.peek().Kind == lexer.TokLParen {
					p.consume() // (
					for {
						ctk := p.consume()
						if ctk.Kind != lexer.TokIdent && ctk.Kind != lexer.TokKeyword {
							return p.errorf("expected column name")
						}
						col.RefCols = append(col.RefCols, ctk.Value)
						if p.peek().Kind == lexer.TokComma {
							p.consume()
							continue
						}
						break
					}
					if !p.match(lexer.TokRParen) {
						return p.errorf("expected ')' after column list")
					}
				}
				// Parse ON DELETE / ON UPDATE actions
				if err := p.parseFKTail(&col.Match, &col.Deferrable, &col.InitiallyDeferred, &col.OnDelete, &col.OnUpdate); err != nil {
					return err
				}
			case "COLLATE":
				p.consume()
				name := p.consume()
				if name.Kind != lexer.TokIdent && name.Kind != lexer.TokKeyword {
					return p.errorf("expected collation name after COLLATE")
				}
				col.Collation = name.UpperValue()
			case "AUTOINCREMENT":
				col.AutoIncrement = true
				p.consume()
			default:
				p.consume()
			}
		}
	}
}

func (p *Parser) parseFKTail(match *string, deferrable, initiallyDeferred *bool, onDelete, onUpdate *ast.FKAction) error {
	for {
		if p.peek().Kind != lexer.TokKeyword {
			if *onDelete == ast.FKNone {
				*onDelete = ast.FKNoAction
			}
			if *onUpdate == ast.FKNone {
				*onUpdate = ast.FKNoAction
			}
			return nil
		}
		switch p.peek().UpperValue() {
		case "MATCH":
			p.consume()
			name := p.consume()
			if name.Kind != lexer.TokIdent && name.Kind != lexer.TokKeyword {
				return p.errorf("expected MATCH name")
			}
			*match = name.UpperValue()
		case "ON":
			p.consume()
			actionType := p.consume().UpperValue()
			if actionType != "DELETE" && actionType != "UPDATE" {
				return p.errorf("expected DELETE or UPDATE after ON")
			}
			action, err := p.parseFKAction()
			if err != nil {
				return err
			}
			if actionType == "DELETE" {
				*onDelete = action
			} else {
				*onUpdate = action
			}
		case "NOT":
			notTk := p.consume()
			if !p.matchKeyword("DEFERRABLE") {
				// Leave NOT unconsumed (e.g. `REFERENCES p(id) NOT NULL`).
				p.pushBack(notTk)
				if *onDelete == ast.FKNone {
					*onDelete = ast.FKNoAction
				}
				if *onUpdate == ast.FKNone {
					*onUpdate = ast.FKNoAction
				}
				return nil
			}
			*deferrable = false
			if p.matchKeyword("INITIALLY") {
				if !p.matchKeyword("DEFERRED") && !p.matchKeyword("IMMEDIATE") {
					return p.errorf("expected DEFERRED or IMMEDIATE")
				}
			}
		case "DEFERRABLE":
			p.consume()
			*deferrable = true
			if p.matchKeyword("INITIALLY") {
				if p.matchKeyword("DEFERRED") {
					*initiallyDeferred = true
				} else if !p.matchKeyword("IMMEDIATE") {
					return p.errorf("expected DEFERRED or IMMEDIATE")
				}
			}
		default:
			if *onDelete == ast.FKNone {
				*onDelete = ast.FKNoAction
			}
			if *onUpdate == ast.FKNone {
				*onUpdate = ast.FKNoAction
			}
			return nil
		}
	}
}

// parseFKAction parses a single FK action token: CASCADE, SET NULL, etc.
func (p *Parser) parseFKAction() (ast.FKAction, error) {
	switch p.peek().UpperValue() {
	case "CASCADE":
		p.consume()
		return ast.FKCascade, nil
	case "SET":
		p.consume()
		next := p.peek().UpperValue()
		switch next {
		case "NULL":
			p.consume()
			return ast.FKSetNull, nil
		case "DEFAULT":
			p.consume()
			return ast.FKSetDefault, nil
		default:
			return ast.FKNone, p.errorf("expected NULL or DEFAULT after SET")
		}
	case "RESTRICT":
		p.consume()
		return ast.FKRestrict, nil
	case "NO":
		p.consume()
		if p.peek().UpperValue() != "ACTION" {
			return ast.FKNone, p.errorf("expected ACTION after NO")
		}
		p.consume()
		return ast.FKNoAction, nil
	default:
		return ast.FKNone, p.errorf("expected FK action: CASCADE, SET NULL, SET DEFAULT, RESTRICT, NO ACTION")
	}
}

// skipBalanced consumes tokens up to the matching ')' (caller has already
// consumed the opening '(').
func (p *Parser) skipBalanced() error {
	depth := 1
	for depth > 0 {
		tk := p.consume()
		switch tk.Kind {
		case lexer.TokEOF:
			return p.errorf("unbalanced parens")
		case lexer.TokLParen:
			depth++
		case lexer.TokRParen:
			depth--
		}
	}
	return nil
}

// parseDrop handles:
//
//	DROP TABLE [IF EXISTS] name
//	DROP INDEX [IF EXISTS] name
//	DROP VIEW [IF EXISTS] name
//	DROP TRIGGER [IF EXISTS] name
func (p *Parser) parseDrop() (ast.Stmt, error) {
	if !p.matchKeyword("DROP") {
		return nil, p.errorf("expected DROP")
	}
	kind := "TABLE"
	if p.matchKeyword("INDEX") {
		kind = "INDEX"
	} else if p.matchKeyword("VIEW") {
		kind = "VIEW"
	} else if p.matchKeyword("TRIGGER") {
		kind = "TRIGGER"
	} else if !p.matchKeyword("TABLE") {
		return nil, p.errorf("expected TABLE, INDEX, VIEW, or TRIGGER after DROP")
	}
	ifExists := false
	if p.matchKeyword("IF") {
		if !p.matchKeyword("EXISTS") {
			return nil, p.errorf("expected EXISTS")
		}
		ifExists = true
	}
	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected name")
	}
	if kind == "INDEX" {
		return &ast.DropIndexStmt{Name: tk.Value, IfExists: ifExists}, nil
	}
	if kind == "VIEW" {
		return &ast.DropViewStmt{Name: tk.Value, IfExists: ifExists}, nil
	}
	if kind == "TRIGGER" {
		return &ast.DropTriggerStmt{Name: tk.Value, IfExists: ifExists}, nil
	}
	return &ast.DropTableStmt{Name: tk.Value, IfExists: ifExists}, nil
}

// parseAlterTable handles:
//
//	ALTER TABLE name RENAME TO new_name
//	ALTER TABLE name RENAME [COLUMN] old TO new
//	ALTER TABLE name DROP [COLUMN] col_name
//	ALTER TABLE name ADD [COLUMN] col_decl
//	ALTER TABLE name ADD CONSTRAINT name CHECK (expr)   (SQLite 3.53)
//	ALTER TABLE name DROP CONSTRAINT name               (SQLite 3.53)
func (p *Parser) parseAlterTable() (*ast.AlterTableStmt, error) {
	if !p.matchKeyword("ALTER") {
		return nil, p.errorf("expected ALTER")
	}
	if !p.matchKeyword("TABLE") {
		return nil, p.errorf("expected TABLE after ALTER")
	}
	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected table name")
	}
	stmt := &ast.AlterTableStmt{Name: tk.Value}

	if p.matchKeyword("RENAME") {
		if p.matchKeyword("TO") {
			tk := p.consume()
			if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected new table name")
			}
			stmt.Action = ast.AlterRenameTo
			stmt.NewName = tk.Value
			return stmt, nil
		}
		// RENAME [COLUMN] old_name TO new_name
		p.matchKeyword("COLUMN")
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected old column name")
		}
		stmt.RenameCol = tk.Value
		if !p.matchKeyword("TO") {
			return nil, p.errorf("expected TO after column name")
		}
		tk2 := p.consume()
		if tk2.Kind != lexer.TokIdent && tk2.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected new column name")
		}
		stmt.RenameNewCol = tk2.Value
		stmt.Action = ast.AlterRenameColumn
		return stmt, nil
	}
	// DROP [COLUMN] col_name | DROP CONSTRAINT name
	if p.matchKeyword("DROP") {
		if p.matchKeyword("CONSTRAINT") {
			tk := p.consume()
			if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected constraint name after DROP CONSTRAINT")
			}
			stmt.Action = ast.AlterDropConstraint
			stmt.ConstraintName = tk.Value
			return stmt, nil
		}
		p.matchKeyword("COLUMN") // optional
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected column name")
		}
		stmt.RenameCol = tk.Value // reuse RenameCol for the column name to drop
		stmt.Action = ast.AlterDropColumn
		return stmt, nil
	}

	if p.matchKeyword("ADD") {
		// ADD CONSTRAINT name CHECK (expr) [ON CONFLICT action] — SQLite 3.53/3.55.
		if p.matchKeyword("CONSTRAINT") {
			tk := p.consume()
			if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected constraint name after ADD CONSTRAINT")
			}
			if !p.matchKeyword("CHECK") {
				return nil, p.errorf("only CHECK constraints can be added with ALTER TABLE ADD CONSTRAINT")
			}
			if !p.match(lexer.TokLParen) {
				return nil, p.errorf("expected '(' after CHECK")
			}
			exprStart := p.peek()
			expr, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			stmt.CheckRaw = strings.TrimSpace(p.sourceSlice(exprStart.Pos, p.peek().Pos))
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')' after CHECK expression")
			}
			conflict, err := p.parseConflictClause()
			if err != nil {
				return nil, err
			}
			stmt.Action = ast.AlterAddConstraint
			stmt.ConstraintName = tk.Value
			stmt.CheckExpr = expr
			stmt.Conflict = conflict
			return stmt, nil
		}
		// Anonymous ADD CHECK (expr) [ON CONFLICT action] — SQLite 3.55.
		// Disambiguate from a column named "check" by requiring unquoted CHECK followed by '('.
		if tok := p.peek(); (tok.Kind == lexer.TokKeyword || tok.Kind == lexer.TokIdent) && tok.UpperValue() == "CHECK" {
			isQuoted := tok.Pos >= 0 && tok.Pos < len(p.src) && (p.src[tok.Pos] == '"' || p.src[tok.Pos] == '`' || p.src[tok.Pos] == '[' || p.src[tok.Pos] == '\'')
			first := p.consume()
			if !isQuoted && p.match(lexer.TokLParen) {
				exprStart := p.peek()
				expr, err := p.parseExpr(0)
				if err != nil {
					return nil, err
				}
				stmt.CheckRaw = strings.TrimSpace(p.sourceSlice(exprStart.Pos, p.peek().Pos))
				if !p.match(lexer.TokRParen) {
					return nil, p.errorf("expected ')' after CHECK expression")
				}
				conflict, err := p.parseConflictClause()
				if err != nil {
					return nil, err
				}
				stmt.Action = ast.AlterAddConstraint
				stmt.CheckExpr = expr
				stmt.Conflict = conflict
				return stmt, nil
			}
			p.pushBack(first)
		}
		p.matchKeyword("COLUMN") // optional keyword
		startTok := p.peek()
		col, err := p.parseColumnDef()
		if err != nil {
			return nil, err
		}
		// Preserve the raw definition text (DEFAULT/CHECK/COLLATE/REFERENCES
		// clauses) for lossless sqlite_schema round-tripping.
		col.Raw = strings.TrimSpace(p.sourceSlice(startTok.Pos, p.peek().Pos))
		stmt.Action = ast.AlterAddColumn
		stmt.NewCol = &col
		return stmt, nil
	}

	// ALTER [COLUMN] col SET NOT NULL [ON CONFLICT action] | DROP NOT NULL — SQLite 3.55.
	if p.matchKeyword("ALTER") {
		p.matchKeyword("COLUMN")
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected column name after ALTER")
		}
		stmt.AlterCol = tk.Value
		if p.matchKeyword("SET") {
			if !p.matchKeyword("NOT") || !p.matchKeyword("NULL") {
				return nil, p.errorf("expected NOT NULL after SET")
			}
			conflict, err := p.parseConflictClause()
			if err != nil {
				return nil, err
			}
			stmt.Action = ast.AlterSetNotNull
			stmt.Conflict = conflict
			return stmt, nil
		}
		if p.matchKeyword("DROP") {
			if !p.matchKeyword("NOT") || !p.matchKeyword("NULL") {
				return nil, p.errorf("expected NOT NULL after DROP")
			}
			stmt.Action = ast.AlterDropNotNull
			return stmt, nil
		}
		return nil, p.errorf("expected SET NOT NULL or DROP NOT NULL after column name")
	}

	return nil, p.errorf("expected RENAME, ADD, DROP or ALTER after ALTER TABLE name")
}

// parseCreateView handles: CREATE VIEW name AS SELECT ...
func (p *Parser) parseCreateView(startTok lexer.Token) (*ast.CreateViewStmt, error) {
	ifNotExists := false
	if p.matchKeyword("IF") {
		if !p.matchKeyword("NOT") || !p.matchKeyword("EXISTS") {
			return nil, p.errorf("expected NOT EXISTS")
		}
		ifNotExists = true
	}
	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected view name")
	}
	stmt := &ast.CreateViewStmt{Name: tk.Value, IfNotExists: ifNotExists}
	if p.match(lexer.TokLParen) {
		columns, err := p.parseConstraintColumnList()
		if err != nil {
			return nil, err
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')' after view column list")
		}
		stmt.Columns = columns
	}
	if !p.matchKeyword("AS") {
		return nil, p.errorf("expected AS after view name")
	}
	sub, err := p.parseQuery()
	if err != nil {
		return nil, err
	}
	stmt.Query = sub
	endTok := p.peek()
	stmt.SQL = strings.TrimSpace(p.sourceSlice(startTok.Pos, endTok.Pos))
	return stmt, nil
}

// parseCreateTrigger handles the full SQLite trigger grammar:
//
//	CREATE TRIGGER name BEFORE|AFTER|INSTEAD OF INSERT|UPDATE [OF cols]|DELETE
//	ON table [WHEN (expr)] BEGIN stmt; [stmt; ...] END
func (p *Parser) parseCreateTrigger(startTok lexer.Token) (*ast.CreateTriggerStmt, error) {
	ifNotExists := false
	if p.matchKeyword("IF") {
		if !p.matchKeyword("NOT") || !p.matchKeyword("EXISTS") {
			return nil, p.errorf("expected NOT EXISTS")
		}
		ifNotExists = true
	}
	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected trigger name")
	}
	stmt := &ast.CreateTriggerStmt{Name: tk.Value, IfNotExists: ifNotExists}

	// Timing: BEFORE | AFTER | INSTEAD OF (optional; SQLite defaults
	// an omitted timing keyword to BEFORE).
	switch {
	case p.matchKeyword("BEFORE"):
		stmt.Timing = ast.TriggerBefore
	case p.matchKeyword("AFTER"):
		stmt.Timing = ast.TriggerAfter
	case p.matchKeyword("INSTEAD"):
		if !p.matchKeyword("OF") {
			return nil, p.errorf("expected OF after INSTEAD")
		}
		stmt.Timing = ast.TriggerInsteadOf
	default:
		stmt.Timing = ast.TriggerBefore
	}

	// Event: INSERT | UPDATE [OF cols] | DELETE
	switch {
	case p.matchKeyword("INSERT"):
		stmt.Event = ast.TriggerInsert
	case p.matchKeyword("UPDATE"):
		stmt.Event = ast.TriggerUpdate
		if p.matchKeyword("OF") {
			for {
				ctk := p.consume()
				if ctk.Kind != lexer.TokIdent && ctk.Kind != lexer.TokKeyword {
					return nil, p.errorf("expected column name after UPDATE OF")
				}
				stmt.UpdateCols = append(stmt.UpdateCols, ctk.Value)
				if !p.match(lexer.TokComma) {
					break
				}
			}
		}
	case p.matchKeyword("DELETE"):
		stmt.Event = ast.TriggerDelete
	default:
		return nil, p.errorf("expected INSERT, UPDATE or DELETE event")
	}

	if !p.matchKeyword("ON") {
		return nil, p.errorf("expected ON after trigger event")
	}
	tk = p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected table name")
	}
	stmt.Table = tk.Value

	// Skip optional FOR EACH ROW (accepted but ignored; SQLite default).
	p.matchKeyword("FOR")
	p.matchKeyword("EACH")
	p.matchKeyword("ROW")

	// Optional WHEN expr — SQLite does not require parentheses.
	if p.matchKeyword("WHEN") {
		expr, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		stmt.When = expr
	}

	if !p.matchKeyword("BEGIN") {
		return nil, p.errorf("expected BEGIN")
	}

	// SQLite requires at least one statement in the trigger body.
	if p.matchKeyword("END") {
		return nil, p.errorf("expected trigger body statement before END")
	}

	// Multi-statement body: stmt; [stmt; ...] END
	for {
		if p.matchKeyword("END") {
			break
		}
		body, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		stmt.Bodies = append(stmt.Bodies, body)
		if p.matchKeyword("END") {
			break
		}
		if !p.match(lexer.TokSemicolon) {
			return nil, p.errorf("expected ';' or END after trigger statement")
		}
	}
	endTok := p.peek()
	stmt.SQL = strings.TrimSpace(p.sourceSlice(startTok.Pos, endTok.Pos))
	return stmt, nil
}

func (p *Parser) parseUpsertClause() (*ast.UpsertClause, error) {
	uc := &ast.UpsertClause{}
	if p.match(lexer.TokLParen) {
		for {
			tk := p.consume()
			if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected column name in ON CONFLICT")
			}
			uc.Columns = append(uc.Columns, tk.Value)
			if !p.match(lexer.TokComma) {
				break
			}
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')'")
		}
	}
	if !p.matchKeyword("DO") {
		return nil, p.errorf("expected DO after ON CONFLICT")
	}
	if p.matchKeyword("NOTHING") {
		uc.DoNothing = true
		return uc, nil
	}
	if !p.matchKeyword("UPDATE") || !p.matchKeyword("SET") {
		return nil, p.errorf("expected DO UPDATE SET or DO NOTHING")
	}
	for {
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected column name in SET")
		}
		col := tk.Value
		if !p.match(lexer.TokEQ) {
			return nil, p.errorf("expected =")
		}
		// Handle "excluded.col" references
		e, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		uc.Sets = append(uc.Sets, ast.UpsertSet{Column: col, Expr: e})
		if !p.match(lexer.TokComma) {
			break
		}
	}
	// Optional DO UPDATE SET ... WHERE condition.
	if p.matchKeyword("WHERE") {
		cond, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		uc.Where = cond
	}
	return uc, nil
}

// parseCreateVirtualTable handles: CREATE VIRTUAL TABLE name USING module(args)
func (p *Parser) parseCreateVirtualTable() (ast.Stmt, error) {
	st := &ast.CreateVirtualTableStmt{}
	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected virtual table name")
	}
	st.Name = tk.Value
	if !p.matchKeyword("USING") {
		return nil, p.errorf("expected USING after virtual table name")
	}
	modTk := p.consume()
	if modTk.Kind != lexer.TokIdent && modTk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected module name after USING")
	}
	st.Module = modTk.Value
	if p.match(lexer.TokLParen) {
		for {
			tk := p.peek()
			if tk.Kind == lexer.TokRParen || tk.Kind == lexer.TokEOF {
				break
			}
			var parts []string
			for {
				cur := p.peek()
				if cur.Kind == lexer.TokComma || cur.Kind == lexer.TokRParen || cur.Kind == lexer.TokEOF {
					break
				}
				switch cur.Kind {
				case lexer.TokPlus:
					p.consume()
					nt := p.peek()
					if nt.Kind == lexer.TokIdent || nt.Kind == lexer.TokKeyword {
						parts = append(parts, "+"+p.consume().Value)
					} else {
						parts = append(parts, "+")
					}
				case lexer.TokString:
					parts = append(parts, "'"+strings.ReplaceAll(p.consume().Value, "'", "''")+"'")
				case lexer.TokIdent, lexer.TokKeyword, lexer.TokInteger, lexer.TokFloat:
					tok := p.consume().Value
					if p.peek().Kind == lexer.TokEQ {
						p.consume()
						vt := p.peek()
						switch vt.Kind {
						case lexer.TokIdent, lexer.TokKeyword, lexer.TokInteger, lexer.TokFloat:
							tok += "=" + p.consume().Value
						case lexer.TokString:
							tok += "='" + strings.ReplaceAll(vt.Value, "'", "''") + "'"
							p.consume()
						}
					}
					parts = append(parts, tok)
				default:
					p.consume()
				}
			}
			if len(parts) > 0 {
				st.Args = append(st.Args, strings.Join(parts, " "))
			}
			if !p.match(lexer.TokComma) {
				break
			}
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')' after virtual table arguments")
		}
	}
	return st, nil
}

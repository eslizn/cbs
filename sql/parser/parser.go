// Package parser is a hand-written Pratt parser for the cbs SQL
// subset. Covers SELECT statements; additional statement kinds
// in the parser
//
// The parser consumes lexer.Token from a *lexer.Lexer and emits ast nodes.
// Errors carry source position (line:column) and the token that caused the
// failure.
package parser

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/lexer"
)

// Error is a parser error carrying source-line context.
type Error struct {
	Msg    string
	Line   int
	Column int
	Token  lexer.Token
}

func (e *Error) Error() string {
	return fmt.Sprintf("parse error at line %d:%d: %s (got %s %q)",
		e.Line, e.Column, e.Msg, e.Token.Kind, e.Token.Value)
}

// Parser turns SQL into ast.Stmt values.
type Parser struct {
	l       *lexer.Lexer
	src     string // original source, used for SQL-text reconstruction
	autoPos int    // running counter for bare '?'

	pushed        []lexer.Token // optional unconsumed lookahead tokens (LIFO)
	recursiveCtes bool          // set while parsing WITH RECURSIVE CTE bodies
	parseDepth    int           // guards Go call stack on deeply nested input
}

// Parse parses zero or more statements separated by ';'. Trailing ';' is
// optional. Empty input yields no statements and no error.
func Parse(src string) ([]ast.Stmt, error) {
	p := &Parser{l: lexer.New(src), src: src}
	var stmts []ast.Stmt
	for {
		// Skip leading semicolons.
		for p.peek().Kind == lexer.TokSemicolon {
			p.consume()
		}
		if p.peek().Kind == lexer.TokEOF {
			break
		}
		s, err := p.parseStmt()
		if err != nil {
			return stmts, err
		}
		if err := ValidateStmtLimits(s); err != nil {
			return stmts, err
		}
		stmts = append(stmts, s)
		if p.peek().Kind == lexer.TokSemicolon {
			p.consume()
		} else if p.peek().Kind != lexer.TokEOF {
			return stmts, p.errorf("expected ';' or EOF after statement")
		}
	}
	return stmts, nil
}

// parseStmt dispatches by leading keyword.
func (p *Parser) parseStmt() (ast.Stmt, error) {
	tk := p.peek()
	if tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected statement keyword")
	}
	switch tk.UpperValue() {
	case "WITH":
		return p.parseWithSelect()
	case "SELECT":
		first, err := p.parseSelectCore()
		if err != nil {
			return nil, err
		}
		return p.parseCompoundTail(first)
	case "INSERT", "REPLACE":
		return p.parseInsert()
	case "UPDATE":
		return p.parseUpdate()
	case "DELETE":
		return p.parseDelete()
	case "CREATE":
		return p.parseCreate()
	case "ALTER":
		return p.parseAlterTable()
	case "DROP":
		return p.parseDrop()
	case "BEGIN":
		p.consume()
		if p.matchKeyword("IMMEDIATE") || p.matchKeyword("EXCLUSIVE") || p.matchKeyword("DEFERRED") {
			// parsed; stored on BeginStmt for future use
		}
		p.matchKeyword("TRANSACTION")
		return &ast.BeginStmt{}, nil
	case "COMMIT", "END":
		p.consume()
		p.matchKeyword("TRANSACTION")
		return &ast.CommitStmt{}, nil
	case "ROLLBACK":
		p.consume()
		p.matchKeyword("TRANSACTION")
		if p.matchKeyword("TO") {
			p.matchKeyword("SAVEPOINT")
			tk := p.consume()
			if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected savepoint name")
			}
			return &ast.SavepointStmt{Name: tk.Value, Kind: "ROLLBACK TO"}, nil
		}
		return &ast.RollbackStmt{}, nil
	case "SAVEPOINT":
		p.consume()
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected savepoint name")
		}
		return &ast.SavepointStmt{Name: tk.Value, Kind: "SAVEPOINT"}, nil
	case "RELEASE":
		p.consume()
		p.matchKeyword("SAVEPOINT")
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected savepoint name")
		}
		return &ast.SavepointStmt{Name: tk.Value, Kind: "RELEASE"}, nil
	case "ANALYZE":
		p.consume()
		// Optional schema qualifier (ignored) or table/index name.
		name := ""
		if p.peek().Kind == lexer.TokIdent || p.peek().Kind == lexer.TokKeyword {
			name = p.consume().Value
			if p.match(lexer.TokDot) {
				next := p.consume()
				if next.Kind != lexer.TokIdent && next.Kind != lexer.TokKeyword {
					return nil, p.wrap(next, "expected table or index name after '.'")
				}
				name = next.Value
			}
		}
		return &ast.AnalyzeStmt{Name: name}, nil
	case "REINDEX":
		p.consume()
		var schema, name string
		expressions := false
		if tok := p.peek(); tok.Kind == lexer.TokIdent || tok.Kind == lexer.TokKeyword {
			isQuoted := tok.Pos >= 0 && tok.Pos < len(p.src) && (p.src[tok.Pos] == '"' || p.src[tok.Pos] == '`' || p.src[tok.Pos] == '[' || p.src[tok.Pos] == '\'')
			first := p.consume()
			if !isQuoted && strings.EqualFold(first.Value, "EXPRESSIONS") && p.peek().Kind != lexer.TokDot {
				expressions = true
			} else {
				name = first.Value
				if p.match(lexer.TokDot) {
					next := p.consume()
					if next.Kind != lexer.TokIdent && next.Kind != lexer.TokKeyword {
						return nil, p.wrap(next, "expected table or index name after '.'")
					}
					schema = name
					name = next.Value
				}
			}
		}
		return &ast.ReindexStmt{Schema: schema, Name: name, Expressions: expressions}, nil
	case "PRAGMA":
		p.consume()
		name := p.consume()
		if name.Kind != lexer.TokIdent && name.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected pragma name")
		}
		out := &ast.PragmaStmt{Name: name.Value}
		// Optional attached-database qualifier: PRAGMA aux.table_info(t).
		if p.match(lexer.TokDot) {
			schema := name.Value
			name = p.consume()
			if name.Kind != lexer.TokIdent && name.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected pragma name after schema qualifier")
			}
			out.Schema = schema
			out.Name = name.Value
		}
		if p.match(lexer.TokEQ) {
			value := p.consume()
			if value.Kind == lexer.TokEOF || value.Kind == lexer.TokSemicolon {
				return nil, p.errorf("expected pragma value")
			}
			out.Value = value.Value
			// Signed numeric values: `PRAGMA cache_size = -2048`.
			if (value.Value == "-" || value.Value == "+") && (p.peek().Kind == lexer.TokInteger || p.peek().Kind == lexer.TokFloat) {
				out.Value += p.consume().Value
			}
		} else if p.match(lexer.TokLParen) {
			value := p.consume()
			if value.Kind == lexer.TokEOF || value.Kind == lexer.TokSemicolon || value.Kind == lexer.TokRParen {
				return nil, p.errorf("expected pragma argument")
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')' after pragma argument")
			}
			out.Value = value.Value
		}
		return out, nil
	case "VACUUM":
		p.consume()
		vac := &ast.VacuumStmt{}
		if p.matchKeyword("INTO") {
			tk := p.consume()
			if tk.Kind != lexer.TokString {
				return nil, p.errorf("expected string literal after VACUUM INTO")
			}
			vac.Target = tk.Value
			return vac, nil
		}
		// Optional schema name (only "main" is meaningful).
		if p.peek().Kind == lexer.TokIdent || p.peek().Kind == lexer.TokKeyword {
			p.consume()
		}
		if p.matchKeyword("INTO") {
			tk := p.consume()
			if tk.Kind != lexer.TokString {
				return nil, p.errorf("expected string literal after VACUUM INTO")
			}
			vac.Target = tk.Value
		}
		return vac, nil
	case "EXPLAIN":
		p.consume()
		queryPlan := false
		if p.matchKeyword("QUERY") {
			if !p.matchKeyword("PLAN") {
				return nil, p.errorf("expected PLAN after EXPLAIN QUERY")
			}
			queryPlan = true
		}
		inner, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		return &ast.ExplainStmt{QueryPlan: queryPlan, Statement: inner}, nil
	case "ATTACH":
		return p.parseAttach()
	case "DETACH":
		return p.parseDetach()
	}
	return nil, p.errorf("statement %q not supported", tk.Value)
}

// parseSelectCore parses a SELECT without trailing ORDER BY / LIMIT /
// OFFSET: those belong to the enclosing compound (if any).
func (p *Parser) parseSelectCore() (*ast.SelectStmt, error) {
	if !p.matchKeyword("SELECT") {
		return nil, p.errorf("expected SELECT")
	}
	return p.parseSelectBodyCore()
}

// parseQuery parses a SELECT or a compound SELECT chain (with
// compound-level ORDER BY / LIMIT / OFFSET), returning either a
// *SelectStmt or a *ast.UnionStmt.
func (p *Parser) parseQuery() (ast.Query, error) {
	p.parseDepth++
	defer func() { p.parseDepth-- }()
	if MaxExprDepth > 0 && p.parseDepth > MaxExprDepth*2+64 {
		return nil, exprDepthError(MaxExprDepth)
	}
	if p.peek().Kind == lexer.TokKeyword && p.peek().UpperValue() == "WITH" {
		st, err := p.parseWithSelect()
		if err != nil {
			return nil, err
		}
		switch st.(type) {
		case *ast.SelectStmt, *ast.UnionStmt:
			return st, nil
		default:
			return nil, p.errorf("expected SELECT after WITH")
		}
	}
	first, err := p.parseSelectCore()
	if err != nil {
		return nil, err
	}
	return p.parseCompoundTail(first)
}

// parseCompoundTail continues a compound chain after the first SELECT:
// `UNION [ALL] / INTERSECT / EXCEPT SELECT ...` repeatedly (all operators
// are left-associative with equal precedence), then the compound-level
// ORDER BY / LIMIT / OFFSET. For a plain select (no operator seen) the
// terminal clauses are parsed into the select itself.
func (p *Parser) parseCompoundTail(first *ast.SelectStmt) (ast.Query, error) {
	head := &ast.UnionStmt{Right: first}
	cur := head
	for {
		var op string
		switch {
		case p.matchKeyword("UNION"):
			op = "UNION"
		case p.matchKeyword("INTERSECT"):
			op = "INTERSECT"
		case p.matchKeyword("EXCEPT"):
			op = "EXCEPT"
		default:
			if p.peek().Kind == lexer.TokRParen {
				// A closing paren means this query is a subquery (or CTE
				// body): any ORDER BY / LIMIT after the paren belongs to
				// the enclosing statement, so leave them unconsumed.
				if cur == head {
					return first, nil
				}
				return cur, nil
			}
			if cur == head {
				if err := p.parseSelectTerminal(first); err != nil {
					return nil, err
				}
				return first, nil
			}
			if err := p.parseCompoundTerminal(cur); err != nil {
				return nil, err
			}
			return cur, nil
		}
		all := op == "UNION" && p.matchKeyword("ALL")
		right, err := p.parseSelectCore()
		if err != nil {
			return nil, err
		}
		cur = &ast.UnionStmt{Left: cur, Right: right, Op: op, All: all}
	}
}

// parseWithSelect handles `WITH [RECURSIVE] cte AS (SELECT ...), ... SELECT ...`.
func (p *Parser) parseWithSelect() (ast.Stmt, error) {
	if !p.matchKeyword("WITH") {
		return nil, p.errorf("expected WITH")
	}
	recursive := p.matchKeyword("RECURSIVE")

	wc := &ast.WithClause{Recursive: recursive}
	prevRecursive := p.recursiveCtes
	p.recursiveCtes = recursive
	defer func() { p.recursiveCtes = prevRecursive }()
	for {
		cte, err := p.parseOneCTE()
		if err != nil {
			return nil, err
		}
		wc.CTEs = append(wc.CTEs, *cte)
		if !p.match(lexer.TokComma) {
			break
		}
	}

	// The body may be a SELECT (or compound), or DML (INSERT/UPDATE/
	// DELETE) — the CTE prefix applies to all of them.
	if p.matchKeyword("SELECT") {
		first, err := p.parseSelectBodyCore()
		if err != nil {
			return nil, err
		}
		q, err := p.parseCompoundTail(first)
		if err != nil {
			return nil, err
		}
		switch body := q.(type) {
		case *ast.SelectStmt:
			body.With = wc
			return body, nil
		case *ast.UnionStmt:
			body.With = wc
			return body, nil
		}
	}
	if p.peek().Kind == lexer.TokKeyword {
		switch p.peek().UpperValue() {
		case "INSERT", "REPLACE":
			st, err := p.parseInsert()
			if err != nil {
				return nil, err
			}
			// SQLite 3.53.4 rejects ON CONFLICT after a WITH-prefixed
			// INSERT ... SELECT.
			if st.Select != nil && st.Upsert != nil {
				return nil, p.errorf("near \"DO\": syntax error")
			}
			st.With = wc
			return st, nil
		case "UPDATE":
			st, err := p.parseUpdate()
			if err != nil {
				return nil, err
			}
			st.With = wc
			return st, nil
		case "DELETE":
			st, err := p.parseDelete()
			if err != nil {
				return nil, err
			}
			st.With = wc
			return st, nil
		}
	}
	return nil, p.errorf("expected SELECT, INSERT, UPDATE or DELETE after WITH")
}

// parseOneCTE parses `name [(col1, col2, ...)] AS (SELECT ...)`.
func (p *Parser) parseOneCTE() (*ast.CTE, error) {
	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected CTE name")
	}
	cte := &ast.CTE{Name: tk.Value}

	// Optional column alias list.
	if p.peek().Kind == lexer.TokLParen {
		p.consume() // (
		for {
			colTk := p.consume()
			if colTk.Kind != lexer.TokIdent && colTk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected column name in CTE column list")
			}
			cte.Columns = append(cte.Columns, colTk.Value)
			if p.match(lexer.TokComma) {
				continue
			}
			break
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')'")
		}
	}

	if !p.matchKeyword("AS") {
		return nil, p.errorf("expected AS after CTE name")
	}
	if !p.match(lexer.TokLParen) {
		return nil, p.errorf("expected '(' after AS")
	}
	if !p.matchKeyword("SELECT") {
		return nil, p.errorf("expected SELECT after AS (")
	}
	first, err := p.parseSelectBodyCore()
	if err != nil {
		return nil, err
	}
	q, err := p.parseCompoundTail(first)
	if err != nil {
		return nil, err
	}
	// The CTE body may be a compound. For WITH RECURSIVE, only UNION /
	// UNION ALL introduces a recursive step; INTERSECT/EXCEPT stay ordinary
	// compound queries.
	switch body := q.(type) {
	case *ast.SelectStmt:
		cte.Query = body
	case *ast.UnionStmt:
		if p.recursiveCtes {
			if anchor, rec, all, ok := body.SplitRecursiveCTE(cte.Name); ok {
				cte.Query = anchor
				cte.RecursiveQuery = rec
				cte.RecursiveAll = all
				break
			}
		}
		cte.Query = body
	}
	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')' after CTE subquery")
	}
	return cte, nil
}

// parseSelectBodyCore parses the rest of a SELECT after the leading
// `SELECT` keyword, up to (but excluding) ORDER BY / LIMIT / OFFSET.
func (p *Parser) parseSelectBodyCore() (*ast.SelectStmt, error) {
	s := &ast.SelectStmt{}

	if p.matchKeyword("DISTINCT") {
		s.Distinct = true
	} else {
		p.matchKeyword("ALL")
	}
	cols, err := p.parseResultCols()
	if err != nil {
		return nil, err
	}
	s.Cols = cols

	if p.matchKeyword("FROM") {
		s.From, err = p.parseFromClause()
		if err != nil {
			return nil, err
		}
	}
	if p.matchKeyword("WHERE") {
		s.Where, err = p.parseExpr(0)
		if err != nil {
			return nil, err
		}
	}
	if p.matchKeyword("GROUP") {
		if !p.matchKeyword("BY") {
			return nil, p.errorf("expected BY after GROUP")
		}
		for {
			e, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			s.GroupBy = append(s.GroupBy, e)
			if !p.match(lexer.TokComma) {
				break
			}
		}
	}
	if p.matchKeyword("HAVING") {
		s.Having, err = p.parseExpr(0)
		if err != nil {
			return nil, err
		}
	}
	if p.matchKeyword("WINDOW") {
		for {
			nameTk := p.consume()
			if nameTk.Kind != lexer.TokIdent && nameTk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected window name after WINDOW")
			}
			if !p.matchKeyword("AS") {
				return nil, p.errorf("expected AS after window name")
			}
			if !p.match(lexer.TokLParen) {
				return nil, p.errorf("expected '(' after AS")
			}
			spec := ast.OverClause{}
			if err := p.parseOverSpecBody(&spec); err != nil {
				return nil, err
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')' after window definition")
			}
			s.WindowDefs = append(s.WindowDefs, ast.WindowDef{Name: nameTk.Value, Spec: spec})
			if !p.match(lexer.TokComma) {
				break
			}
		}
	}
	return s, nil
}

// parseSelectTerminal parses ORDER BY / LIMIT / OFFSET into a plain
// select (one that is not part of a compound).
func (p *Parser) parseSelectTerminal(s *ast.SelectStmt) error {
	var order []ast.OrderTerm
	var limit, offset ast.Expr
	if err := p.parseTerminalClauses(&order, &limit, &offset); err != nil {
		return err
	}
	s.OrderBy = order
	s.Limit = limit
	s.Offset = offset
	return nil
}

// parseCompoundTerminal parses ORDER BY / LIMIT / OFFSET into the top
// node of a compound chain (they apply to the whole compound result).
func (p *Parser) parseCompoundTerminal(u *ast.UnionStmt) error {
	var order []ast.OrderTerm
	var limit, offset ast.Expr
	if err := p.parseTerminalClauses(&order, &limit, &offset); err != nil {
		return err
	}
	u.OrderBy = order
	u.Limit = limit
	u.Offset = offset
	return nil
}

// parseTerminalClauses parses the shared ORDER BY / LIMIT / OFFSET tail.
func (p *Parser) parseTerminalClauses(order *[]ast.OrderTerm, limit, offset *ast.Expr) error {
	if p.matchKeyword("ORDER") {
		if !p.matchKeyword("BY") {
			return p.errorf("expected BY after ORDER")
		}
		for {
			ot, err := p.parseOrderTerm()
			if err != nil {
				return err
			}
			*order = append(*order, ot)
			if !p.match(lexer.TokComma) {
				break
			}
		}
	}
	if p.matchKeyword("LIMIT") {
		e, err := p.parseExpr(0)
		if err != nil {
			return err
		}
		*limit = e
	}
	if p.matchKeyword("OFFSET") {
		e, err := p.parseExpr(0)
		if err != nil {
			return err
		}
		*offset = e
	}
	return nil
}

func (p *Parser) parseResultCols() ([]ast.ResultCol, error) {
	var cols []ast.ResultCol
	for {
		// Bare '*'?
		if p.peek().Kind == lexer.TokStar {
			p.consume()
			cols = append(cols, ast.ResultCol{Star: true})
		} else {
			e, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			rc := ast.ResultCol{Expr: e}
			// Optional AS alias / bare alias ident.
			if p.matchKeyword("AS") {
				tk := p.consume()
				if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
					return nil, p.errorf("expected alias after AS")
				}
				rc.Alias = tk.Value
			} else if p.peek().Kind == lexer.TokIdent {
				rc.Alias = p.consume().Value
			}
			cols = append(cols, rc)
		}
		if !p.match(lexer.TokComma) {
			break
		}
	}
	return cols, nil
}

// parseTableRef parses a table reference. When allowFuncArgs is true, a
// parenthesised argument list marks the reference as a table-valued
// function (FROM name(arg1, arg2, ...)); DML targets (INSERT INTO /
// UPDATE / DELETE / REPLACE INTO) pass false so their own parenthesised
// column lists are not mistaken for function arguments.
func (p *Parser) parseTableRef(allowFuncArgs bool) (*ast.TableRef, error) {
	tk := p.consume()
	if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected table name")
	}
	tr := &ast.TableRef{Name: tk.Value}
	// schema.table?
	if p.peek().Kind == lexer.TokDot {
		p.consume()
		nameTk := p.consume()
		if nameTk.Kind != lexer.TokIdent && nameTk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected table name after '.'")
		}
		tr.Schema = tr.Name
		tr.Name = nameTk.Value
	}
	// Table-valued function: FROM name(arg1, arg2, ...). Only a plain
	// (non schema-qualified) name may be a table-valued function.
	if allowFuncArgs && tr.Schema == "" && p.peek().Kind == lexer.TokLParen {
		p.consume() // (
		// Empty arg list `f()` is allowed (the module decides validity).
		tr.Args = []ast.Expr{}
		if !p.match(lexer.TokRParen) {
			for {
				e, err := p.parseExpr(0)
				if err != nil {
					return nil, err
				}
				tr.Args = append(tr.Args, e)
				if !p.match(lexer.TokComma) {
					break
				}
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')' after table-function arguments")
			}
		}
	}
	// optional alias
	if p.matchKeyword("AS") {
		alias := p.consume()
		if alias.Kind != lexer.TokIdent && alias.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected alias after AS")
		}
		tr.Alias = alias.Value
	} else if next := p.peek(); next.Kind == lexer.TokIdent {
		// Bare alias: TokIdent is never an unquoted SQL keyword (quoted keywords
		// like `"join"` are intentionally TokIdent and valid aliases).
		tr.Alias = p.consume().Value
	}
	// NOT INDEXED is a planner hint with no semantic effect. INDEXED
	// is lexed as an identifier, not a keyword.
	if p.matchKeyword("NOT") {
		tk := p.consume()
		if !strings.EqualFold(tk.Value, "INDEXED") {
			return nil, p.errorf("expected INDEXED after NOT")
		}
	}

	return tr, nil
}

// parseUsingList consumes `(c1, c2, ...)` (the USING keyword has already
// been consumed) and returns the column-name list. Analyzer expands the
// list into ON <expr> once source aliases + offsets are known.
func (p *Parser) parseUsingList() ([]string, error) {
	if !p.match(lexer.TokLParen) {
		return nil, p.errorf("expected '(' after USING")
	}
	var cols []string
	for {
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected column name in USING")
		}
		cols = append(cols, tk.Value)
		if p.match(lexer.TokComma) {
			continue
		}
		break
	}
	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')' after USING columns")
	}
	if len(cols) == 0 {
		return nil, p.errorf("USING requires at least one column")
	}
	return cols, nil
}

// parseSubqueryOrTableRef handles both base table names and
// parenthesised sub-SELECTs with a mandatory alias.
func (p *Parser) parseSubqueryOrTableRef() (ast.FromItem, error) {
	if p.peek().Kind == lexer.TokLParen {
		p.consume() // (
		if p.peek().Kind == lexer.TokKeyword && p.peek().UpperValue() == "VALUES" {
			return p.parseParenValuesRef()
		}
		if !(p.peek().Kind == lexer.TokKeyword && (p.peek().UpperValue() == "SELECT" || p.peek().UpperValue() == "WITH")) {
			// Parenthesized join tree as the first FROM operand.
			inner, err := p.parseFromClause()
			if err != nil {
				return nil, err
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')' after parenthesized join")
			}
			// The parenthesized join tree may carry an alias.
			if p.matchKeyword("AS") {
				tk := p.consume()
				if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
					return nil, p.errorf("expected alias after AS")
				}
				return &ast.ParenJoinRef{Inner: inner, Alias: tk.Value}, nil
			}
			if p.peek().Kind == lexer.TokIdent {
				return &ast.ParenJoinRef{Inner: inner, Alias: p.consume().Value}, nil
			}
			return &ast.ParenJoinRef{Inner: inner}, nil
		}
		sub, err := p.parseQuery()
		if err != nil {
			return nil, err
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')' after subquery")
		}
		// Optional alias: SQLite allows omitting it, in which case the
		// subquery's columns are referenced unqualified.
		var alias string
		if p.matchKeyword("AS") {
			tk := p.consume()
			if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected alias after AS")
			}
			alias = tk.Value
		} else if p.peek().Kind == lexer.TokIdent {
			alias = p.consume().Value
		}
		return &ast.SubqueryRef{Query: sub, Alias: alias}, nil
	}
	tr, err := p.parseTableRef(true)
	if err != nil {
		return nil, err
	}
	return tr, nil
}

// parseParenValuesRef parses a parenthesised VALUES list used as a FROM
// operand: `(VALUES (e1,...), (e2,...)) [AS alias]`. The opening
// parenthesis has already been consumed by the caller.
func (p *Parser) parseParenValuesRef() (ast.FromItem, error) {
	if !p.matchKeyword("VALUES") {
		return nil, p.errorf("expected VALUES")
	}
	var rows [][]ast.Expr
	for {
		if !p.match(lexer.TokLParen) {
			return nil, p.errorf("expected '(' before VALUES tuple")
		}
		var row []ast.Expr
		for {
			e, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			row = append(row, e)
			if !p.match(lexer.TokComma) {
				break
			}
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')' after VALUES tuple")
		}
		rows = append(rows, row)
		if !p.match(lexer.TokComma) {
			break
		}
	}
	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')' after VALUES list")
	}
	var alias string
	if p.matchKeyword("AS") {
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected alias after AS")
		}
		alias = tk.Value
	} else if p.peek().Kind == lexer.TokIdent {
		alias = p.consume().Value
	}
	return &ast.ValuesRef{Rows: rows, Alias: alias}, nil
}

// parseFromItem parses a FROM operand: a parenthesized join tree, a
// parenthesized subquery, or a base table reference.
func (p *Parser) parseFromItem() (ast.FromItem, error) {
	if p.peek().Kind != lexer.TokLParen {
		return p.parseTableRef(true)
	}
	p.consume() // (
	// Parenthesized join tree: (t1 JOIN t2 ON ...) or a subquery.
	if p.peek().Kind == lexer.TokKeyword && p.peek().UpperValue() == "VALUES" {
		return p.parseParenValuesRef()
	}
	if p.peek().Kind == lexer.TokKeyword && (p.peek().UpperValue() == "SELECT" || p.peek().UpperValue() == "WITH") {
		sub, err := p.parseQuery()
		if err != nil {
			return nil, err
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')' after subquery")
		}
		var alias string
		if p.matchKeyword("AS") {
			tk := p.consume()
			if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected alias after AS")
			}
			alias = tk.Value
		} else if p.peek().Kind == lexer.TokIdent {
			alias = p.consume().Value
		}
		return &ast.SubqueryRef{Query: sub, Alias: alias}, nil
	}
	inner, err := p.parseFromClause()
	if err != nil {
		return nil, err
	}
	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')' after parenthesized join")
	}
	// The parenthesized join tree may carry an alias.
	if p.matchKeyword("AS") {
		tk := p.consume()
		if tk.Kind != lexer.TokIdent && tk.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected alias after AS")
		}
		return &ast.ParenJoinRef{Inner: inner, Alias: tk.Value}, nil
	}
	if p.peek().Kind == lexer.TokIdent {
		return &ast.ParenJoinRef{Inner: inner, Alias: p.consume().Value}, nil
	}
	return &ast.ParenJoinRef{Inner: inner}, nil
}

// parseFromClause parses one or more table references chained by JOIN.
// The result is left-associative: `t1 JOIN t2 ON _ JOIN t3 ON _` becomes
// Join(Join(t1,t2,A), t3, B).
func (p *Parser) parseFromClause() (ast.FromItem, error) {
	left, err := p.parseSubqueryOrTableRef()
	if err != nil {
		return nil, err
	}
	var cur ast.FromItem = left

	for {
		if p.peek().Kind == lexer.TokComma {
			// Comma-join: `a, b` → CROSS JOIN (INNER with ON TRUE).
			p.consume() // ,
			right, err := p.parseFromItem()
			if err != nil {
				return nil, err
			}
			cur = &ast.JoinExpr{Left: cur, Type: ast.JoinInner, Right: right,
				On: &ast.Literal{Kind: ast.LitTrue}}
			continue
		}

		if p.peek().Kind != lexer.TokKeyword {
			return cur, nil
		}
		var jt ast.JoinType
		switch p.peek().UpperValue() {
		case "NATURAL":
			p.consume()
			// Optional INNER / LEFT [OUTER] / RIGHT [OUTER] / FULL [OUTER] before JOIN.
			if p.peek().Kind == lexer.TokKeyword {
				switch p.peek().UpperValue() {
				case "LEFT":
					p.consume()
					p.matchKeyword("OUTER")
					jt = ast.JoinLeft
				case "RIGHT":
					p.consume()
					p.matchKeyword("OUTER")
					jt = ast.JoinRight
				case "FULL":
					p.consume()
					p.matchKeyword("OUTER")
					jt = ast.JoinFull
				case "INNER":
					p.consume()
					jt = ast.JoinInner
				}
			}
			if !p.matchKeyword("JOIN") {
				return nil, p.errorf("expected JOIN after NATURAL")
			}
			right, err := p.parseFromItem()
			if err != nil {
				return nil, err
			}
			cur = &ast.JoinExpr{Left: cur, Type: jt, Right: right, Natural: true}
			continue
		case "CROSS":
			p.consume()
			if !p.matchKeyword("JOIN") {
				return nil, p.errorf("expected JOIN after CROSS")
			}
			jt = ast.JoinInner
		case "LEFT":
			p.consume()
			p.matchKeyword("OUTER") // optional
			if !p.matchKeyword("JOIN") {
				return nil, p.errorf("expected JOIN after LEFT")
			}
			jt = ast.JoinLeft
		case "RIGHT":
			p.consume()
			p.matchKeyword("OUTER") // optional
			if !p.matchKeyword("JOIN") {
				return nil, p.errorf("expected JOIN after RIGHT")
			}
			jt = ast.JoinRight
		case "FULL":
			p.consume()
			p.matchKeyword("OUTER") // optional
			if !p.matchKeyword("JOIN") {
				return nil, p.errorf("expected JOIN after FULL")
			}
			jt = ast.JoinFull
		case "INNER":
			p.consume()
			if !p.matchKeyword("JOIN") {
				return nil, p.errorf("expected JOIN after INNER")
			}
			jt = ast.JoinInner
		case "JOIN":
			p.consume()
			jt = ast.JoinInner
		default:
			// Not a JOIN — end of chain.
			return cur, nil
		}

		// The right side may be a parenthesized join tree, a subquery,
		// or a base table.
		right, err := p.parseFromItem()
		if err != nil {
			return nil, err
		}
		var (
			on    ast.Expr
			using []string
		)
		if p.matchKeyword("USING") {
			using, err = p.parseUsingList()
			if err != nil {
				return nil, err
			}
		} else if p.matchKeyword("ON") {
			on, err = p.parseExpr(0)
			if err != nil {
				return nil, err
			}
		} else {
			// SQLite accepts JOIN without ON or USING: the join behaves
			// as a CROSS JOIN (predicate TRUE), including for
			// LEFT/RIGHT/FULL which then never NULL-extend.
			on = &ast.Literal{Kind: ast.LitTrue}
		}
		cur = &ast.JoinExpr{Left: cur, Type: jt, Right: right, On: on, Using: using}
	}
}

// parseLimitExpr parses a LIMIT expression (integer literal or param).
func (p *Parser) parseLimitExpr() ast.Expr {
	e, err := p.parseExpr(0)
	if err != nil {
		return &ast.Literal{Kind: ast.LitInt, Int: -1}
	}
	return e
}

func (p *Parser) parseOrderTerm() (ast.OrderTerm, error) {
	e, err := p.parseExpr(0)
	if err != nil {
		return ast.OrderTerm{}, err
	}
	ot := ast.OrderTerm{Expr: e}
	if p.matchKeyword("ASC") {
	} else if p.matchKeyword("DESC") {
		ot.Desc = true
	}
	if p.matchKeyword("NULLS") {
		ot.NullsSet = true
		if p.matchKeyword("FIRST") {
			ot.NullsFirst = true
		} else if p.matchKeyword("LAST") {
			ot.NullsFirst = false
		} else {
			return ast.OrderTerm{}, p.errorf("expected FIRST or LAST after NULLS")
		}
	}
	return ot, nil
}

// ---- expression parser (Pratt) ------------------------------------------

// Binding powers (higher = tighter binding).
const (
	bpNone    = 0
	bpOr      = 10
	bpAnd     = 20
	bpNot     = 30
	bpEqual   = 35 // =, ==, !=, <>, IS, IN, LIKE, GLOB, MATCH, BETWEEN
	bpCompare = 40 // <, <=, >, >=
	bpBit     = 50
	bpAdd     = 60
	bpMul     = 70
	bpConcat  = 75 // ||, ->, ->>
	bpUnary   = 80
	bpPrimary = 100
)

// parseExpr parses an expression where the next operator must have binding
// power > minBP; that gives standard operator precedence.
func (p *Parser) parseExpr(minBP int) (ast.Expr, error) {
	left, err := p.parsePrefix()
	if err != nil {
		return nil, err
	}
	for {
		tk := p.peek()
		// Postfix COLLATE binds tighter than comparisons and applies to
		// the whole expression parsed so far.
		if tk.Kind == lexer.TokKeyword && tk.UpperValue() == "COLLATE" {
			p.consume()
			name := p.consume()
			if name.Kind != lexer.TokIdent && name.Kind != lexer.TokKeyword {
				return nil, p.wrap(name, "expected collation name after COLLATE")
			}
			left = &ast.CollateExpr{Expr: left, Name: name.Value}
			continue
		}
		bp := infixBP(tk)
		if bp == bpNone || bp < minBP {
			break
		}

		// Special treatment for keyword-driven "infixes": IS / IN / LIKE /
		// BETWEEN / NOT (which can introduce NOT IN / NOT LIKE).
		if tk.Kind == lexer.TokKeyword {
			switch tk.UpperValue() {
			case "AND":
				p.consume()
				right, err := p.parseExpr(bp + 1)
				if err != nil {
					return nil, err
				}
				left = &ast.BinaryOp{Op: "AND", Left: left, Right: right}
				continue
			case "OR":
				p.consume()
				right, err := p.parseExpr(bp + 1)
				if err != nil {
					return nil, err
				}
				left = &ast.BinaryOp{Op: "OR", Left: left, Right: right}
				continue
			case "IS":
				p.consume()
				not := false
				if p.matchKeyword("NOT") {
					not = true
				}
				if p.matchKeyword("NULL") {
					left = &ast.IsNullExpr{Expr: left, Not: not}
					continue
				}
				if p.matchKeyword("DISTINCT") {
					if !p.matchKeyword("FROM") {
						return nil, p.errorf("expected FROM after DISTINCT")
					}
					right, err := p.parseExpr(bp + 1)
					if err != nil {
						return nil, err
					}
					left = &ast.IsDistinctFromExpr{Left: left, Right: right, Not: not}
					continue
				}
				if p.matchKeyword("TRUE") {
					op := "IS TRUE"
					if not {
						op = "IS NOT TRUE"
					}
					left = &ast.BinaryOp{Op: op, Left: left, Right: &ast.Literal{Kind: ast.LitTrue, Int: 1}}
					continue
				}
				if p.matchKeyword("FALSE") {
					op := "IS FALSE"
					if not {
						op = "IS NOT FALSE"
					}
					left = &ast.BinaryOp{Op: op, Left: left, Right: &ast.Literal{Kind: ast.LitFalse, Int: 0}}
					continue
				}
				// IS / IS NOT accept any right-hand expression (SQLite
				// folds them into = / != with NULL semantics).
				right, err := p.parseExpr(bp + 1)
				if err != nil {
					return nil, err
				}
				op := "IS"
				if not {
					op = "IS NOT"
				}
				left = &ast.BinaryOp{Op: op, Left: left, Right: right}
				continue
			case "IN":
				p.consume()
				if p.match(lexer.TokLParen) {
					if p.peek().Kind == lexer.TokKeyword && (p.peek().UpperValue() == "SELECT" || p.peek().UpperValue() == "WITH") {
						query, err := p.parseQuery()
						if err != nil {
							return nil, err
						}
						if !p.match(lexer.TokRParen) {
							return nil, p.errorf("expected ')' after IN subquery")
						}
						left = &ast.InSubqueryExpr{Expr: left, Query: query}
						continue
					}
					vals, err := p.parseInListRest()
					if err != nil {
						return nil, err
					}
					left = &ast.InListExpr{Expr: left, Values: vals}
					continue
				}
				// Legacy SQLite: expr IN table-name is equivalent to
				// expr IN (SELECT * FROM table-name).
				table, err := p.parseTableRef(false)
				if err != nil {
					return nil, p.errorf("expected '(' or table name after IN")
				}
				left = &ast.InSubqueryExpr{Expr: left, Query: legacyInTableQuery(table)}
				continue
			case "LIKE":
				p.consume()
				right, err := p.parseExpr(bp + 1)
				if err != nil {
					return nil, err
				}
				var esc ast.Expr
				if p.matchKeyword("ESCAPE") {
					esc, err = p.parseExpr(bpCompare + 1)
					if err != nil {
						return nil, err
					}
				}
				left = &ast.LikeExpr{Expr: left, Pattern: right, Escape: esc}
				continue
			case "GLOB":
				p.consume()
				right, err := p.parseExpr(bp + 1)
				if err != nil {
					return nil, err
				}
				left = &ast.LikeExpr{Expr: left, Pattern: right, Glob: true}
				continue
			case "MATCH":
				p.consume()
				right, err := p.parseExpr(bp + 1)
				if err != nil {
					return nil, err
				}
				left = &ast.MatchExpr{Expr: left, Pattern: right}
				continue
			case "BETWEEN":
				p.consume()
				lo, err := p.parseExpr(bp + 1)
				if err != nil {
					return nil, err
				}
				if !p.matchKeyword("AND") {
					return nil, p.errorf("expected AND after BETWEEN")
				}
				hi, err := p.parseExpr(bp + 1)
				if err != nil {
					return nil, err
				}
				left = &ast.BetweenExpr{Expr: left, Lower: lo, Upper: hi}
				continue
			case "NOT":
				// Postfix-ish "NOT IN" / "NOT LIKE".
				p.consume()
				kw := p.peek()
				if kw.Kind != lexer.TokKeyword {
					return nil, p.errorf("expected IN, LIKE, GLOB, or BETWEEN after NOT")
				}
				switch kw.UpperValue() {
				case "IN":
					p.consume()
					if p.match(lexer.TokLParen) {
						if p.peek().Kind == lexer.TokKeyword && (p.peek().UpperValue() == "SELECT" || p.peek().UpperValue() == "WITH") {
							query, err := p.parseQuery()
							if err != nil {
								return nil, err
							}
							if !p.match(lexer.TokRParen) {
								return nil, p.errorf("expected ')' after IN subquery")
							}
							left = &ast.InSubqueryExpr{Expr: left, Query: query, Not: true}
							continue
						}
						vals, err := p.parseInListRest()
						if err != nil {
							return nil, err
						}
						left = &ast.InListExpr{Expr: left, Values: vals, Not: true}
						continue
					}
					// Legacy SQLite: expr NOT IN table-name.
					table, err := p.parseTableRef(false)
					if err != nil {
						return nil, p.errorf("expected '(' or table name after NOT IN")
					}
					left = &ast.InSubqueryExpr{Expr: left, Query: legacyInTableQuery(table), Not: true}
					continue
				case "LIKE":
					p.consume()
					right, err := p.parseExpr(bp + 1)
					if err != nil {
						return nil, err
					}
					var esc ast.Expr
					if p.matchKeyword("ESCAPE") {
						esc, err = p.parseExpr(bpCompare + 1)
						if err != nil {
							return nil, err
						}
					}
					left = &ast.LikeExpr{Expr: left, Pattern: right, Not: true, Escape: esc}
					continue
				case "GLOB":
					p.consume()
					right, err := p.parseExpr(bp + 1)
					if err != nil {
						return nil, err
					}
					left = &ast.LikeExpr{Expr: left, Pattern: right, Not: true, Glob: true}
					continue
				case "MATCH":
					p.consume()
					right, err := p.parseExpr(bp + 1)
					if err != nil {
						return nil, err
					}
					left = &ast.UnaryOp{Op: "NOT", Expr: &ast.MatchExpr{Expr: left, Pattern: right}}
					continue
				case "BETWEEN":
					p.consume()
					lo, err := p.parseExpr(bp + 1)
					if err != nil {
						return nil, err
					}
					if !p.matchKeyword("AND") {
						return nil, p.errorf("expected AND in NOT BETWEEN")
					}
					hi, err := p.parseExpr(bp + 1)
					if err != nil {
						return nil, err
					}
					left = &ast.BetweenExpr{Expr: left, Lower: lo, Upper: hi, Not: true}
					continue
				case "NULL":
					// Legacy SQLite: expr NOT NULL == expr IS NOT NULL.
					p.consume()
					left = &ast.IsNullExpr{Expr: left, Not: true}
					continue
				}
				return nil, p.errorf("expected IN, LIKE, GLOB, MATCH, BETWEEN or NULL after NOT")
			}
		}

		// Plain symbolic infix.
		op := operatorString(tk)
		if op == "" {
			break
		}
		p.consume()
		right, err := p.parseExpr(bp + 1)
		if err != nil {
			return nil, err
		}
		left = &ast.BinaryOp{Op: op, Left: left, Right: right}
	}
	return left, nil
}

// parsePrefix handles unary prefixes and primaries.
func (p *Parser) parsePrefix() (ast.Expr, error) {
	p.parseDepth++
	defer func() { p.parseDepth-- }()
	if MaxExprDepth > 0 && p.parseDepth > MaxExprDepth+64 {
		return nil, exprDepthError(MaxExprDepth)
	}
	tk := p.peek()
	switch tk.Kind {
	case lexer.TokMinus:
		p.consume()
		operand, err := p.parseExpr(bpUnary)
		if err != nil {
			return nil, err
		}
		if lit, ok := operand.(*ast.Literal); ok {
			if lit.Kind == ast.LitFloat && lit.Raw == "9223372036854775808" {
				// SQLite folds -9223372036854775808 into INT64_MIN
				// (the tokenizer's special case).
				return &ast.Literal{Kind: ast.LitInt, Int: math.MinInt64, Raw: "-9223372036854775808"}, nil
			}
			if lit.Kind == ast.LitInt && lit.Int == math.MinInt64 &&
				(strings.HasPrefix(lit.Raw, "0x") || strings.HasPrefix(lit.Raw, "0X")) {
				return nil, p.wrap(tk, "hex literal too big: -"+lit.Raw)
			}
		}
		return &ast.UnaryOp{Op: "-", Expr: operand}, nil
	case lexer.TokPlus:
		p.consume()
		operand, err := p.parseExpr(bpUnary)
		if err != nil {
			return nil, err
		}
		return &ast.UnaryOp{Op: "+", Expr: operand}, nil
	case lexer.TokTilde:
		p.consume()
		operand, err := p.parseExpr(bpUnary)
		if err != nil {
			return nil, err
		}
		return &ast.UnaryOp{Op: "~", Expr: operand}, nil
	}
	if tk.Kind == lexer.TokKeyword && tk.UpperValue() == "NOT" {
		p.consume()
		operand, err := p.parseExpr(bpNot)
		if err != nil {
			return nil, err
		}
		return &ast.UnaryOp{Op: "NOT", Expr: operand}, nil
	}
	return p.parsePrimary()
}

// parseFloatLenient parses a float literal the way SQLite's sqlite3AtoF
// does: out-of-range values clamp to the nearest representable value
// (1e999 becomes +Inf, 1e-999 becomes 0) instead of failing.
func parseFloatLenient(s string) (float64, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
			return 0, err
		}
	}
	return f, nil
}

// parsePrimary handles literals, column refs, parens, parameters.
func (p *Parser) parsePrimary() (ast.Expr, error) {
	tk := p.consume()
	switch tk.Kind {
	case lexer.TokInteger:
		if n, err := strconv.ParseInt(tk.Value, 0, 64); err == nil {
			return &ast.Literal{Kind: ast.LitInt, Int: n, Raw: tk.Value}, nil
		}
		if strings.HasPrefix(tk.Value, "0x") || strings.HasPrefix(tk.Value, "0X") {
			// SQLite parses hex literals as unsigned 64-bit and
			// reinterprets the bits as int64; larger values are an error.
			u, err := strconv.ParseUint(tk.Value[2:], 16, 64)
			if err != nil {
				return nil, p.wrap(tk, "hex literal too big: "+tk.Value)
			}
			return &ast.Literal{Kind: ast.LitInt, Int: int64(u), Raw: tk.Value}, nil
		}
		// Decimal integers beyond int64: SQLite keeps the exact text and
		// converts at evaluation — 2^63 stays special (see parsePrefix).
		f, err := parseFloatLenient(tk.Value)
		if err != nil {
			return nil, p.wrap(tk, "invalid integer literal")
		}
		return &ast.Literal{Kind: ast.LitFloat, Float: f, Raw: tk.Value}, nil
	case lexer.TokFloat:
		f, err := parseFloatLenient(tk.Value)
		if err != nil {
			return nil, p.wrap(tk, "invalid float literal")
		}
		return &ast.Literal{Kind: ast.LitFloat, Float: f}, nil
	case lexer.TokString:
		return &ast.Literal{Kind: ast.LitString, Str: tk.Value}, nil
	case lexer.TokBlob:
		// Decode hex pairs into raw bytes.
		raw, err := hexDecode(tk.Value)
		if err != nil {
			return nil, p.wrap(tk, "invalid blob literal")
		}
		return &ast.Literal{Kind: ast.LitBlob, Str: raw}, nil
	case lexer.TokKeyword:
		switch tk.UpperValue() {
		case "NULL":
			return &ast.Literal{Kind: ast.LitNull}, nil
		case "TRUE":
			return &ast.Literal{Kind: ast.LitTrue, Int: 1}, nil
		case "FALSE":
			return &ast.Literal{Kind: ast.LitFalse, Int: 0}, nil
		case "CASE":
			return p.parseCaseExpr()
		case "CAST":
			if !p.match(lexer.TokLParen) {
				return nil, p.wrap(tk, "expected ( after CAST")
			}
			e, err := p.parseExpr(0)
			if err != nil {
				return nil, err
			}
			if !p.matchKeyword("AS") {
				return nil, p.errorf("expected AS after CAST(expr")
			}
			var typeWords []string
			for p.peek().Kind == lexer.TokKeyword || p.peek().Kind == lexer.TokIdent {
				typeWords = append(typeWords, p.consume().Value)
			}
			if len(typeWords) == 0 {
				return nil, p.errorf("expected type name after AS")
			}
			if p.match(lexer.TokLParen) {
				if err := p.skipBalanced(); err != nil {
					return nil, err
				}
			}
			typeName := strings.Join(typeWords, " ")
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ) after CAST")
			}
			return &ast.FuncCall{Name: "CAST", Args: []ast.Expr{e, &ast.Literal{Kind: ast.LitString, Str: typeName}}}, nil
		case "EXISTS":
			if !p.match(lexer.TokLParen) {
				return nil, p.errorf("expected ( after EXISTS")
			}
			sub, err := p.parseQuery()
			if err != nil {
				return nil, err
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ) after EXISTS subquery")
			}
			return &ast.ExistsExpr{Query: sub}, nil
		}
		if p.peek().Kind == lexer.TokDot {
			// table-qualified column reference: e.g. excluded.col
			return p.parseColumnRefAfterIdent(tk)
		}
		if p.peek().Kind == lexer.TokLParen {
			// keyword can be a function name: REPLACE(a,b,c), RAISE(...), etc.
			return p.parseFuncCallAfterIdent(tk)
		}
		// SQLite permits keywords as identifiers whenever the surrounding
		// grammar unambiguously expects an expression (notably ROWID).
		return p.parseColumnRefAfterIdent(tk)
	case lexer.TokIdent:
		if p.peek().Kind == lexer.TokLParen {
			return p.parseFuncCallAfterIdent(tk)
		}
		return p.parseColumnRefAfterIdent(tk)
		// Other keywords might be column names — fall through to column ref.
	case lexer.TokLParen:
		if p.peek().Kind == lexer.TokKeyword && (strings.ToUpper(p.peek().Value) == "SELECT" || strings.ToUpper(p.peek().Value) == "WITH") {
			sub, err := p.parseQuery()
			if err != nil {
				return nil, err
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')' after subquery")
			}
			return &ast.SubqueryExpr{Query: sub}, nil
		}
		e, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		if p.match(lexer.TokComma) {
			// Row value: (a, b, ...).
			values := []ast.Expr{e}
			for {
				next, err := p.parseExpr(0)
				if err != nil {
					return nil, err
				}
				values = append(values, next)
				if !p.match(lexer.TokComma) {
					break
				}
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')'")
			}
			return &ast.RowExpr{Values: values}, nil
		}
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')'")
		}
		return &ast.ParenExpr{Expr: e}, nil
	case lexer.TokQuestion:
		if len(tk.Value) > 1 {
			// Numbered parameter: ?N binds to the Nth argument and advances
			// autoPos so subsequent bare '?' binds to max(autoPos, N)+1.
			n, err := strconv.Atoi(tk.Value[1:])
			if err != nil || n <= 0 {
				return nil, p.wrap(tk, "invalid numbered parameter")
			}
			if n > p.autoPos {
				p.autoPos = n
			}
			return &ast.Param{Index: n}, nil
		}
		p.autoPos++
		return &ast.Param{Index: p.autoPos}, nil
	case lexer.TokNamedParam:
		return &ast.Param{Name: tk.Value}, nil
	}
	return nil, p.wrap(tk, "expected primary expression")
}

// parseOverIfNext checks for OVER (PARTITION BY ... ORDER BY ...) after
// a function call and returns the parsed OverClause, or nil.
func (p *Parser) parseOverIfNext() (*ast.OverClause, error) {
	if !p.matchKeyword("OVER") {
		return nil, nil
	}
	over := &ast.OverClause{}
	// OVER <name> — plain named-window reference (optionally with
	// modifications in parentheses).
	if p.peek().Kind == lexer.TokIdent || p.peek().Kind == lexer.TokKeyword {
		tk := p.consume()
		over.Base = tk.Value
		if p.match(lexer.TokLParen) {
			if err := p.parseOverSpecBody(over); err != nil {
				return nil, err
			}
			if !p.match(lexer.TokRParen) {
				return nil, p.errorf("expected ')' after OVER clause")
			}
		}
		return over, nil
	}
	if !p.match(lexer.TokLParen) {
		return nil, p.errorf("expected '(' or window name after OVER")
	}
	// OVER (name ...) — named base with local modifications. Spec
	// keywords (ORDER, PARTITION, ROWS, ...) are not base names.
	if p.peek().Kind == lexer.TokIdent || (p.peek().Kind == lexer.TokKeyword && !isWindowSpecKeyword(p.peek().UpperValue())) {
		tk := p.consume()
		over.Base = tk.Value
	}
	if err := p.parseOverSpecBody(over); err != nil {
		return nil, err
	}
	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')' after OVER clause")
	}
	return over, nil
}

// isWindowSpecKeyword reports whether the keyword starts a window
// specification component rather than naming a window.
func isWindowSpecKeyword(kw string) bool {
	switch kw {
	case "PARTITION", "ORDER", "ROWS", "RANGE", "GROUPS", "EXCLUDE":
		return true
	}
	return false
}

// parseOverSpecBody parses the inside of a window specification:
// PARTITION BY ... ORDER BY ... <frame> EXCLUDE ...
func (p *Parser) parseOverSpecBody(over *ast.OverClause) error {
	if p.matchKeyword("PARTITION") {
		if !p.matchKeyword("BY") {
			return p.errorf("expected BY after PARTITION")
		}
		for {
			e, err := p.parseExpr(0)
			if err != nil {
				return err
			}
			over.PartitionBy = append(over.PartitionBy, e)
			if !p.match(lexer.TokComma) {
				break
			}
		}
	}
	if p.matchKeyword("ORDER") {
		if !p.matchKeyword("BY") {
			return p.errorf("expected BY after ORDER")
		}
		for {
			ot, err := p.parseOrderTerm()
			if err != nil {
				return err
			}
			over.OrderBy = append(over.OrderBy, ot)
			if !p.match(lexer.TokComma) {
				break
			}
		}
	}
	if p.peek().Kind == lexer.TokKeyword {
		switch p.peek().UpperValue() {
		case "ROWS", "RANGE", "GROUPS":
			frame, err := p.parseWindowFrame()
			if err != nil {
				return err
			}
			over.Frame = frame
		}
	}
	if p.matchKeyword("EXCLUDE") {
		if over.Frame == nil {
			// EXCLUDE applies to the default frame.
			over.Frame = &ast.WindowFrame{Mode: ast.FrameRange,
				Start: ast.FrameBound{Kind: ast.BoundUnboundedPreceding},
				End:   ast.FrameBound{Kind: ast.BoundCurrentRow}}
		}
		switch {
		case p.matchKeyword("NO"):
			if !p.matchKeyword("OTHERS") {
				return p.errorf("expected OTHERS after EXCLUDE NO")
			}
			over.Frame.Exclude = ast.ExcludeNoOthers
		case p.matchKeyword("CURRENT"):
			if !p.matchKeyword("ROW") {
				return p.errorf("expected ROW after EXCLUDE CURRENT")
			}
			over.Frame.Exclude = ast.ExcludeCurrentRow
		case p.matchKeyword("GROUP"):
			over.Frame.Exclude = ast.ExcludeGroup
		case p.matchKeyword("TIES"):
			over.Frame.Exclude = ast.ExcludeTies
		default:
			return p.errorf("expected NO OTHERS, CURRENT ROW, GROUP or TIES after EXCLUDE")
		}
	}
	return nil
}

// parseWindowFrame parses `ROWS|RANGE|GROUPS [BETWEEN <start> AND <end> | <start>]`.
func (p *Parser) parseWindowFrame() (*ast.WindowFrame, error) {
	var mode ast.FrameMode
	switch p.peek().UpperValue() {
	case "ROWS":
		mode = ast.FrameRows
	case "RANGE":
		mode = ast.FrameRange
	case "GROUPS":
		mode = ast.FrameGroups
	}
	p.consume()
	frame := &ast.WindowFrame{Mode: mode}
	if p.matchKeyword("BETWEEN") {
		start, err := p.parseFrameBound()
		if err != nil {
			return nil, err
		}
		if !p.matchKeyword("AND") {
			return nil, p.errorf("expected AND in frame BETWEEN")
		}
		end, err := p.parseFrameBound()
		if err != nil {
			return nil, err
		}
		frame.Start = start
		frame.End = end
		return frame, nil
	}
	// Single-bound form: `ROWS 1 PRECEDING` == BETWEEN 1 PRECEDING AND CURRENT ROW.
	start, err := p.parseFrameBound()
	if err != nil {
		return nil, err
	}
	frame.Start = start
	frame.End = ast.FrameBound{Kind: ast.BoundCurrentRow}
	return frame, nil
}

func (p *Parser) parseFrameBound() (ast.FrameBound, error) {
	if p.matchKeyword("UNBOUNDED") {
		if p.matchKeyword("PRECEDING") {
			return ast.FrameBound{Kind: ast.BoundUnboundedPreceding}, nil
		}
		if p.matchKeyword("FOLLOWING") {
			return ast.FrameBound{Kind: ast.BoundUnboundedFollowing}, nil
		}
		return ast.FrameBound{}, p.errorf("expected PRECEDING or FOLLOWING after UNBOUNDED")
	}
	if p.matchKeyword("CURRENT") {
		if !p.matchKeyword("ROW") {
			return ast.FrameBound{}, p.errorf("expected ROW after CURRENT")
		}
		return ast.FrameBound{Kind: ast.BoundCurrentRow}, nil
	}
	e, err := p.parseExpr(0)
	if err != nil {
		return ast.FrameBound{}, err
	}
	if p.matchKeyword("PRECEDING") {
		return ast.FrameBound{Kind: ast.BoundNPreceding, N: e}, nil
	}
	if p.matchKeyword("FOLLOWING") {
		return ast.FrameBound{Kind: ast.BoundNFollowing, N: e}, nil
	}
	return ast.FrameBound{}, p.errorf("expected PRECEDING or FOLLOWING after frame offset")
}

// parseCaseExpr parses CASE expressions:
//
//	Search CASE:  CASE WHEN cond THEN val ... [ELSE def] END
//	Simple CASE:  CASE expr WHEN val THEN res ... [ELSE def] END
//
// CASE is already consumed by parsePrimary.
func (p *Parser) parseCaseExpr() (ast.Expr, error) {
	// Peek: if the next token is WHEN, it's a Search CASE.
	if p.peek().Kind == lexer.TokKeyword && p.peek().UpperValue() == "WHEN" {
		return p.parseSearchCase()
	}
	// Simple CASE: CASE expr WHEN val THEN res ... [ELSE def] END
	caseExpr, err := p.parseExpr(0)
	if err != nil {
		return nil, err
	}
	ce := &ast.CaseExpr{CaseExpr: caseExpr}
	for p.matchKeyword("WHEN") {
		when, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		if !p.matchKeyword("THEN") {
			return nil, p.errorf("expected THEN after WHEN")
		}
		then, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		ce.Whens = append(ce.Whens, ast.CaseWhen{When: when, Then: then})
	}
	if p.matchKeyword("ELSE") {
		elseExpr, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		ce.Else = elseExpr
	}
	if !p.matchKeyword("END") {
		return nil, p.errorf("expected END")
	}
	return ce, nil
}

func (p *Parser) parseSearchCase() (ast.Expr, error) {
	ce := &ast.CaseExpr{}
	for p.matchKeyword("WHEN") {
		when, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		if !p.matchKeyword("THEN") {
			return nil, p.errorf("expected THEN after WHEN")
		}
		then, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		ce.Whens = append(ce.Whens, ast.CaseWhen{When: when, Then: then})
	}
	if p.matchKeyword("ELSE") {
		elseExpr, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		ce.Else = elseExpr
	}
	if !p.matchKeyword("END") {
		return nil, p.errorf("expected END")
	}
	return ce, nil
}

// parseFuncPostClauses parses optional FILTER (WHERE ...) and OVER (...)
// suffixes on a function call without letting a missing second OVER overwrite
// an already-parsed OVER clause.
func (p *Parser) parseFuncPostClauses(fc *ast.FuncCall) error {
	if over, err := p.parseOverIfNext(); err != nil {
		return err
	} else if over != nil {
		fc.Over = over
	}
	if p.matchKeyword("FILTER") {
		if !p.match(lexer.TokLParen) {
			return p.errorf("expected '(' after FILTER")
		}
		if !p.matchKeyword("WHERE") {
			return p.errorf("expected WHERE in FILTER clause")
		}
		filterExpr, err := p.parseExpr(0)
		if err != nil {
			return err
		}
		if !p.match(lexer.TokRParen) {
			return p.errorf("expected ')' after FILTER clause")
		}
		fc.Filter = filterExpr
		if fc.Over == nil {
			if over, err := p.parseOverIfNext(); err != nil {
				return err
			} else if over != nil {
				fc.Over = over
			}
		}
	}
	return nil
}

// parseFuncCallAfterIdent parses NAME( [DISTINCT] expr [, expr]* | * ).
// Caller has already consumed the leading IDENT and the next token is
// guaranteed to be '('.
func (p *Parser) parseFuncCallAfterIdent(name lexer.Token) (ast.Expr, error) {
	if !p.match(lexer.TokLParen) {
		return nil, p.errorf("expected '(' after function name")
	}
	fc := &ast.FuncCall{Name: strings.ToUpper(name.Value)}
	// `f()` -- empty arglist.
	if p.match(lexer.TokRParen) {
		if err := p.parseFuncPostClauses(fc); err != nil {
			return nil, err
		}
		return fc, nil
	}
	// `f(*)` -- only valid for COUNT(*) (analyzer rejects others).
	if p.peek().Kind == lexer.TokStar {
		p.consume()
		fc.Star = true
		if !p.match(lexer.TokRParen) {
			return nil, p.errorf("expected ')' after '*'")
		}
		if err := p.parseFuncPostClauses(fc); err != nil {
			return nil, err
		}
		return fc, nil
	}
	if p.matchKeyword("DISTINCT") {
		fc.Distinct = true
	} else {
		p.matchKeyword("ALL")
	}
	for {
		e, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		fc.Args = append(fc.Args, e)
		if !p.match(lexer.TokComma) {
			break
		}
	}
	// ORDER BY inside the aggregate call (e.g. group_concat(x ORDER BY y)).
	if p.matchKeyword("ORDER") {
		if !p.matchKeyword("BY") {
			return nil, p.errorf("expected BY after ORDER")
		}
		for {
			ot, err := p.parseOrderTerm()
			if err != nil {
				return nil, err
			}
			fc.OrderBy = append(fc.OrderBy, ot)
			if !p.match(lexer.TokComma) {
				break
			}
		}
	}
	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')'")
	}
	if err := p.parseFuncPostClauses(fc); err != nil {
		return nil, err
	}
	return fc, nil
}

// parseColumnRefAfterIdent handles bare ident, table.col, schema.table.col.
func (p *Parser) parseColumnRefAfterIdent(first lexer.Token) (ast.Expr, error) {
	col := &ast.ColumnRef{Column: first.Value}
	if p.peek().Kind == lexer.TokDot {
		p.consume()
		next := p.consume()
		if next.Kind == lexer.TokStar {
			// table.* not supported in (no joins) -- but we can keep a
			// parse-only placeholder via empty Column.
			col.Table = first.Value
			col.Column = "*"
			return col, nil
		}
		if next.Kind != lexer.TokIdent && next.Kind != lexer.TokKeyword {
			return nil, p.errorf("expected column name after '.'")
		}
		col.Table = first.Value
		col.Column = next.Value
		// schema.table.col?
		if p.peek().Kind == lexer.TokDot {
			p.consume()
			n2 := p.consume()
			if n2.Kind != lexer.TokIdent && n2.Kind != lexer.TokKeyword {
				return nil, p.errorf("expected column name after '.'")
			}
			col.Schema = first.Value
			col.Table = next.Value
			col.Column = n2.Value
		}
	}
	return col, nil
}

// legacyInTableQuery builds "SELECT * FROM table" for the legacy
// SQLite `expr IN table-name` form.
func legacyInTableQuery(table *ast.TableRef) *ast.SelectStmt {
	return &ast.SelectStmt{
		Cols: []ast.ResultCol{{Star: true}},
		From: table,
	}
}

// parseInList handles "( expr [, expr]* )" after IN.
func (p *Parser) parseInListRest() ([]ast.Expr, error) {
	if p.match(lexer.TokRParen) {
		return nil, nil
	}
	var vals []ast.Expr
	for {
		e, err := p.parseExpr(0)
		if err != nil {
			return nil, err
		}
		vals = append(vals, e)
		if !p.match(lexer.TokComma) {
			break
		}
	}
	if !p.match(lexer.TokRParen) {
		return nil, p.errorf("expected ')'")
	}
	return vals, nil
}

// infixBP returns the binding power of an infix operator at tk, or bpNone
// if tk isn't an infix.
func infixBP(tk lexer.Token) int {
	if tk.Kind == lexer.TokKeyword {
		switch tk.UpperValue() {
		case "OR":
			return bpOr
		case "AND":
			return bpAnd
		case "IS", "IN", "LIKE", "GLOB", "BETWEEN", "MATCH", "NOT":
			return bpEqual
		}
		return bpNone
	}
	switch tk.Kind {
	case lexer.TokEQ, lexer.TokNE:
		return bpEqual
	case lexer.TokLT, lexer.TokLE, lexer.TokGT, lexer.TokGE:
		return bpCompare
	case lexer.TokAmpersand, lexer.TokPipe, lexer.TokLShift, lexer.TokRShift:
		return bpBit
	case lexer.TokPlus, lexer.TokMinus:
		return bpAdd
	case lexer.TokStar, lexer.TokSlash, lexer.TokPercent:
		return bpMul
	case lexer.TokArrow, lexer.TokArrowText, lexer.TokPipePipe:
		return bpConcat
	}
	return bpNone
}

// matches on kind and we need to distinguish -> and ->>.

// operatorString maps a symbolic operator token to its canonical string.
// Returns "" for non-operator tokens.
func operatorString(tk lexer.Token) string {
	switch tk.Kind {
	case lexer.TokEQ:
		return "="
	case lexer.TokNE:
		return "<>"
	case lexer.TokLT:
		return "<"
	case lexer.TokLE:
		return "<="
	case lexer.TokGT:
		return ">"
	case lexer.TokGE:
		return ">="
	case lexer.TokPlus:
		return "+"
	case lexer.TokMinus:
		return "-"
	case lexer.TokStar:
		return "*"
	case lexer.TokSlash:
		return "/"
	case lexer.TokPercent:
		return "%"
	case lexer.TokAmpersand:
		return "&"
	case lexer.TokPipe:
		return "|"
	case lexer.TokLShift:
		return "<<"
	case lexer.TokRShift:
		return ">>"
	case lexer.TokArrow:
		return "->"
	case lexer.TokArrowText:
		return "->>"
	case lexer.TokPipePipe:
		return "||"
	}
	return ""
}

// ---- helpers ------------------------------------------------------------

// parseAttach handles `ATTACH [DATABASE] 'path' AS name`.
func (p *Parser) parseAttach() (ast.Stmt, error) {
	p.consume()                // ATTACH keyword consumed by caller via parseStmt dispatch
	p.matchKeyword("DATABASE") // optional
	pathTk := p.consume()
	if pathTk.Kind != lexer.TokString {
		return nil, p.errorf("expected string literal for database path")
	}
	if !p.matchKeyword("AS") {
		return nil, p.errorf("expected AS after database path")
	}
	nameTk := p.consume()
	if nameTk.Kind != lexer.TokIdent && nameTk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected identifier for database name")
	}
	return &ast.AttachStmt{Path: pathTk.Value, Name: nameTk.Value}, nil
}

// parseDetach handles `DETACH [DATABASE] name`.
func (p *Parser) parseDetach() (ast.Stmt, error) {
	p.consume()                // DETACH keyword consumed by caller via parseStmt dispatch
	p.matchKeyword("DATABASE") // optional
	nameTk := p.consume()
	if nameTk.Kind != lexer.TokIdent && nameTk.Kind != lexer.TokKeyword {
		return nil, p.errorf("expected identifier for database name")
	}
	return &ast.DetachStmt{Name: nameTk.Value}, nil
}

func (p *Parser) peek() lexer.Token {
	if len(p.pushed) > 0 {
		return p.pushed[len(p.pushed)-1]
	}
	return p.l.Peek()
}
func (p *Parser) consume() lexer.Token {
	if len(p.pushed) > 0 {
		tk := p.pushed[len(p.pushed)-1]
		p.pushed = p.pushed[:len(p.pushed)-1]
		return tk
	}
	return p.l.Next()
}
func (p *Parser) pushBack(tk lexer.Token) {
	p.pushed = append(p.pushed, tk)
}
func (p *Parser) match(k lexer.Kind) bool {
	if p.peek().Kind == k {
		p.consume()
		return true
	}
	return false
}
func (p *Parser) matchKeyword(upper string) bool {
	tk := p.peek()
	if tk.Kind == lexer.TokKeyword && tk.UpperValue() == upper {
		p.consume()
		return true
	}
	return false
}
func (p *Parser) errorf(format string, args ...any) error {
	tk := p.peek()
	return &Error{
		Msg:    fmt.Sprintf(format, args...),
		Line:   tk.Line,
		Column: tk.Column,
		Token:  tk,
	}
}
func (p *Parser) wrap(tk lexer.Token, msg string) error {
	return &Error{Msg: msg, Line: tk.Line, Column: tk.Column, Token: tk}
}

// sourceSlice returns p.src[start:end], clamped to bounds. Used to extract
// the canonical SQL text of a sub-statement (e.g. the original CREATE
// TABLE so we can store it in sqlite_schema.sql).
func (p *Parser) sourceSlice(start, end int) string {
	if start < 0 {
		start = 0
	}
	if end > len(p.src) {
		end = len(p.src)
	}
	if start >= end {
		return ""
	}
	return p.src[start:end]
}

// hexDecode converts an even-length hex string into raw bytes.
func hexDecode(s string) (string, error) {
	if len(s)%2 != 0 {
		return "", fmt.Errorf("odd hex length")
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		hi, err := hexByte(s[2*i])
		if err != nil {
			return "", err
		}
		lo, err := hexByte(s[2*i+1])
		if err != nil {
			return "", err
		}
		out[i] = (hi << 4) | lo
	}
	return string(out), nil
}

func hexByte(c byte) (byte, error) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', nil
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, nil
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, nil
	}
	return 0, fmt.Errorf("non-hex digit")
}

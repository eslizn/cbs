// Package ast defines the SQL abstract-syntax tree types produced by the
// parser and consumed by the analyzer / planner / executor.
//
// Covers the full SQLite-flavored SQL surface: SELECT (with joins,
// subqueries, aggregates, CTEs, window functions), INSERT, UPDATE,
// DELETE, CREATE/DROP/ALTER TABLE, CREATE/DROP INDEX/VIEW/TRIGGER.
package ast

import "strings"

// Stmt is the top-level kind for a parsed statement.
type Stmt interface{ stmtNode() }

// SelectStmt represents a SELECT.
type SelectStmt struct {
	WindowDefs []WindowDef // WINDOW name AS (...) definitions
	Distinct   bool
	Cols       []ResultCol
	From       FromItem // nil for "SELECT 1" with no FROM
	Where      Expr
	GroupBy    []Expr // GROUP BY expression list (column refs typically)
	Having     Expr   // HAVING <expr>; only meaningful when GroupBy is set or Cols contain aggregates
	OrderBy    []OrderTerm
	Limit      Expr
	Offset     Expr
	With       *WithClause // CTE definitions (nil for plain SELECT)
}

func (*SelectStmt) stmtNode() {}

// WithClause is the optional `WITH name [(cols)] AS (SELECT ...), ...` prefix.
// supports non-recursive CTEs; adds recursive CTEs via Recursive bool.
type WithClause struct {
	CTEs      []CTE
	Recursive bool // true when WITH RECURSIVE
}

// CTE is one common-table-expression definition.
type CTE struct {
	Name           string
	Columns        []string // optional explicit column aliases; empty means use subquery output names
	Query          Query    // anchor SELECT; for recursive CTEs this is the non-recursive branch
	RecursiveQuery Query    // recursive branch (non-nil for WITH RECURSIVE ... UNION ALL)
	RecursiveAll   bool     // recursion uses UNION ALL (queue) vs UNION (distinct)
}

// FromItem is either a base TableRef or a JoinExpr, forming a tree that
// represents JOIN chains.
type FromItem interface{ fromItem() }

// JoinType tags an ast.JoinExpr.
type JoinType uint8

const (
	// JoinInner corresponds to `[INNER] JOIN`.
	JoinInner JoinType = iota
	// JoinLeft corresponds to `LEFT [OUTER] JOIN`.
	JoinLeft
	// JoinRight corresponds to `RIGHT [OUTER] JOIN`. Internally
	// the planner swaps left/right and treats it as a LEFT JOIN.
	JoinRight
	// JoinFull corresponds to `FULL [OUTER] JOIN`. The exec
	// layer buffers right rows and tracks which ones matched during the
	// left-side pass, then emits unmatched right rows with nullLeft.
	JoinFull
)

// JoinExpr is one node in the FROM clause tree. keeps the tree
// left-associative (chain `t1 JOIN t2 ON _ JOIN t3 ON _` becomes
// `Join(Join(t1,t2,A), t3, B)`), and only allows base tables on the RHS.
//
// Exactly one of On, Using, or Natural is set after parsing:
//   - `... ON <expr>`     → On carries the raw predicate.
//   - `... USING (c1..)`  → Using carries the column list.
//   - `NATURAL JOIN`      → Natural=true; analyzer computes common columns.
type JoinExpr struct {
	Left    FromItem // recursive; may itself be *JoinExpr
	Type    JoinType
	Right   FromItem // table ref, subquery, or parenthesized join tree
	On      Expr     // set when the source used ON <expr>
	Using   []string // set when the source used USING (c1, c2, ...)
	Natural bool     // true when NATURAL JOIN
}

func (*JoinExpr) fromItem() {}

// SubqueryRef is a FROM-clause subquery: `(SELECT ...) AS alias`.
type SubqueryRef struct {
	Query Query
	Alias string
}

func (*SubqueryRef) fromItem() {}

// ValuesRef is a FROM-clause VALUES list: `(VALUES (1,2), (3,4)) [AS alias]`.
// SQLite names the columns column1, column2, ... and rejects references to
// outer query columns inside the value expressions.
type ValuesRef struct {
	Rows  [][]Expr
	Alias string
}

func (*ValuesRef) fromItem() {}

// SubqueryExpr is a scalar subquery in an expression context:
// `SELECT (SELECT MAX(x) FROM t2) FROM t1`.
type SubqueryExpr struct {
	Query    Query
	Analyzed any // *analyzer.Analyzed; filled in by plan builder
	Eval     any // exec.Eval; pre-compiled by plan builder (avoids circular import)
}

func (*SubqueryExpr) exprNode() {}

// ExistsExpr represents `[NOT] EXISTS (SELECT ...)`.
// SQLite semantics: EXISTS returns 1 if the subquery returns one or more
// rows, 0 if it returns zero rows. NULL rows count as "a row" (so EXISTS
// never returns NULL — only 0 or 1). NOT EXISTS inverts.
type ExistsExpr struct {
	Query    Query
	Not      bool
	Analyzed any // *analyzer.Analyzed; filled in by plan builder
	Eval     any // exec.Eval; pre-compiled by plan builder (avoids circular import)
}

func (*ExistsExpr) exprNode() {}

// ParenJoinRef is a parenthesized join tree used as a FROM operand,
// optionally with an alias.
type ParenJoinRef struct {
	Inner FromItem
	Alias string
}

func (*ParenJoinRef) fromItem() {}

// CollateExpr is `expr COLLATE name`: it overrides the collation used
// when expr participates in a comparison.
type CollateExpr struct {
	Expr Expr
	Name string
}

func (*CollateExpr) exprNode() {}

// RowExpr is a parenthesised list of expressions used in row-value
// comparisons: (a, b) = (1, 'x').
type RowExpr struct {
	Values []Expr
}

func (*RowExpr) exprNode() {}

// InSubqueryExpr represents `expr [NOT] IN (SELECT ...)`.
// SQLite semantics: IN returns 1 if expr matches at least one subquery row,
// 0 if no match, NULL if no match and at least one subquery row contains NULL.
type InSubqueryExpr struct {
	Expr     Expr
	Query    Query
	Not      bool
	Analyzed any // *analyzer.Analyzed; filled in by plan builder
	Eval     any // exec.Eval; pre-compiled by plan builder
}

func (*InSubqueryExpr) exprNode() {}

// CaseWhen is one branch of a CASE expression.
type CaseWhen struct {
	When Expr
	Then Expr
}

// CaseExpr represents `CASE WHEN cond THEN val ... [ELSE def] END`.
type CaseExpr struct {
	CaseExpr Expr // non-nil for Simple CASE: CASE expr WHEN val THEN ...
	Whens    []CaseWhen
	Else     Expr // nil means ELSE NULL
}

func (*CaseExpr) exprNode() {}

// InsertStmt represents an INSERT.
//
// Supported forms:
//
//	INSERT INTO t (col1, col2, ...) VALUES (e11, e12, ...), (e21, ...);
//	INSERT INTO t VALUES (e1, e2, ...);
//
// INSERT INTO t SELECT ... form — Rows is nil and Select is non-nil.
//
// Cols can be empty; in that case the analyzer fills in the table's full
// declared column list.
type InsertStmt struct {
	Table          *TableRef
	Cols           []string
	Rows           [][]Expr      // each inner slice is one row's expressions, len == len(Cols)
	DefaultValues  bool          // INSERT INTO t DEFAULT VALUES
	Select         Query         // INSERT ... SELECT form; non-nil means Rows is nil
	Upsert         *UpsertClause // ON CONFLICT ... DO UPDATE
	Returning      []ResultCol   // RETURNING clause
	ConflictAction string        // INSERT OR REPLACE / ROLLBACK / ABORT / FAIL / IGNORE / REPLACE INTO
	With           *WithClause   // WITH ... prefix
}

func (*InsertStmt) stmtNode() {}

// UpdateStmt represents an UPDATE.
//
//	UPDATE t SET col = expr [, col = expr]* [WHERE cond]
type UpdateStmt struct {
	Table          *TableRef
	Sets           []UpdateSet
	From           FromItem // UPDATE ... FROM (SQLite 3.33+); nil otherwise
	Where          Expr
	OrderBy        []OrderTerm
	Limit          *LimitClause
	Returning      []ResultCol // RETURNING clause
	ConflictAction string      // UPDATE OR REPLACE / ROLLBACK / ABORT / FAIL / IGNORE
	With           *WithClause // WITH ... prefix
}

func (*UpdateStmt) stmtNode() {}

// UpdateSet is one column assignment.
type UpdateSet struct {
	Column string
	Value  Expr
}

// DeleteStmt represents a DELETE.
//
//	DELETE FROM t [WHERE cond] [ORDER BY ...] [LIMIT n]
type DeleteStmt struct {
	Table     *TableRef
	Where     Expr
	OrderBy   []OrderTerm
	Limit     *LimitClause
	Returning []ResultCol // RETURNING clause (no-op)
	With      *WithClause // WITH ... prefix
}

func (*DeleteStmt) stmtNode() {}

// LimitClause is the value of a LIMIT clause.
type LimitClause struct {
	N Expr
}

// CreateTableStmt represents a CREATE TABLE.
type CreateTableStmt struct {
	Name         string
	IfNotExists  bool
	Temp         bool // CREATE TEMP TABLE
	Cols         []ColumnDef
	Constraints  []TableConstraint // table-level constraints (PRIMARY KEY, UNIQUE, CHECK, FOREIGN KEY)
	AsSelect     Query             // CREATE TABLE ... AS SELECT (CTAS)
	WithoutRowid bool              // WITHOUT ROWID
	Strict       bool              // STRICT
	SQL          string            // Original SQL text, used to populate sqlite_schema.sql
}

// CreateVirtualTableStmt represents CREATE VIRTUAL TABLE.
//
//	CREATE VIRTUAL TABLE name USING module(args)
type CreateVirtualTableStmt struct {
	Name   string
	Module string
	Args   []string
}

func (*CreateVirtualTableStmt) stmtNode() {}

// MatchExpr represents a MATCH expression (used by FTS virtual tables).
//
//	e MATCH pattern
type MatchExpr struct {
	Expr    Expr
	Pattern Expr
}

func (*MatchExpr) exprNode() {}

// FKAction represents ON DELETE / ON UPDATE actions for foreign keys.
type FKAction uint8

const (
	FKNone       FKAction = iota // no action specified
	FKSetNull                    // SET NULL
	FKSetDefault                 // SET DEFAULT
	FKCascade                    // CASCADE
	FKRestrict                   // RESTRICT
	FKNoAction                   // NO ACTION
)

// TableConstraint is a table-level constraint in CREATE TABLE.
type TableConstraint struct {
	Name              string     // optional CONSTRAINT name
	Type              string     // "PRIMARY KEY", "UNIQUE", "CHECK", "FOREIGN KEY"
	Cols              []string   // column names for PRIMARY KEY / UNIQUE / FOREIGN KEY
	Keys              []IndexKey // ordered/collated PRIMARY KEY or UNIQUE terms
	Expr              Expr       // expression for CHECK
	Conflict          string     // ON CONFLICT action
	RefTbl            string     // referenced table for FOREIGN KEY
	RefCols           []string   // referenced columns for FOREIGN KEY
	Match             string     // MATCH name
	Deferrable        bool
	InitiallyDeferred bool
	OnDelete          FKAction // ON DELETE action for FOREIGN KEY
	OnUpdate          FKAction // ON UPDATE action for FOREIGN KEY
}

func (*CreateTableStmt) stmtNode() {}

// ColumnDef is one column declaration in CREATE TABLE.
type ColumnDef struct {
	Name               string
	Type               string // declared type stem; "" means no type → BLOB affinity
	Default            Expr   // DEFAULT value expression (nil means no default)
	Collation          string // column COLLATE name; empty means BINARY
	PrimaryKey         bool
	PrimaryKeyDesc     bool
	PrimaryKeyConflict string
	NotNull            bool
	NotNullConflict    string
	Unique             bool // true if column-level UNIQUE constraint is present
	UniqueConflict     string
	Check              Expr
	CheckName          string // CONSTRAINT name for a column-level CHECK
	ConstraintName     string // pending CONSTRAINT name for the next constraint
	AutoIncrement      bool   // true if AUTOINCREMENT constraint is present
	Generated          Expr   // GENERATED ALWAYS AS (expr); nil if not present
	GeneratedStored    bool
	RefTbl             string   // referenced table for column-level REFERENCES
	RefCols            []string // referenced columns for column-level REFERENCES
	Match              string
	Deferrable         bool
	InitiallyDeferred  bool
	OnDelete           FKAction // ON DELETE action for column-level FK
	OnUpdate           FKAction // ON UPDATE action for column-level FK

	// Raw is the original SQL text of the column definition, captured by the
	// parser when the definition is parsed standalone (ALTER TABLE ADD
	// COLUMN). It preserves DEFAULT/CHECK/COLLATE/REFERENCES clauses exactly
	// for sqlite_schema round-tripping.
	Raw string
}

// DropTableStmt represents a DROP TABLE.
type DropTableStmt struct {
	Name     string
	IfExists bool
}

func (*DropTableStmt) stmtNode() {}

// DropIndexStmt represents DROP INDEX [IF EXISTS] name.
type DropIndexStmt struct {
	Name     string
	IfExists bool
}

func (*DropIndexStmt) stmtNode() {}

// DropViewStmt represents DROP VIEW [IF EXISTS] name.
type DropViewStmt struct {
	Name     string
	IfExists bool
}

func (*DropViewStmt) stmtNode() {}

// DropTriggerStmt represents DROP TRIGGER [IF EXISTS] name.
type DropTriggerStmt struct {
	Name     string
	IfExists bool
}

func (*DropTriggerStmt) stmtNode() {}

// AlterTableAction selects the ALTER TABLE sub-command.
type AlterTableAction uint8

const (
	AlterRenameTo       AlterTableAction = iota // RENAME TO new_name
	AlterAddColumn                              // ADD [COLUMN] col type
	AlterDropColumn                             // DROP [COLUMN] col_name
	AlterRenameColumn                           // RENAME [COLUMN] old TO new
	AlterAddConstraint                          // ADD [CONSTRAINT name] CHECK(expr) [ON CONFLICT action]
	AlterDropConstraint                         // DROP CONSTRAINT name
	AlterSetNotNull                             // ALTER [COLUMN] col SET NOT NULL [ON CONFLICT action]
	AlterDropNotNull                            // ALTER [COLUMN] col DROP NOT NULL
)

// AlterTableStmt represents ALTER TABLE. Supported actions:
//   - RENAME TO new_name
//   - ADD [COLUMN] col_name [col_type]
//   - RENAME [COLUMN] old_col TO new_col
//   - DROP [COLUMN] col_name
//   - ADD [CONSTRAINT name] CHECK(expr) [ON CONFLICT action] (SQLite 3.53/3.55)
//   - DROP CONSTRAINT name                                   (SQLite 3.53)
//   - ALTER [COLUMN] col SET NOT NULL [ON CONFLICT action]   (SQLite 3.55)
//   - ALTER [COLUMN] col DROP NOT NULL                       (SQLite 3.55)
type AlterTableStmt struct {
	Name   string // existing table name
	Action AlterTableAction

	// For RENAME TO:
	NewName string

	// For ADD COLUMN:
	NewCol *ColumnDef // column name + type

	// For RENAME COLUMN:
	RenameCol    string // old column name
	RenameNewCol string // new column name

	// For ADD CONSTRAINT / DROP CONSTRAINT:
	ConstraintName string // constraint name (empty for anonymous ADD CHECK)
	CheckExpr      Expr   // CHECK expression for ADD CONSTRAINT
	CheckRaw       string // raw CHECK expression text for sqlite_schema

	// For ALTER [COLUMN] SET/DROP NOT NULL and ADD [CONSTRAINT] CHECK:
	AlterCol string // target column name
	Conflict string // optional ON CONFLICT action
}

func (*AlterTableStmt) stmtNode() {}

// CreateViewStmt represents CREATE VIEW.
type CreateViewStmt struct {
	Name        string
	IfNotExists bool
	Temp        bool // TEMP view: connection-scoped, never persisted
	Columns     []string
	Query       Query  // the SELECT (or compound) defining the view
	SQL         string // original CREATE VIEW SQL text for sqlite_schema
}

func (*CreateViewStmt) stmtNode() {}

// TriggerTiming selects when a trigger fires relative to the DML.
type TriggerTiming uint8

const (
	TriggerBefore    TriggerTiming = iota // BEFORE
	TriggerAfter                          // AFTER
	TriggerInsteadOf                      // INSTEAD OF (views only)
)

// TriggerEvent selects the DML event that fires the trigger.
type TriggerEvent uint8

const (
	TriggerInsert TriggerEvent = iota
	TriggerUpdate
	TriggerDelete
)

// CreateTriggerStmt represents CREATE TRIGGER with the full SQLite surface:
// BEFORE/AFTER/INSTEAD OF, INSERT/UPDATE [OF cols]/DELETE, WHEN, and
// multi-statement bodies.
type CreateTriggerStmt struct {
	Name        string
	IfNotExists bool
	Timing      TriggerTiming
	Event       TriggerEvent
	Table       string   // target table or view
	UpdateCols  []string // UPDATE OF column list (empty = all columns)
	When        Expr     // WHEN clause; nil = unconditional
	Bodies      []Stmt   // trigger program statements
	SQL         string   // original SQL text for sqlite_schema round-trip
}

func (*CreateTriggerStmt) stmtNode() {}

// UnionStmt represents a compound SELECT: `a UNION b INTERSECT c`.
// All compound operators have equal precedence and the chain is
// left-associative: the top node's Left is the previous compound (nil for
// the first member) and Right is this node's SELECT member; Op is the
// operator joining them ("" on the first member). Compound-level
// ORDER BY / LIMIT / OFFSET and the WITH clause live on the top node.
type UnionStmt struct {
	Left    *UnionStmt
	Right   *SelectStmt
	Op      string // "UNION", "INTERSECT", "EXCEPT"; "" on the first member
	All     bool   // UNION ALL
	OrderBy []OrderTerm
	Limit   Expr
	Offset  Expr
	With    *WithClause // WITH [RECURSIVE] applying to the whole compound
}

func (*UnionStmt) stmtNode() {}

// Query is a query expression: a plain SELECT or a compound SELECT.
// Subquery / CTE fields use it so compounds can appear anywhere a query
// can (FROM operands, IN/EXISTS subqueries, CTE bodies).
type Query interface{ stmtNode() }

// Members flattens the left-associative chain into the SELECT members in
// evaluation order. ops[i] is the operator joining member i to member
// i+1 ("UNION", "UNION ALL", "INTERSECT" or "EXCEPT"); len(ops) ==
// len(members)-1.
func (u *UnionStmt) Members() (members []*SelectStmt, ops []string) {
	var chain []*UnionStmt
	for cur := u; cur != nil; cur = cur.Left {
		chain = append(chain, cur)
	}
	// chain is top-first: chain[len-1] is the first member's wrapper.
	n := len(chain)
	for j := 0; j < n; j++ {
		members = append(members, chain[n-1-j].Right)
		if j < n-1 {
			// The operator joining member j to member j+1 lives on the
			// node chain[n-2-j]; "UNION ALL" is spelled out so callers
			// see the ALL flag.
			op := chain[n-2-j].Op
			if op == "UNION" && chain[n-2-j].All {
				op = "UNION ALL"
			}
			ops = append(ops, op)
		}
	}
	return members, ops
}

// TrimFirstMember returns the compound of all members except the first,
// preserving the chain and the top node's terminal clauses. Used to split
// a recursive CTE body into anchor + recursive term.
func (u *UnionStmt) TrimFirstMember() *UnionStmt {
	_, ops := u.Members()
	if len(ops) == 0 {
		return nil
	}
	var chain []*UnionStmt
	for cur := u; cur != nil; cur = cur.Left {
		chain = append(chain, cur)
	}
	// chain[len-1] holds the first member; rebuild from chain[len-2] down.
	var rest *UnionStmt
	for i := len(chain) - 2; i >= 0; i-- {
		rest = &UnionStmt{Left: rest, Right: chain[i].Right, Op: chain[i].Op, All: chain[i].All}
	}
	rest.OrderBy = u.OrderBy
	rest.Limit = u.Limit
	rest.Offset = u.Offset
	return rest
}

// SplitRecursiveCTE splits u at the first member (index >= 1) that references
// cteName in its FROM clause when joined by UNION or UNION ALL. Leading
// non-self-referencing members form the anchor (either a single *SelectStmt or
// a *UnionStmt), and trailing members form the recursive *UnionStmt (carrying
// u's terminal OrderBy/Limit/Offset). If no trailing member references cteName
// (or member 0 already references cteName, or the split operator is INTERSECT/
// EXCEPT), ok is false.
func (u *UnionStmt) SplitRecursiveCTE(cteName string) (anchor Query, rest *UnionStmt, all bool, ok bool) {
	members, ops := u.Members()
	if len(ops) == 0 || selectRefsTable(members[0], cteName) {
		return nil, nil, false, false
	}
	splitIdx := -1
	for i := 1; i < len(members); i++ {
		if selectRefsTable(members[i], cteName) {
			splitIdx = i
			break
		}
	}
	if splitIdx < 1 {
		return nil, nil, false, false
	}
	op := ops[splitIdx-1]
	if op != "UNION" && op != "UNION ALL" {
		return nil, nil, false, false
	}
	if splitIdx == 1 {
		anchor = members[0]
	} else {
		var anc *UnionStmt
		for i := 0; i < splitIdx; i++ {
			var mOp string
			var mAll bool
			if i > 0 {
				mOp = ops[i-1]
				if mOp == "UNION ALL" {
					mOp = "UNION"
					mAll = true
				}
			}
			anc = &UnionStmt{Left: anc, Right: members[i], Op: mOp, All: mAll}
		}
		anchor = anc
	}
	for i := splitIdx; i < len(members); i++ {
		var mOp string
		var mAll bool
		if i > splitIdx {
			mOp = ops[i-1]
			if mOp == "UNION ALL" {
				mOp = "UNION"
				mAll = true
			}
		}
		rest = &UnionStmt{Left: rest, Right: members[i], Op: mOp, All: mAll}
	}
	rest.OrderBy = u.OrderBy
	rest.Limit = u.Limit
	rest.Offset = u.Offset
	return anchor, rest, op == "UNION ALL", true
}

func selectRefsTable(s *SelectStmt, name string) bool {
	if s == nil || s.From == nil {
		return false
	}
	return fromRefsTable(s.From, name)
}

func fromRefsTable(fi FromItem, name string) bool {
	switch v := fi.(type) {
	case *TableRef:
		return v.Schema == "" && strings.EqualFold(v.Name, name)
	case *ParenJoinRef:
		return fromRefsTable(v.Inner, name)
	case *JoinExpr:
		return fromRefsTable(v.Left, name) || fromRefsTable(v.Right, name)
	case *SubqueryRef:
		switch q := v.Query.(type) {
		case *SelectStmt:
			return selectRefsTable(q, name)
		case *UnionStmt:
			ms, _ := q.Members()
			for _, m := range ms {
				if selectRefsTable(m, name) {
					return true
				}
			}
		}
	}
	return false
}

// IndexKey is one key expression in a CREATE INDEX statement.
type IndexKey struct {
	Column  string // simple column name (empty when Expr is set)
	Expr    Expr   // expression index (nil for simple column indexes)
	Collate string // COLLATE clause
	Desc    bool   // DESC order
}

// CreateIndexStmt represents CREATE [UNIQUE] INDEX. Keys holds the
// parsed key expressions (column refs or expression indexes); Columns
// is a backward-compatible view of simple column names.
type CreateIndexStmt struct {
	Name        string
	Table       string
	Columns     []string   // simple column names (backward compat)
	Keys        []IndexKey // key expressions (including expression indexes)
	Unique      bool
	IfNotExists bool
	Where       Expr
	SQL         string
}

func (*CreateIndexStmt) stmtNode() {}

// ResultCol is one entry in the SELECT projection list.
type ResultCol struct {
	Star  bool   // SELECT *
	Expr  Expr   // nil iff Star
	Alias string // optional "expr AS alias"
}

// TableRef is FROM <name> [AS alias]. Multi-source support is provided via
// JoinExpr; a bare *TableRef is the leaf of a JOIN tree.
type TableRef struct {
	Schema string // "main" by default; left empty unless explicitly written
	Name   string
	Alias  string

	// Args holds the argument expressions of a table-valued function
	// reference: FROM json_each('...', '$'). Empty for plain tables.
	Args []Expr
}

func (*TableRef) fromItem() {}

// OrderTerm is one entry in ORDER BY.
type OrderTerm struct {
	Expr       Expr
	Desc       bool
	NullsFirst bool // NULLS FIRST (default SQLite: ASC→NULLS FIRST, DESC→NULLS LAST)
	NullsSet   bool // true if NULLS FIRST/LAST was explicitly set
}

// Expr is the base of the expression tree.
type Expr interface{ exprNode() }

// LitKind tags Literal.
type LitKind uint8

const (
	LitNull LitKind = iota
	LitInt
	LitFloat
	LitString
	LitBlob
	LitTrue
	LitFalse
)

// Literal is a constant expression.
type Literal struct {
	Kind  LitKind
	Int   int64   // for LitInt / LitTrue / LitFalse
	Float float64 // for LitFloat
	Str   string  // for LitString / LitBlob (BLOB stored as raw bytes string)
	// Raw is the original SQL spelling of the literal (e.g. "0x10",
	// "9223372036854775808"). It drives expression naming and the
	// overflow semantics that depend on the exact text.
	Raw string
}

func (*Literal) exprNode() {}

// ColumnRef is a column name, optionally qualified by table.
type ColumnRef struct {
	Schema string
	Table  string
	Column string

	// Resolved is filled in by the analyzer; nil before analysis.
	Resolved *ResolvedColumn
}

func (*ColumnRef) exprNode() {}

// ResolvedColumn is opaque to the parser; the analyzer fills it.
//
// SlotIndex supports JOINs: for a joined row the executor sees a flat
// concatenation `[left source values..., right source values...]`, and
// SlotIndex is the absolute position in that concatenation. In
// single-source queries SlotIndex == ColIndex.
//
// ColIndex is the "0-based ordinal in this source's own column list" —
// DML paths (InsertExec, buildIndexKeyRecord, ...) consume that.
type ResolvedColumn struct {
	// Outer marks a reference to a column of an enclosing query
	// (correlated subquery). SlotIndex then indexes the enclosing
	// query's joined row instead of the local one.
	Outer      bool
	TableIndex int    // index in FROM clause (0 for single-table queries)
	ColIndex   int    // 0-based ordinal in the table's column list
	SlotIndex  int    // 0-based absolute slot in the joined executor row (== ColIndex for single-source)
	Name       string // case-preserved
	Affinity   uint8  // analyzer.Affinity values
	Collation  string // resolved column collation; empty means BINARY
	AltSlots   []int  // fallback slots when primary SlotIndex is NULL (FULL JOIN USING/NATURAL)
}

// BinaryOp is a two-operand expression. Op is a SQL operator string ("+",
// "=", "AND", "LIKE", "IS", ...).
type BinaryOp struct {
	Op    string
	Left  Expr
	Right Expr
}

func (*BinaryOp) exprNode() {}

// UnaryOp is a single-operand prefix operator: NOT, -, +, ~.
type UnaryOp struct {
	Op   string
	Expr Expr
}

func (*UnaryOp) exprNode() {}

// IsNullExpr is `expr IS [NOT] NULL`.
type IsNullExpr struct {
	Expr Expr
	Not  bool
}

func (*IsNullExpr) exprNode() {}

// IsDistinctFromExpr represents `a IS [NOT] DISTINCT FROM b`.
// NULL-safe comparison: IS DISTINCT FROM treats NULL as a regular value.
type IsDistinctFromExpr struct {
	Left  Expr
	Right Expr
	Not   bool // true for IS NOT DISTINCT FROM
}

func (*IsDistinctFromExpr) exprNode() {}

// InListExpr is `expr [NOT] IN (a, b, c)`.
type InListExpr struct {
	Expr   Expr
	Values []Expr
	Not    bool
}

func (*InListExpr) exprNode() {}

// BetweenExpr is `expr [NOT] BETWEEN lower AND upper`. Keeping it as a
// first-class expression is required because SQLite evaluates expr exactly
// once, including when it is a non-deterministic function or subquery.
type BetweenExpr struct {
	Expr  Expr
	Lower Expr
	Upper Expr
	Not   bool
}

func (*BetweenExpr) exprNode() {}

// LikeExpr is `expr [NOT] LIKE pat [ESCAPE c]`.
// Glob=true means it's a GLOB expression (case-sensitive, * and ? wildcards).
type LikeExpr struct {
	Expr    Expr
	Pattern Expr
	Not     bool
	Glob    bool // GLOB uses * and ? instead of % and _
	Escape  Expr // nil = default backslash; otherwise evaluated at runtime
}

func (*LikeExpr) exprNode() {}

// ParenExpr keeps an explicit parenthesisation in the AST. Useful for
// debugging / pretty-printing.
type ParenExpr struct {
	Expr Expr
}

func (*ParenExpr) exprNode() {}

// FuncCall is a function invocation: NAME( [DISTINCT] arg [, arg]* | * ).
// Used for built-ins (COUNT/SUM/AVG/MIN/MAX, length(), upper(), ...). The
// analyzer classifies whether the call is an aggregate vs a scalar.
//
// when FuncCall is a window function like ROW_NUMBER(), Over is
// non-nil. The window specification (PARTITION BY / ORDER BY) is parsed as
// part of the OVER clause.
type FuncCall struct {
	Name     string      // upper-cased function name
	Distinct bool        // COUNT(DISTINCT col) etc.
	Star     bool        // COUNT(*)
	Args     []Expr      // empty when Star is true
	OrderBy  []OrderTerm // ORDER BY inside the call (aggregate ordering)
	Over     *OverClause // non-nil for window functions
	Filter   Expr        // FILTER (WHERE <expr>) clause; nil when absent
}

func (*FuncCall) exprNode() {}

// OverClause is the `OVER (PARTITION BY ... ORDER BY ...)` clause on a
// window function. Base names a WINDOW clause definition this OVER
// inherits from (frame/partition/order), possibly with local
// modifications.
type OverClause struct {
	PartitionBy []Expr
	OrderBy     []OrderTerm
	Frame       *WindowFrame // nil = default frame (RANGE UNBOUNDED PRECEDING..CURRENT ROW when ORDER BY present)
	Base        string       // named window this clause is based on ("" = none)
}

// FrameMode selects the window frame unit.
type FrameMode uint8

const (
	FrameRows FrameMode = iota
	FrameRange
	FrameGroups
)

// FrameBoundKind is one end of a window frame.
type FrameBoundKind uint8

const (
	BoundUnboundedPreceding FrameBoundKind = iota
	BoundNPreceding
	BoundCurrentRow
	BoundNFollowing
	BoundUnboundedFollowing
)

// WindowFrame is `ROWS|RANGE|GROUPS BETWEEN <start> AND <end>` (or the
// abbreviated single-bound form).
type WindowFrame struct {
	Mode  FrameMode
	Start FrameBound
	End   FrameBound
	// Exclude implements `frame EXCLUDE <mode>`; 0 = EXCLUDE NO OTHERS.
	Exclude ExcludeMode
}

// FrameBound is one frame endpoint.
type FrameBound struct {
	Kind FrameBoundKind
	N    Expr // offset expression for BoundNPreceding/BoundNFollowing
}

// ExcludeMode is the frame EXCLUDE variant.
type ExcludeMode uint8

const (
	ExcludeNoOthers ExcludeMode = iota
	ExcludeCurrentRow
	ExcludeGroup
	ExcludeTies
)

// WindowDef is one `WINDOW name AS (window-spec)` definition.
type WindowDef struct {
	Name string
	Spec OverClause
}

// Param is a positional ? or named :foo parameter.
type Param struct {
	Index int    // 1-based for ?; 0 for named (Name carries the identifier)
	Name  string // empty for positional
}

func (*Param) exprNode() {}

// BeginStmt represents BEGIN [TRANSACTION].
type BeginStmt struct{}

func (*BeginStmt) stmtNode() {}

// CommitStmt represents COMMIT [TRANSACTION].
type CommitStmt struct{}

func (*CommitStmt) stmtNode() {}

// RollbackStmt represents ROLLBACK [TRANSACTION].
type RollbackStmt struct{}

func (*RollbackStmt) stmtNode() {}

// SavepointStmt represents SAVEPOINT name / RELEASE name / ROLLBACK TO name.
type SavepointStmt struct {
	Name string
	Kind string // "SAVEPOINT", "RELEASE", "ROLLBACK TO"
}

func (*SavepointStmt) stmtNode() {}

// PragmaStmt represents PRAGMA [schema.]name [= value]. Value is kept as
// source text: pragma arguments deliberately have a broader grammar than
// SQL expressions.
type PragmaStmt struct {
	Schema string // optional attached-database name ("aux" in PRAGMA aux.table_info)
	Name   string
	Value  string
}

func (*PragmaStmt) stmtNode() {}

// AttachStmt represents ATTACH DATABASE 'path' AS name.
type AttachStmt struct {
	Path string // database file path
	Name string // attached name (alias)
}

func (*AttachStmt) stmtNode() {}

// DetachStmt represents DETACH [DATABASE] name.
type DetachStmt struct {
	Name string
}

func (*DetachStmt) stmtNode() {}

// AnalyzeStmt represents an ANALYZE [schema|table|index] statement.
type AnalyzeStmt struct {
	Name string // optional table or index name
}

func (*AnalyzeStmt) stmtNode() {}

// ReindexStmt represents a REINDEX [EXPRESSIONS | [schema.]table|index|collation] statement.
type ReindexStmt struct {
	Schema      string // optional schema qualifier (e.g. main, temp, aux)
	Name        string // optional table, index, or collation name
	Expressions bool   // REINDEX EXPRESSIONS (SQLite 3.55)
}

func (*ReindexStmt) stmtNode() {}

// VacuumStmt represents a VACUUM [INTO 'file'] statement.
type VacuumStmt struct {
	Target string // VACUUM INTO 'file'; empty for in-place VACUUM
}

func (*VacuumStmt) stmtNode() {}

// ExplainStmt retains an EXPLAIN prefix and its inner statement. Execution is
// intentionally unsupported until the driver can return SQLite-compatible
// opcode or query-plan rows.
type ExplainStmt struct {
	QueryPlan bool
	Statement Stmt
}

func (*ExplainStmt) stmtNode() {}

// UpsertClause is the ON CONFLICT ... DO UPDATE SET clause.
type UpsertClause struct {
	Columns   []string    // conflict columns
	Sets      []UpsertSet // DO UPDATE SET assignments
	DoNothing bool        // DO NOTHING
	Where     Expr        // DO UPDATE SET ... WHERE condition
}

// UpsertSet is one assignment in ON CONFLICT DO UPDATE SET.
type UpsertSet struct {
	Column string
	Expr   Expr
}

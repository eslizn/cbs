// Package analyzer turns a parser AST into an analyzed AST: column refs are
// bound to specific (tableIndex, colIndex) and assigned a type affinity;
// SELECT projection expansion (e.g. "*" → explicit column list) happens
// here.
//
// The analyzer is the only consumer of the engine catalog (sqlite_schema +
// CREATE TABLE column declarations); planner / executor work off the
// analyzed tree without re-touching catalog.
package analyzer

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/eslizn/cbs/engine/value"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vtab"
)

// Affinity is the shared SQLite type-affinity definition.
type Affinity = value.Affinity

const (
	AffinityNone    = value.AffinityNone
	AffinityInteger = value.AffinityInteger
	AffinityReal    = value.AffinityReal
	AffinityText    = value.AffinityText
	AffinityBlob    = value.AffinityBlob
	AffinityNumeric = value.AffinityNumeric
)

// AffinityForDeclType applies the SQLite rules from datatype3.html §3:
//
//	contains "INT"                       -> INTEGER
//	contains "CHAR" / "CLOB" / "TEXT"    -> TEXT
//	contains "BLOB" or empty             -> BLOB
//	contains "REAL" / "FLOA" / "DOUB"    -> REAL
//	otherwise                            -> NUMERIC
func AffinityForDeclType(decl string) Affinity {
	return value.AffinityForDeclType(decl)
}

// Column is the analyzer-side view of a table column.
type Column struct {
	Name               string
	DeclType           string
	Affinity           Affinity
	Collation          string
	Default            ast.Expr
	PrimaryKey         bool
	PrimaryKeyDesc     bool
	PrimaryKeyConflict string
	NotNull            bool
	NotNullConflict    string
	Unique             bool
	UniqueConflict     string
	Check              ast.Expr
	CheckName          string // CONSTRAINT name for a column-level CHECK
	AutoIncrement      bool
	Generated          ast.Expr
	GeneratedStored    bool
}

// Table is one parsed table from the catalog.
type Table struct {
	Name          string
	SQL           string
	Columns       []Column
	RootPage      uint32
	WithoutRowID  bool
	Strict        bool
	AutoIncrement bool // true when an INTEGER PRIMARY KEY AUTOINCREMENT exists

	// HiddenColumns are virtual-table hidden columns (FTS5: the
	// table-name column and rank) appended after the declared columns.
	// They resolve in queries but are excluded from SELECT * and DML
	// column lists.
	HiddenColumns []Column

	// Virtual table support.
	Virtual    bool
	VirtualTbl interface{} // vtab.Table
	VirtualMod string      // module name (fts3/fts4/fts5/rtree)

	// FuncArgs holds the argument expressions when this table is a
	// table-valued function reference (FROM func(a, b)); nil for tables.
	FuncArgs []ast.Expr

	// FuncCatalog is the catalog the table-valued function was resolved
	// against (FROM pragma_index_list('t')). Modules that introspect the
	// schema (the pragma_* table functions) use it at scan time; nil for
	// tables and non-introspecting table functions.
	FuncCatalog *Catalog

	// Indexes registered on this table. Populated by Catalog when a
	// sqlite_schema row of type 'index' references the table.
	Indexes []*Index

	// CTEQuery is non-nil when this Table represents a WITH CTE.
	CTEQuery ast.Query
	// CTEAnalyzed is the pre-analyzed result for CTEQuery.
	CTEAnalyzed *Analyzed
	// CTERecursiveQuery is non-nil for recursive CTEs.
	CTERecursiveQuery    ast.Query
	CTERecursiveAnalyzed *Analyzed // analyzed recursive half
	CTERecursiveAll      bool      // recursion uses UNION ALL (queue) vs UNION (distinct)
	cteCost              int       // expanded CTE cursor count for SQLITE_LIMIT_CTES DoS defense

	// Values holds the expression rows of a FROM (VALUES ...) operand;
	// nil for tables and subqueries.
	Values [][]ast.Expr

	// Constraints holds table-level CHECK and FOREIGN KEY constraints.
	Constraints []*TableConstraint //

	// IsView is true when this Table represents a view. Views
	// are created from sqlite_schema rows of type 'view' and are expanded
	// inline during query analysis.
	IsView bool

	// BaseTable is the underlying table name when this Table is a simple
	// updatable view. Empty for tables, complex views, and read-only views.
	BaseTable string

	// SourceDB is the attached database name (lowercase) when this table
	// belongs to an ATTACHed database. Empty string means main database.
	// Used by the planner to route pager access to the correct database.
	SourceDB string
}

// HasRowID reports whether the table uses SQLite's ordinary table b-tree
// model. Synthetic query sources and WITHOUT ROWID tables have no hidden
// rowid slot.
func HasRowID(table *Table) bool {
	return table != nil && !table.WithoutRowID && !table.IsView &&
		table.CTEQuery == nil && (table.RootPage != 0 || table.Virtual)
}

// RowIDAlias returns the declared INTEGER PRIMARY KEY column that aliases the
// b-tree key, or -1. SQLite requires the declared type to be exactly INTEGER;
// the historical column-level "PRIMARY KEY DESC" spelling is the exception.
func RowIDAlias(table *Table) int {
	if !HasRowID(table) {
		return -1
	}
	for i, column := range table.Columns {
		if column.PrimaryKey && !column.PrimaryKeyDesc && strings.EqualFold(strings.TrimSpace(column.DeclType), "INTEGER") {
			return i
		}
	}
	for _, constraint := range table.Constraints {
		if constraint.Kind != ConstraintPrimaryKey || len(constraint.Keys) != 1 {
			continue
		}
		name := constraint.Keys[0].Column
		if name == "" && len(constraint.Cols) == 1 {
			name = constraint.Cols[0]
		}
		for i, column := range table.Columns {
			if strings.EqualFold(column.Name, name) && strings.EqualFold(strings.TrimSpace(column.DeclType), "INTEGER") {
				return i
			}
		}
	}
	return -1
}

func sourceWidth(table *Table) int {
	width := len(table.Columns) + len(table.HiddenColumns)
	if HasRowID(table) {
		width++
	}
	return width
}

// Index describes a secondary index attached to a Table.
//
// Supports unsorted index reads + equality-prefix lookups.
type Index struct {
	Name     string // schema-name from sqlite_schema
	Table    string // owning table's case-preserved name
	Columns  []int  // column indexes into Table.Columns, in index order
	RootPage uint32
	Unique   bool
	// PrimaryKey is true for the implicit index backing a table primary key.
	// Origin mirrors SQLite's PRAGMA index_list origin: "c" (CREATE INDEX),
	// "u" (UNIQUE constraint), or "pk" (PRIMARY KEY constraint).
	PrimaryKey bool
	Origin     string
	Conflict   string
	Keys       []ast.IndexKey
	Where      ast.Expr
	SQL        string
}

// ConstraintKind distinguishes table-level constraint types.
type ConstraintKind int

const (
	ConstraintCheck ConstraintKind = iota + 1
	ConstraintForeignKey
	ConstraintPrimaryKey
	ConstraintUnique
)

// TableConstraint describes a table-level CHECK or FOREIGN KEY constraint.
type TableConstraint struct {
	Name              string
	Kind              ConstraintKind
	Keys              []ast.IndexKey
	Conflict          string
	Expr              ast.Expr     // CHECK expression
	FTable            string       // referenced table name (FK)
	FCols             []string     // referenced column names (FK)
	Cols              []string     // local column names (FK)
	OnDelete          ast.FKAction // ON DELETE action (FK)
	OnUpdate          ast.FKAction // ON UPDATE action (FK)
	Match             string
	Deferrable        bool
	InitiallyDeferred bool
}

// Catalog is the set of user tables for a database.
type Catalog struct {
	tables   map[string]*Table // case-insensitive key
	views    map[string]*View  //
	triggers []*TriggerInfo    //

	// TempTables are connection-scoped TEMP tables that shadow regular
	// tables with the same name. They are stored in-memory only and are
	// not persisted to sqlite_schema. When the connection closes, all
	// TempTables are dropped.
	TempTables map[string]*Table

	// TempViews are connection-scoped TEMP views that shadow regular
	// views with the same name, mirroring TempTables semantics.
	TempViews map[string]*View

	// AttachedDBs holds catalogs for ATTACHed databases, keyed by
	// schema name (lowercase). Populated by the driver on ATTACH.
	AttachedDBs map[string]*Catalog //

	// activeViews tracks views currently being expanded to prevent infinite
	// recursion on circular view definitions.
	activeViews map[string]bool
}

// TriggerInfo carries a stored trigger definition.
type TriggerInfo struct {
	Name  string
	Table string
	SQL   string
	Stmt  *ast.CreateTriggerStmt
}

// View is a parsed view definition.
type View struct {
	Name    string
	Columns []string
	SQL     string
	Stmt    ast.Query
}

// NewCatalog returns an empty catalog.
func NewCatalog() *Catalog {
	return &Catalog{tables: make(map[string]*Table), views: make(map[string]*View), TempTables: make(map[string]*Table)}
}

// AddTrigger registers a trigger definition.
func (c *Catalog) AddTrigger(t *TriggerInfo) {
	c.triggers = append(c.triggers, t)
}

// RemoveTrigger removes a trigger by schema name.
func (c *Catalog) RemoveTrigger(name string) {
	for i, trigger := range c.triggers {
		if strings.EqualFold(trigger.Name, name) {
			c.triggers = append(c.triggers[:i], c.triggers[i+1:]...)
			return
		}
	}
}

// TriggersFor returns all triggers on tableName.
// Triggers returns every stored trigger.
func (c *Catalog) Triggers() []*TriggerInfo { return c.triggers }

func (c *Catalog) TriggersFor(tableName string) []*TriggerInfo {
	var out []*TriggerInfo
	for _, t := range c.triggers {
		if strings.EqualFold(t.Table, tableName) {
			out = append(out, t)
		}
	}
	return out
}

// AddView registers a view in the catalog.
func (c *Catalog) AddView(v *View) {
	c.views[strings.ToLower(v.Name)] = v
}

// RemoveView removes a view by schema name.
func (c *Catalog) RemoveView(name string) { delete(c.views, strings.ToLower(name)) }

// LookupView returns the view by case-insensitive name. TEMP views
// shadow regular views with the same name.
func (c *Catalog) LookupView(name string) *View {
	key := strings.ToLower(name)
	if c.TempViews != nil {
		if v, ok := c.TempViews[key]; ok {
			return v
		}
	}
	return c.views[key]
}

// AddTempView registers a connection-scoped TEMP view.
func (c *Catalog) AddTempView(v *View) {
	if c.TempViews == nil {
		c.TempViews = make(map[string]*View)
	}
	c.TempViews[strings.ToLower(v.Name)] = v
}

// RemoveTempView removes a TEMP view by name.
func (c *Catalog) RemoveTempView(name string) {
	delete(c.TempViews, strings.ToLower(name))
}

// HasTempView reports whether a TEMP view with the name exists.
func (c *Catalog) HasTempView(name string) bool {
	if c.TempViews == nil {
		return false
	}
	_, ok := c.TempViews[strings.ToLower(name)]
	return ok
}

// Views returns all registered views in unspecified order.
func (c *Catalog) Views() []*View {
	out := make([]*View, 0, len(c.views))
	for _, view := range c.views {
		out = append(out, view)
	}
	return out
}

// AddTable registers t under its (case-folded) name.
func (c *Catalog) AddTable(t *Table) {
	c.tables[strings.ToLower(t.Name)] = t
}

// AttachIndex registers idx on its owning table. No-op if the table is
// not in the catalog (caller logs a warning -- a partially populated
// catalog still drives correct queries against the existing tables).
func (c *Catalog) AttachIndex(idx *Index) {
	t := c.Lookup(idx.Table)
	if t == nil {
		return
	}
	t.Indexes = append(t.Indexes, idx)
}

// RemoveIndex drops an explicit or implicit index from its owning table.
func (c *Catalog) RemoveIndex(name string) {
	removeFrom := func(tables map[string]*Table) bool {
		for _, table := range tables {
			for i, index := range table.Indexes {
				if strings.EqualFold(index.Name, name) {
					table.Indexes = append(table.Indexes[:i], table.Indexes[i+1:]...)
					return true
				}
			}
		}
		return false
	}
	if removeFrom(c.TempTables) {
		return
	}
	removeFrom(c.tables)
}

// RemoveTable drops the table by case-insensitive name. Idempotent.
func (c *Catalog) RemoveTable(name string) {
	delete(c.tables, strings.ToLower(name))
}

// AddTempTable registers a TEMP table (connection-scoped, not persisted to
// sqlite_schema). TEMP tables shadow regular tables with the same name.
func (c *Catalog) AddTempTable(t *Table) {
	if c.TempTables == nil {
		c.TempTables = make(map[string]*Table)
	}
	c.TempTables[strings.ToLower(t.Name)] = t
}

// RemoveTempTable drops a TEMP table by case-insensitive name. Idempotent.
func (c *Catalog) RemoveTempTable(name string) {
	if c.TempTables != nil {
		delete(c.TempTables, strings.ToLower(name))
	}
}

// HasTempTable checks whether a TEMP table with the given name exists
// (only in the TempTables namespace, not regular tables).
func (c *Catalog) HasTempTable(name string) bool {
	if c.TempTables == nil {
		return false
	}
	_, ok := c.TempTables[strings.ToLower(name)]
	return ok
}

// Lookup returns the table by case-insensitive name. TEMP tables are
// checked first, so they shadow regular tables with the same name.
func (c *Catalog) Lookup(name string) *Table {
	key := strings.ToLower(name)
	if c.TempTables != nil {
		if t, ok := c.TempTables[key]; ok {
			return t
		}
	}
	return c.tables[key]
}

// LookupAttached resolves a schema-qualified table name against attached
// databases. Returns nil if the schema is not found or the table doesn't
// exist in the attached database.
func (c *Catalog) LookupAttached(schema, name string) *Table {
	if c.AttachedDBs == nil {
		return nil
	}
	adb, ok := c.AttachedDBs[strings.ToLower(schema)]
	if !ok {
		return nil
	}
	return adb.Lookup(name)
}

// Tables returns all registered tables (unspecified order).
func (c *Catalog) Tables() []*Table {
	out := make([]*Table, 0, len(c.tables))
	for _, t := range c.tables {
		out = append(out, t)
	}
	return out
}

// Sentinel errors returned by Analyze.
var (
	ErrTableNotFound  = errors.New("analyzer: table not found")
	ErrColumnNotFound = errors.New("analyzer: column not found")
	ErrAmbiguous      = errors.New("analyzer: ambiguous column reference")
	ErrUnsupported    = errors.New("analyzer: feature not supported")
	ErrAggregate      = errors.New("analyzer: invalid aggregate / GROUP BY usage")
	ErrUnknownFunc    = errors.New("analyzer: unknown function")
	ErrAnalyze        = errors.New("analyzer: error")
)

// IsAggregateFunc reports whether name (case-insensitive) is one of the
// recognised aggregate built-ins. Used by the planner to detect when a
// HashAggregate stage is required.
func IsAggregateFunc(name string) bool {
	switch strings.ToUpper(name) {
	case "COUNT", "SUM", "AVG", "MIN", "MAX", "TOTAL", "GROUP_CONCAT", "STRING_AGG",
		"JSON_GROUP_ARRAY", "JSON_GROUP_OBJECT", "JSONB_GROUP_ARRAY", "JSONB_GROUP_OBJECT":
		return true
	}
	return false
}

// IsScalarMinMax reports whether a MIN/MAX call with two or more
// arguments is the scalar form (min(X,Y,...) / max(X,Y,...)), which
// returns NULL if any argument is NULL and never aggregates.
func IsScalarMinMax(name string, argc int) bool {
	upper := strings.ToUpper(name)
	return (upper == "MIN" || upper == "MAX") && argc >= 2
}

// IsWindowFunc reports whether name is a window function.
func IsWindowFunc(name string) bool {
	switch strings.ToUpper(name) {
	case "ROW_NUMBER", "RANK", "DENSE_RANK", "PERCENT_RANK", "CUME_DIST",
		"LAG", "LEAD", "NTILE", "FIRST_VALUE", "LAST_VALUE", "NTH_VALUE":
		return true
	}
	return false
}

// scalarArity is the (minArgs, maxArgs) shape of each scalar built-in the
// analyzer accepts. maxArgs = -1 means unbounded (variadic).
//
// This mirrors exec.LookupScalar; keeping the shape here lets the analyzer
// reject bad calls at Prepare time without importing exec (which would
// create an analyzer→exec cycle). Adding a new scalar means updating
// both the exec registry and this list.
var scalarArity = map[string][2]int{
	"BM25":                      {1, -1},
	"HIGHLIGHT":                 {4, 4},
	"SNIPPET":                   {6, 6},
	"OFFSETS":                   {1, 1},
	"LENGTH":                    {1, 1},
	"OCTET_LENGTH":              {1, 1},
	"UPPER":                     {1, 1},
	"LOWER":                     {1, 1},
	"ABS":                       {1, 1},
	"TRIM":                      {1, 2},
	"LTRIM":                     {1, 2},
	"RTRIM":                     {1, 2},
	"SUBSTR":                    {2, 3},
	"SUBSTRING":                 {2, 3},
	"COALESCE":                  {2, -1},
	"IFNULL":                    {2, 2},
	"CONCAT":                    {1, -1},
	"CONCAT_WS":                 {2, -1},
	"REPLACE":                   {3, 3},
	"ROUND":                     {1, 2},
	"PI":                        {0, 0},
	"CEIL":                      {1, 1},
	"CEILING":                   {1, 1},
	"FLOOR":                     {1, 1},
	"SQRT":                      {1, 1},
	"EXP":                       {1, 1},
	"LN":                        {1, 1},
	"LOG":                       {1, 2},
	"LOG10":                     {1, 1},
	"LOG2":                      {1, 1},
	"POW":                       {2, 2},
	"POWER":                     {2, 2},
	"RADIANS":                   {1, 1},
	"DEGREES":                   {1, 1},
	"SIN":                       {1, 1},
	"COS":                       {1, 1},
	"TAN":                       {1, 1},
	"SINH":                      {1, 1},
	"COSH":                      {1, 1},
	"TANH":                      {1, 1},
	"ASINH":                     {1, 1},
	"ACOSH":                     {1, 1},
	"ATANH":                     {1, 1},
	"ASIN":                      {1, 1},
	"ACOS":                      {1, 1},
	"ATAN":                      {1, 1},
	"ATAN2":                     {2, 2},
	"MOD":                       {2, 2},
	"TRUNC":                     {1, 1},
	"TYPEOF":                    {1, 1},
	"INSTR":                     {2, 2},
	"PRINTF":                    {0, -1},
	"FORMAT":                    {0, -1},
	"HEX":                       {1, 1},
	"UNHEX":                     {1, 2},
	"QUOTE":                     {1, 1},
	"LAST_INSERT_ROWID":         {0, 0},
	"CHANGES":                   {0, 0},
	"TOTAL_CHANGES":             {0, 0},
	"RANDOMBLOB":                {1, 1},
	"RANDOM":                    {0, 0},
	"ZEROBLOB":                  {1, 1},
	"SQLITE_VERSION":            {0, 0},
	"SQLITE_SOURCE_ID":          {0, 0},
	"SQLITE_COMPILEOPTION_GET":  {1, 1},
	"SQLITE_COMPILEOPTION_USED": {1, 1},
	"CAST":                      {2, 2},
	"UNICODE":                   {1, 1},
	"UNISTR":                    {1, 1},
	"UNISTR_QUOTE":              {1, 1},
	"CHAR":                      {0, -1},
	"RAISE":                     {0, -1},
	"NULLIF":                    {2, 2},
	"MIN":                       {2, -1},
	"MAX":                       {2, -1},
	"IIF":                       {2, -1},
	"IF":                        {2, -1},
	"SIGN":                      {1, 1},
	"LIKELY":                    {1, 1},
	"UNLIKELY":                  {1, 1},
	"LIKELIHOOD":                {2, 2},
	"DATE":                      {0, -1},
	"TIME":                      {0, -1},
	"DATETIME":                  {0, -1},
	"JULIANDAY":                 {0, -1},
	"UNIXEPOCH":                 {0, -1},
	"STRFTIME":                  {1, -1},
	"TIMEDIFF":                  {2, 2},
	"JSON":                      {1, 1},
	"JSON_ERROR_POSITION":       {1, 1},
	"JSON_PRETTY":               {1, 2},
	"JSON_EXTRACT":              {2, -1},
	"JSON_TYPE":                 {1, 2},
	"JSON_VALID":                {1, 2},
	"JSON_QUOTE":                {1, 1},
	"JSON_ARRAY":                {0, -1},
	"JSON_OBJECT":               {0, -1},
	"JSON_SET":                  {3, -1},
	"JSON_REPLACE":              {3, -1},
	"JSON_INSERT":               {3, -1},
	"JSON_ARRAY_INSERT":         {1, -1},
	"JSON_REMOVE":               {2, -1},
	"JSON_ARRAY_LENGTH":         {1, 2},
	"JSON_PATCH":                {2, 2},
	"JSONB":                     {1, 1},
	"JSONB_ARRAY":               {0, -1},
	"JSONB_OBJECT":              {0, -1},
	"JSONB_EXTRACT":             {2, -1},
	"JSONB_SET":                 {3, -1},
	"JSONB_REPLACE":             {3, -1},
	"JSONB_INSERT":              {3, -1},
	"JSONB_ARRAY_INSERT":        {1, -1},
	"JSONB_REMOVE":              {2, -1},
	"JSONB_PATCH":               {2, 2},
	"JSONB_TYPE":                {1, 2},
	"JSONB_ARRAY_LENGTH":        {1, 2},
	"JSONB_VALID":               {1, 2},
}

// IsScalarFunc reports whether name is a registered scalar built-in.
func IsScalarFunc(name string) bool {
	_, ok := scalarArity[strings.ToUpper(name)]
	return ok
}

// scalarArityOf returns (minArgs, maxArgs) for the named scalar; maxArgs
// == -1 marks variadic. Returns (0, 0, false) if not a scalar.
func scalarArityOf(name string) (int, int, bool) {
	a, ok := scalarArity[strings.ToUpper(name)]
	if !ok {
		return 0, 0, false
	}
	return a[0], a[1], true
}

// Analyzed is an analyzed SELECT statement. It augments *ast.SelectStmt
// with bound resolution information: every star is expanded into explicit
// ResultCols and every ColumnRef.Resolved is non-nil.
type Analyzed struct {
	Stmt *ast.SelectStmt
	// Union is non-nil when this analysis is a compound SELECT. The
	// members are analyzed independently (UnionMembers, in evaluation
	// order) with UnionOps[i] joining member i to member i+1.
	Union           *ast.UnionStmt
	UnionMembers    []*Analyzed
	UnionOps        []string
	UnionAffinities []Affinity // per-column affinities from the first member
	UnionCollations []string   // per-column collations from the first member
	// UnionOrderSlots holds the resolved output-column slot for each
	// compound ORDER BY term (ordinals, names or matching result exprs).
	UnionOrderSlots []int
	Source          *Table // convenience alias for Sources[0] when len(Sources)==1
	// multi-source support. Sources holds the FROM tables in
	// left-to-right / left-associative order; Aliases[i] is either the
	// alias (if set) or Sources[i].Name; ColumnOffsets[i] is the absolute
	// slot in the joined executor row where source i's columns start.
	Sources       []*Table
	Aliases       []string
	ColumnOffsets []int
	// JoinTree is a shallow copy of s.From so the planner can walk it
	// directly. nil for "SELECT 1" without FROM.
	JoinTree ast.FromItem

	// OutputCols is the projection list after star expansion. Each entry
	// has either Star=false + a non-nil Expr, or, for unresolved Star,
	// remains expanded inline; we use ResultCol with explicit Expr.
	OutputCols  []ast.ResultCol
	OutputNames []string // 1-1 with OutputCols

	// HasAggregate is true when the projection / having references any
	// aggregate function call. Drives planner's HashAggregate insertion.
	HasAggregate bool
	// HasWindow is true when the projection references any window
	// function call. Drives planner's WindowSort insertion.
	HasWindow bool
	// GroupBy carries the resolved GroupBy expressions (== Stmt.GroupBy
	// post-resolution); planner uses these to compute group keys.
	GroupBy []ast.Expr
	// Having is the resolved HAVING predicate (or nil).
	Having ast.Expr
}

// OuterScope exposes an enclosing query's FROM sources to a subquery
// being analyzed, so correlated column references bind to the outer
// query's joined row (see ResolvedColumn.Outer).
type OuterScope struct {
	Sources []*Table
	Aliases []string
	Offsets []int
}

// resolveContext carries the multi-source resolution state used by
// resolveColumn. In single-source cases len(sources)==1 and behavior is
// identical to the single-*Table path.
type resolveContext struct {
	sources []*Table
	aliases []string
	offsets []int
	// aliasGroups maps aliases of parenthesized join trees to the source
	// indexes they cover (e.g. `(b JOIN c) AS x` → [bIdx, cIdx]).
	aliasGroups map[string][]int

	// fromSources maps each FROM AST node to the source indices in rc.sources
	// that belong to that subtree (in logical left-to-right order).
	fromSources map[ast.FromItem][]int

	// joinCols maps a USING/NATURAL join column name (lowercase) to the
	// coalesced output slot: the preserved side's slot (plus optional
	// fallback slots for FULL JOIN). joinColOrder is the ordered common-column
	// list for star projection. joinColBySource records which sources
	// participate in star-projection deduplication for a name.
	joinCols        map[string]resolvedJoinCol
	subtreeJoinCols map[ast.FromItem]map[string]resolvedJoinCol
	joinColOrder    []string
	joinColBySource map[int]map[string]bool

	// suppressJoinCoalesce disables the USING/NATURAL coalescing during
	// resolution of a join's own ON expression: the join condition must
	// compare the raw column values, not the coalesced output slot.
	suppressJoinCoalesce bool

	// windowDefs holds resolved WINDOW name AS (...) definitions.
	windowDefs map[string]*ast.OverClause

	// outer is the enclosing query's scope for correlated subqueries.
	outer *OuterScope
}

// resolvedJoinCol is the coalesced location of a USING/NATURAL column.
type resolvedJoinCol struct {
	TableIndex int
	ColIndex   int
	SlotIndex  int
	AltSlots   []int
}

// single returns the single source if there's exactly one; otherwise nil.
func (rc *resolveContext) single() *Table {
	if rc == nil || len(rc.sources) != 1 {
		return nil
	}
	return rc.sources[0]
}

// findAlias returns the source index whose alias matches name (case-
// insensitive), or -1.
func (rc *resolveContext) findAlias(name string) int {
	if rc == nil {
		return -1
	}
	lower := strings.ToLower(name)
	for i, a := range rc.aliases {
		if strings.ToLower(a) == lower {
			return i
		}
	}
	return -1
}

// Analyze binds the AST against catalog. Supports aggregate / GROUP BY /
// HAVING, multi-source (JOIN), and CTE processing.
func Analyze(s *ast.SelectStmt, cat *Catalog) (*Analyzed, error) {
	return AnalyzeOuter(s, cat, nil)
}

// AnalyzeOuter analyzes a SELECT whose column references may also bind
// to outer (the enclosing query scope). outer is nil for top-level
// statements.
func AnalyzeOuter(s *ast.SelectStmt, cat *Catalog, outer *OuterScope) (*Analyzed, error) {
	// Pre-process CTE definitions (see processWithClause).
	if s.With != nil {
		var err error
		cat, err = processWithClause(s.With, cat)
		if err != nil {
			return nil, err
		}
	}

	out := &Analyzed{Stmt: s, GroupBy: s.GroupBy, Having: s.Having, JoinTree: s.From}

	rc := &resolveContext{joinCols: make(map[string]resolvedJoinCol), joinColBySource: make(map[int]map[string]bool), aliasGroups: make(map[string][]int), outer: outer}
	if s.From != nil {
		if err := flattenFromItem(s.From, cat, rc); err != nil {
			return nil, err
		}
		out.Sources = rc.sources
		out.Aliases = rc.aliases
		out.ColumnOffsets = rc.offsets
		if len(rc.sources) == 1 {
			out.Source = rc.sources[0]
		}
		if err := buildJoinColumns(s.From, rc); err != nil {
			return nil, err
		}
	}

	// Resolve WINDOW name AS (...) definitions (visible to OVER clauses).
	if len(s.WindowDefs) > 0 {
		rc.windowDefs = make(map[string]*ast.OverClause)
		for i := range s.WindowDefs {
			wdef := &s.WindowDefs[i]
			if rc.windowDefs[strings.ToLower(wdef.Name)] != nil {
				return nil, fmt.Errorf("%w: duplicate window name: %s", ErrAnalyze, wdef.Name)
			}
			resolved, err := resolveWindowSpec(&wdef.Spec, rc)
			if err != nil {
				return nil, fmt.Errorf("window %q: %w", wdef.Name, err)
			}
			rc.windowDefs[strings.ToLower(wdef.Name)] = resolved
		}
	}

	// Expand stars / resolve columns in projection list.
	for _, rcol := range s.Cols {
		if rcol.Star {
			if len(rc.sources) == 0 {
				return nil, fmt.Errorf("%w: SELECT * without FROM", ErrUnsupported)
			}
			// USING/NATURAL join columns are emitted once, coalesced,
			// ahead of the remaining per-source columns (SQLite's
			// star projection for joins).
			for _, jcName := range rc.joinColOrder {
				jc := rc.joinCols[jcName]
				src := rc.sources[jc.TableIndex]
				col := src.Columns[jc.ColIndex]
				cr := &ast.ColumnRef{
					Column: col.Name,
					Resolved: &ast.ResolvedColumn{
						TableIndex: jc.TableIndex,
						ColIndex:   jc.ColIndex,
						SlotIndex:  jc.SlotIndex,
						Name:       col.Name,
						Affinity:   uint8(col.Affinity),
						Collation:  col.Collation,
						AltSlots:   jc.AltSlots,
					},
				}
				out.OutputCols = append(out.OutputCols, ast.ResultCol{Expr: cr})
				out.OutputNames = append(out.OutputNames, col.Name)
			}
			for si, src := range rc.sources {
				for i, col := range src.Columns {
					lower := strings.ToLower(col.Name)
					if rc.joinColBySource[si] != nil && rc.joinColBySource[si][lower] {
						continue // already emitted as the coalesced column
					}
					cr := &ast.ColumnRef{
						Column: col.Name,
						Resolved: &ast.ResolvedColumn{
							TableIndex: si,
							ColIndex:   i,
							SlotIndex:  rc.offsets[si] + i,
							Name:       col.Name,
							Affinity:   uint8(col.Affinity),
							Collation:  col.Collation,
						},
					}
					out.OutputCols = append(out.OutputCols, ast.ResultCol{Expr: cr})
					out.OutputNames = append(out.OutputNames, col.Name)
				}
			}
			continue
		}
		// Detect `t.*` (parser encodes as ColumnRef{Table: t, Column: "*"}).
		if cr, ok := rcol.Expr.(*ast.ColumnRef); ok && cr.Column == "*" && cr.Table != "" {
			si := rc.findAlias(cr.Table)
			var sourceIndices []int
			if si >= 0 {
				sourceIndices = []int{si}
			} else if group, ok := rc.aliasGroups[strings.ToLower(cr.Table)]; ok {
				sourceIndices = group
			} else {
				return nil, fmt.Errorf("%w: unknown table qualifier %s", ErrTableNotFound, cr.Table)
			}
			for _, gsi := range sourceIndices {
				for i, col := range rc.sources[gsi].Columns {
					expanded := &ast.ColumnRef{
						Table:  cr.Table,
						Column: col.Name,
						Resolved: &ast.ResolvedColumn{
							TableIndex: gsi,
							ColIndex:   i,
							SlotIndex:  rc.offsets[gsi] + i,
							Name:       col.Name,
							Affinity:   uint8(col.Affinity),
							Collation:  col.Collation,
						},
					}
					out.OutputCols = append(out.OutputCols, ast.ResultCol{Expr: expanded})
					out.OutputNames = append(out.OutputNames, col.Name)
				}
			}
			continue
		}
		if err := resolveExpr(rcol.Expr, rc); err != nil {
			return nil, err
		}
		if exprHasAggregate(rcol.Expr) {
			out.HasAggregate = true
		}
		if exprHasWindow(rcol.Expr) {
			out.HasWindow = true
		}
		out.OutputCols = append(out.OutputCols, rcol)
		out.OutputNames = append(out.OutputNames, columnName(rcol))
	}

	// Resolve refs in JOIN ON expressions (may reference all sources).
	if err := resolveJoinOn(s.From, rc); err != nil {
		return nil, err
	}

	// Resolve refs in WHERE, GROUP BY, HAVING, ORDER BY, LIMIT, OFFSET.
	if s.Where != nil {
		if err := resolveExpr(s.Where, rc); err != nil {
			return nil, err
		}
		if exprHasAggregate(s.Where) {
			return nil, fmt.Errorf("%w: aggregate not allowed in WHERE", ErrAggregate)
		}
		if exprHasWindow(s.Where) {
			return nil, fmt.Errorf("%w: window function not allowed in WHERE", ErrAggregate)
		}
	}
	for i := range s.GroupBy {
		if lit, ok := s.GroupBy[i].(*ast.Literal); ok && lit.Kind == ast.LitInt {
			idx := int(lit.Int)
			if idx < 1 || idx > len(out.OutputCols) {
				return nil, fmt.Errorf("%w: GROUP BY term out of range - should be between 1 and %d", ErrAnalyze, len(out.OutputCols))
			}
			s.GroupBy[i] = out.OutputCols[idx-1].Expr
		} else if err := resolveExpr(s.GroupBy[i], rc); err != nil {
			if aliasExpr := matchOutputAlias(s.GroupBy[i], out.OutputCols); aliasExpr != nil {
				s.GroupBy[i] = aliasExpr
			} else {
				return nil, err
			}
		}
		if exprHasAggregate(s.GroupBy[i]) {
			return nil, fmt.Errorf("%w: aggregate not allowed in GROUP BY", ErrAggregate)
		}
		if exprHasWindow(s.GroupBy[i]) {
			return nil, fmt.Errorf("%w: window function not allowed in GROUP BY", ErrAggregate)
		}
	}
	out.GroupBy = s.GroupBy
	if s.Having != nil {
		if err := resolveExpr(s.Having, rc); err != nil {
			return nil, err
		}
		if exprHasWindow(s.Having) {
			return nil, fmt.Errorf("%w: window function not allowed in HAVING", ErrAggregate)
		}
		if !out.HasAggregate && len(s.GroupBy) == 0 {
			if exprHasAggregate(s.Having) {
				out.HasAggregate = true
			} else {
				return nil, fmt.Errorf("%w: HAVING without GROUP BY or aggregate", ErrAggregate)
			}
		}
	}
	for i := range s.OrderBy {
		ot := &s.OrderBy[i]
		// ORDER BY <ordinal> sorts by the corresponding output column
		// (SQLite resolves ordinals to the select-list expressions).
		if lit, ok := ot.Expr.(*ast.Literal); ok && lit.Kind == ast.LitInt {
			idx := int(lit.Int)
			if idx < 1 || idx > len(out.OutputCols) {
				return nil, fmt.Errorf("%w: ORDER BY term out of range - should be between 1 and %d", ErrAnalyze, len(out.OutputCols))
			}
			ot.Expr = out.OutputCols[idx-1].Expr
			continue
		}
		if err := resolveExpr(ot.Expr, rc); err != nil {
			if aliasExpr := matchOutputAlias(ot.Expr, out.OutputCols); aliasExpr != nil {
				ot.Expr = aliasExpr
			} else {
				return nil, err
			}
		}
	}
	if s.Limit != nil {
		if err := resolveExpr(s.Limit, rc); err != nil {
			return nil, err
		}
	}
	if s.Offset != nil {
		if err := resolveExpr(s.Offset, rc); err != nil {
			return nil, err
		}
	}

	if out.HasAggregate || len(out.GroupBy) > 0 {
		if err := checkAggregateContext(out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// matchOutputAlias matches an unqualified ColumnRef (or CollateExpr wrapping
// one) against explicit SELECT column aliases.
func matchOutputAlias(e ast.Expr, cols []ast.ResultCol) ast.Expr {
	switch v := e.(type) {
	case *ast.ColumnRef:
		if v.Table != "" {
			return nil
		}
		for _, col := range cols {
			if col.Alias != "" && strings.EqualFold(col.Alias, v.Column) {
				return col.Expr
			}
		}
	case *ast.CollateExpr:
		if inner := matchOutputAlias(v.Expr, cols); inner != nil {
			return &ast.CollateExpr{Expr: inner, Name: v.Name}
		}
	}
	return nil
}

// UpdateAnalysis is the result of AnalyzeUpdate: the joined source
// layout plus the offset at which the UPDATE target's columns start.
type UpdateAnalysis struct {
	Sources       []*Table
	Aliases       []string
	ColumnOffsets []int
	TargetOffset  int          // slot where the target table's columns begin
	TargetWidth   int          // column count of the target (rowid excluded)
	JoinTree      ast.FromItem // the synthesized joined FROM tree (target first)
}

// AnalyzeUpdate resolves an UPDATE ... FROM statement: the target table
// plus the FROM sources form a joined row layout against which the SET
// and WHERE expressions are resolved (in place, on the statement AST).
func AnalyzeUpdate(st *ast.UpdateStmt, cat *Catalog) (*UpdateAnalysis, error) {
	// Synthesize the joined FROM tree: the target is the first source.
	left := ast.FromItem(&ast.TableRef{Schema: st.Table.Schema, Name: st.Table.Name, Alias: st.Table.Alias})
	cur := left
	if st.From != nil {
		cur = &ast.JoinExpr{Left: left, Type: ast.JoinInner, Right: st.From, On: &ast.Literal{Kind: ast.LitTrue}}
	}
	rc := &resolveContext{joinCols: make(map[string]resolvedJoinCol), joinColBySource: make(map[int]map[string]bool), aliasGroups: make(map[string][]int)}
	if err := flattenFromItem(cur, cat, rc); err != nil {
		return nil, err
	}
	if err := buildJoinColumns(cur, rc); err != nil {
		return nil, err
	}
	if err := resolveJoinOn(cur, rc); err != nil {
		return nil, err
	}
	// Resolve SET expressions and WHERE against the joined layout.
	for i := range st.Sets {
		if err := resolveExpr(st.Sets[i].Value, rc); err != nil {
			return nil, err
		}
	}
	if st.Where != nil {
		if err := resolveExpr(st.Where, rc); err != nil {
			return nil, err
		}
	}
	out := &UpdateAnalysis{
		Sources:       rc.sources,
		Aliases:       rc.aliases,
		ColumnOffsets: rc.offsets,
		TargetWidth:   len(rc.sources[0].Columns),
		JoinTree:      cur,
	}
	out.TargetOffset = 0 // the target is the first flattened source
	return out, nil
}

// AnalyzeQuery analyzes a query expression: a plain SELECT or a compound
// SELECT chain.
func AnalyzeQuery(q ast.Query, cat *Catalog) (*Analyzed, error) {
	return AnalyzeQueryOuter(q, cat, nil)
}

// AnalyzeQueryOuter analyzes a query expression whose column references
// may also bind to the enclosing query scope (correlated subqueries).
func AnalyzeQueryOuter(q ast.Query, cat *Catalog, outer *OuterScope) (*Analyzed, error) {
	switch q := q.(type) {
	case *ast.SelectStmt:
		return AnalyzeOuter(q, cat, outer)
	case *ast.UnionStmt:
		return analyzeCompoundOuter(q, cat, outer)
	}
	return nil, fmt.Errorf("%w: unknown query type %T", ErrUnsupported, q)
}

// analyzeCompound analyzes each member of a compound SELECT independently
// and validates that all members produce the same number of columns. The
// result column names and affinities come from the first member (SQLite
// semantics).
func analyzeCompound(u *ast.UnionStmt, cat *Catalog) (*Analyzed, error) {
	return analyzeCompoundOuter(u, cat, nil)
}

func analyzeCompoundOuter(u *ast.UnionStmt, cat *Catalog, outer *OuterScope) (*Analyzed, error) {
	if u.With != nil {
		var err error
		cat, err = processWithClause(u.With, cat)
		if err != nil {
			return nil, err
		}
	}
	members, ops := u.Members()
	out := &Analyzed{Union: u, UnionOps: ops}
	for _, m := range members {
		ma, err := AnalyzeOuter(m, cat, outer)
		if err != nil {
			return nil, err
		}
		out.UnionMembers = append(out.UnionMembers, ma)
	}
	n := len(out.UnionMembers[0].OutputNames)
	for i, ma := range out.UnionMembers[1:] {
		if len(ma.OutputNames) != n {
			op := ops[i]
			return nil, fmt.Errorf("%w: SELECTs to the left and right of %s do not have the same number of result columns", ErrAnalyze, op)
		}
	}
	out.OutputNames = append(out.OutputNames, out.UnionMembers[0].OutputNames...)
	out.UnionAffinities = OutputAffinities(out.UnionMembers[0])
	out.UnionCollations = OutputCollations(out.UnionMembers[0])
	// Resolve compound ORDER BY terms against the first member's result
	// columns (SQLite: ordinals, output names, or expressions matching a
	// result expression of the first select).
	first := out.UnionMembers[0]
	for i, ot := range u.OrderBy {
		slot, err := resolveCompoundOrderTerm(ot.Expr, first)
		if err != nil {
			return nil, fmt.Errorf("%w: %d%s ORDER BY term does not match any column in the result set", ErrAnalyze, i+1, ordinalSuffix(i+1))
		}
		out.UnionOrderSlots = append(out.UnionOrderSlots, slot)
	}
	return out, nil
}

func ordinalSuffix(n int) string {
	if r := n % 100; r >= 11 && r <= 13 {
		return "th"
	}
	switch n % 10 {
	case 1:
		return "st"
	case 2:
		return "nd"
	case 3:
		return "rd"
	}
	return "th"
}

// resolveCompoundOrderTerm maps a compound ORDER BY expression to the
// output slot it refers to: an integer ordinal, a bare column name from
// the first select's output, or an expression textually matching one of
// the first select's result expressions. Returns -1 when unmatched.
func resolveCompoundOrderTerm(e ast.Expr, first *Analyzed) (int, error) {
	for {
		ce, ok := e.(*ast.CollateExpr)
		if !ok {
			break
		}
		e = ce.Expr
	}
	if lit, ok := e.(*ast.Literal); ok && lit.Kind == ast.LitInt {
		idx := int(lit.Int) - 1
		if idx < 0 || idx >= len(first.OutputCols) {
			return 0, fmt.Errorf("ORDER BY term out of range - should be between 1 and %d", len(first.OutputCols))
		}
		return idx, nil
	}
	if cr, ok := e.(*ast.ColumnRef); ok && cr.Table == "" {
		for i, name := range first.OutputNames {
			if strings.EqualFold(name, cr.Column) {
				return i, nil
			}
		}
		return 0, fmt.Errorf("no matching column %q", cr.Column)
	}
	txt := exprSQLText(e)
	if txt != "" {
		for i, rc := range first.OutputCols {
			if exprSQLText(rc.Expr) == txt {
				return i, nil
			}
		}
	}
	return 0, fmt.Errorf("no matching expression")
}

// ExprsIdentical reports whether two expressions render to the same SQL
// text (used to match projected expressions against GROUP BY entries,
// which the parser produces as distinct AST nodes).
func ExprsIdentical(a, b ast.Expr) bool {
	if a == nil || b == nil {
		return a == b
	}
	ta, tb := exprSQLText(a), exprSQLText(b)
	if ta == "" || tb == "" {
		return a == b
	}
	return ta == tb
}

// resolveWindowSpec fully resolves an OVER clause: it merges a named
// window base (if any), resolves the PARTITION BY / ORDER BY
// expressions, resolves frame offset expressions, and applies SQLite's
// default frame (RANGE UNBOUNDED PRECEDING..CURRENT ROW when an ORDER
// BY is present, the whole partition otherwise).
func resolveWindowSpec(over *ast.OverClause, rc *resolveContext) (*ast.OverClause, error) {
	if over.Base != "" {
		base := rc.windowDefs[strings.ToLower(over.Base)]
		if base == nil {
			return nil, fmt.Errorf("%w: no such window: %s", ErrAnalyze, over.Base)
		}
		merged := &ast.OverClause{
			PartitionBy: append([]ast.Expr(nil), base.PartitionBy...),
			OrderBy:     append([]ast.OrderTerm(nil), base.OrderBy...),
			Frame:       base.Frame,
		}
		if len(over.PartitionBy) > 0 {
			merged.PartitionBy = over.PartitionBy
		}
		if len(over.OrderBy) > 0 {
			merged.OrderBy = over.OrderBy
		}
		if over.Frame != nil {
			merged.Frame = over.Frame
		}
		over = merged
	}
	for i := range over.PartitionBy {
		if err := resolveExpr(over.PartitionBy[i], rc); err != nil {
			return nil, err
		}
	}
	for i := range over.OrderBy {
		if err := resolveExpr(over.OrderBy[i].Expr, rc); err != nil {
			return nil, err
		}
	}
	if over.Frame != nil {
		if over.Frame.Mode == ast.FrameRange {
			for _, b := range []*ast.FrameBound{&over.Frame.Start, &over.Frame.End} {
				if (b.Kind == ast.BoundNPreceding || b.Kind == ast.BoundNFollowing) && len(over.OrderBy) != 1 {
					return nil, fmt.Errorf("%w: RANGE with offset PRECEDING/FOLLOWING requires one ORDER BY expression", ErrAnalyze)
				}
			}
		}
		for _, b := range []*ast.FrameBound{&over.Frame.Start, &over.Frame.End} {
			if b.N != nil {
				if err := resolveExpr(b.N, rc); err != nil {
					return nil, err
				}
			}
		}
	} else {
		// Default frame.
		frame := &ast.WindowFrame{
			Mode:  ast.FrameRange,
			Start: ast.FrameBound{Kind: ast.BoundUnboundedPreceding},
			End:   ast.FrameBound{Kind: ast.BoundCurrentRow},
		}
		over.Frame = frame
	}
	return over, nil
}

// OutputAffinities derives the per-column affinity of an analyzed
// SELECT's result, used for compound row comparisons and CTE/view/subquery
// column typing (SQLite: the first member's affinities drive compounds).
func OutputAffinities(a *Analyzed) []Affinity {
	if len(a.UnionMembers) > 0 {
		return OutputAffinities(a.UnionMembers[0])
	}
	affs := make([]Affinity, len(a.OutputCols))
	for i, rc := range a.OutputCols {
		affs[i] = exprAffinity(rc.Expr)
	}
	return affs
}

// ColumnAffinities derives the SQLite expression affinity (sqlite3ExprAffinity)
// of an analyzed query's output columns: column references inherit their table
// column's affinity and CAST(x AS T) carries T's affinity, while bare literals
// and general expressions have AffinityNone.
func ColumnAffinities(a *Analyzed) []Affinity {
	if len(a.UnionMembers) > 0 {
		return ColumnAffinities(a.UnionMembers[0])
	}
	affs := make([]Affinity, len(a.OutputCols))
	for i, rc := range a.OutputCols {
		affs[i] = exprColumnAffinity(rc.Expr)
	}
	return affs
}

func exprColumnAffinity(e ast.Expr) Affinity {
	switch v := e.(type) {
	case *ast.ColumnRef:
		if v.Resolved != nil {
			return Affinity(v.Resolved.Affinity)
		}
	case *ast.CollateExpr:
		return exprColumnAffinity(v.Expr)
	case *ast.ParenExpr:
		return exprColumnAffinity(v.Expr)
	case *ast.FuncCall:
		if strings.EqualFold(v.Name, "CAST") && len(v.Args) == 2 {
			if lit, ok := v.Args[1].(*ast.Literal); ok {
				return AffinityForDeclType(lit.Str)
			}
		}
	}
	return AffinityNone
}

// OutputCollations derives the per-column collation sequence of an analyzed
// SELECT's result (empty string means BINARY).
func OutputCollations(a *Analyzed) []string {
	if len(a.UnionMembers) > 0 {
		return OutputCollations(a.UnionMembers[0])
	}
	colls := make([]string, len(a.OutputCols))
	for i, rc := range a.OutputCols {
		colls[i] = exprCollation(rc.Expr)
	}
	return colls
}

func exprAffinity(e ast.Expr) Affinity {
	switch v := e.(type) {
	case *ast.ColumnRef:
		if v.Resolved != nil {
			return Affinity(v.Resolved.Affinity)
		}
	case *ast.Literal:
		switch v.Kind {
		case ast.LitInt, ast.LitTrue, ast.LitFalse:
			return AffinityInteger
		case ast.LitFloat:
			return AffinityReal
		case ast.LitString:
			return AffinityText
		case ast.LitBlob:
			return AffinityBlob
		}
	case *ast.CollateExpr:
		return exprAffinity(v.Expr)
	case *ast.ParenExpr:
		return exprAffinity(v.Expr)
	case *ast.UnaryOp:
		return exprAffinity(v.Expr)
	}
	return AffinityNone
}

func exprCollation(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.CollateExpr:
		return v.Name
	case *ast.ColumnRef:
		if v.Resolved != nil {
			return v.Resolved.Collation
		}
	case *ast.ParenExpr:
		return exprCollation(v.Expr)
	case *ast.FuncCall:
		if strings.EqualFold(v.Name, "NULLIF") && len(v.Args) >= 1 {
			return exprCollation(v.Args[0])
		}
	}
	return ""
}

// ProcessWithClause pre-processes WITH CTE definitions and returns the
// augmented catalog (real tables plus the CTE tables). DML statements
// with a WITH prefix use it so INSERT-SELECT and subqueries can see the
// CTEs.
func ProcessWithClause(w *ast.WithClause, cat *Catalog) (*Catalog, error) {
	return processWithClause(w, cat)
}

// processWithClause pre-processes WITH CTE definitions. Each CTE is
// analyzed against the real catalog plus any previously resolved CTEs
// (earlier CTEs are visible to later ones); the resulting CTE tables are
// merged into a fresh catalog returned to the caller. Recursive CTE
// bodies are split by the parser into anchor + recursive term; the
// anchor must not reference the CTE itself (SQLite: "circular
// reference").
// MaxCTEs mirrors SQLite 3.55.0's SQLITE_LIMIT_CTES (default 50000),
// capping both CTE definitions and exponential nested CTE join expansions.
var MaxCTEs = 50000

// queryCTECost sums the expanded cursor cost of all CTE references inside q
// (including subqueries and joins), capping at limit+1 once exceeded.
func queryCTECost(q ast.Query, cat *Catalog, limit int) int {
	if q == nil || limit <= 0 {
		return 0
	}
	cost := 0
	add := func(n int) {
		cost += n
		if cost > limit+1 {
			cost = limit + 1
		}
	}
	var walkFrom func(ast.FromItem)
	var walkExpr func(ast.Expr)
	var walkQuery func(ast.Query)

	walkFrom = func(fi ast.FromItem) {
		if fi == nil || cost > limit {
			return
		}
		switch v := fi.(type) {
		case *ast.TableRef:
			if tbl := cat.Lookup(v.Name); tbl != nil && tbl.cteCost > 0 {
				add(tbl.cteCost)
			}
			for _, a := range v.Args {
				walkExpr(a)
			}
		case *ast.SubqueryRef:
			walkQuery(v.Query)
		case *ast.ParenJoinRef:
			walkFrom(v.Inner)
		case *ast.JoinExpr:
			walkFrom(v.Left)
			walkFrom(v.Right)
			walkExpr(v.On)
		}
	}
	walkExpr = func(e ast.Expr) {
		if e == nil || cost > limit {
			return
		}
		switch v := e.(type) {
		case *ast.UnaryOp:
			walkExpr(v.Expr)
		case *ast.BinaryOp:
			walkExpr(v.Left)
			walkExpr(v.Right)
		case *ast.ParenExpr:
			walkExpr(v.Expr)
		case *ast.CollateExpr:
			walkExpr(v.Expr)
		case *ast.IsNullExpr:
			walkExpr(v.Expr)
		case *ast.IsDistinctFromExpr:
			walkExpr(v.Left)
			walkExpr(v.Right)
		case *ast.BetweenExpr:
			walkExpr(v.Expr)
			walkExpr(v.Lower)
			walkExpr(v.Upper)
		case *ast.LikeExpr:
			walkExpr(v.Expr)
			walkExpr(v.Pattern)
			walkExpr(v.Escape)
		case *ast.MatchExpr:
			walkExpr(v.Expr)
			walkExpr(v.Pattern)
		case *ast.InListExpr:
			walkExpr(v.Expr)
			for _, x := range v.Values {
				walkExpr(x)
			}
		case *ast.RowExpr:
			for _, x := range v.Values {
				walkExpr(x)
			}
		case *ast.FuncCall:
			for _, a := range v.Args {
				walkExpr(a)
			}
			walkExpr(v.Filter)
		case *ast.CaseExpr:
			walkExpr(v.CaseExpr)
			for _, w := range v.Whens {
				walkExpr(w.When)
				walkExpr(w.Then)
			}
			walkExpr(v.Else)
		case *ast.SubqueryExpr:
			walkQuery(v.Query)
		case *ast.ExistsExpr:
			walkQuery(v.Query)
		case *ast.InSubqueryExpr:
			walkExpr(v.Expr)
			walkQuery(v.Query)
		}
	}
	walkQuery = func(sub ast.Query) {
		if sub == nil || cost > limit {
			return
		}
		switch s := sub.(type) {
		case *ast.SelectStmt:
			walkFrom(s.From)
			for _, c := range s.Cols {
				walkExpr(c.Expr)
			}
			walkExpr(s.Where)
			for _, g := range s.GroupBy {
				walkExpr(g)
			}
			walkExpr(s.Having)
			for _, o := range s.OrderBy {
				walkExpr(o.Expr)
			}
		case *ast.UnionStmt:
			if s.Left != nil {
				walkQuery(s.Left)
			}
			if s.Right != nil {
				walkQuery(s.Right)
			}
		}
	}
	walkQuery(q)
	return cost
}

func processWithClause(w *ast.WithClause, cat *Catalog) (*Catalog, error) {
	if MaxCTEs > 0 && len(w.CTEs) > MaxCTEs {
		return nil, fmt.Errorf("%w: too many CTEs", ErrAnalyze)
	}
	cteCat := &Catalog{
		tables:      make(map[string]*Table, len(cat.tables)),
		views:       cat.views,
		triggers:    cat.triggers,
		TempViews:   cat.TempViews,
		AttachedDBs: cat.AttachedDBs,
		activeViews: cat.activeViews,
	}
	for k, v := range cat.tables {
		cteCat.tables[k] = v
	}
	if cat.TempTables != nil {
		cteCat.TempTables = make(map[string]*Table, len(cat.TempTables))
		for k, v := range cat.TempTables {
			cteCat.TempTables[k] = v
		}
	}
	seen := make(map[string]bool)
	totalCost := 0
	for _, cte := range w.CTEs {
		lower := strings.ToLower(cte.Name)
		if seen[lower] {
			return nil, fmt.Errorf("%w: duplicate WITH table name: %s", ErrAnalyze, cte.Name)
		}
		seen[lower] = true
		recursive := cte.RecursiveQuery != nil
		if !recursive {
			// SQLite accepts a self-referencing UNION / UNION ALL compound CTE
			// even without the RECURSIVE keyword and treats it as recursive.
			if u, ok := cte.Query.(*ast.UnionStmt); ok {
				if anchor, rec, all, splitOK := u.SplitRecursiveCTE(cte.Name); splitOK {
					cte.Query = anchor
					cte.RecursiveQuery = rec
					cte.RecursiveAll = all
					recursive = true
				}
			}
		}
		if (w.Recursive || recursive) && queryReferencesTable(cte.Query, cte.Name) {
			return nil, fmt.Errorf("%w: circular reference: %s", ErrAnalyze, cte.Name)
		}
		// Compute expanded cursor cost before analyzing to stop exponential
		// nested CTE join DoS bombs (SQLite 3.55.0 SQLITE_LIMIT_CTES).
		thisCost := 1
		if MaxCTEs > 0 {
			thisCost += queryCTECost(cte.Query, cteCat, MaxCTEs)
			if cte.RecursiveQuery != nil {
				thisCost += queryCTECost(cte.RecursiveQuery, cteCat, MaxCTEs)
			}
			totalCost += thisCost
			if thisCost > MaxCTEs || totalCost > MaxCTEs {
				return nil, fmt.Errorf("%w: too many CTEs", ErrAnalyze)
			}
		}
		subAnalyzed, err := AnalyzeQuery(cte.Query, cteCat)
		if err != nil {
			return nil, fmt.Errorf("analyzing CTE %q: %w", cte.Name, err)
		}
		// Build a catalog.Table from the output columns. The anchor's
		// column affinities and collations carry over (SQLite types CTE
		// columns from the anchor).
		anchorAffs := ColumnAffinities(subAnalyzed)
		anchorColls := OutputCollations(subAnalyzed)
		cols := make([]Column, len(subAnalyzed.OutputNames))
		for j, name := range subAnalyzed.OutputNames {
			aff := AffinityNone
			if j < len(anchorAffs) {
				aff = anchorAffs[j]
			}
			var coll string
			if j < len(anchorColls) {
				coll = anchorColls[j]
			}
			cols[j] = Column{Name: name, Affinity: aff, Collation: coll}
		}
		// If explicit column aliases were given, use them (and must match count).
		if len(cte.Columns) > 0 {
			if len(cte.Columns) != len(subAnalyzed.OutputNames) {
				return nil, fmt.Errorf("%w: CTE %q expects %d columns; subquery outputs %d",
					ErrAnalyze, cte.Name, len(cte.Columns), len(subAnalyzed.OutputNames))
			}
			for j, name := range cte.Columns {
				cols[j].Name = name
			}
		}
		cteTable := &Table{
			Name:              cte.Name,
			Columns:           cols,
			RootPage:          0, // not a disk-backed table
			CTEQuery:          cte.Query,
			CTERecursiveQuery: cte.RecursiveQuery,
			CTERecursiveAll:   cte.RecursiveAll,
			CTEAnalyzed:       subAnalyzed,
			cteCost:           thisCost,
		}
		// A CTE shadows any TEMP or main table with the same name.
		if cteCat.TempTables != nil {
			delete(cteCat.TempTables, lower)
		}
		cteCat.AddTable(cteTable)
		// Analyze the recursive half against the catalog including self.
		if cte.RecursiveQuery != nil {
			var recAnalyzed *Analyzed
			if recU, ok := cte.RecursiveQuery.(*ast.UnionStmt); ok && len(recU.OrderBy) > 0 {
				recCopy := *recU
				recCopy.OrderBy = nil
				recAnalyzed, err = AnalyzeQuery(&recCopy, cteCat)
				if err == nil {
					recAnalyzed.Union = recU
					firstAnchor := subAnalyzed
					if len(subAnalyzed.UnionMembers) > 0 {
						firstAnchor = subAnalyzed.UnionMembers[0]
					}
					for oi, ot := range recU.OrderBy {
						slot, oerr := resolveCompoundOrderTerm(ot.Expr, firstAnchor)
						if oerr != nil {
							err = fmt.Errorf("%w: %d%s ORDER BY term does not match any column in the result set", ErrAnalyze, oi+1, ordinalSuffix(oi+1))
							break
						}
						recAnalyzed.UnionOrderSlots = append(recAnalyzed.UnionOrderSlots, slot)
					}
				}
			} else {
				recAnalyzed, err = AnalyzeQuery(cte.RecursiveQuery, cteCat)
			}
			if err != nil {
				return nil, fmt.Errorf("analyzing recursive CTE %q: %w", cte.Name, err)
			}
			if len(recAnalyzed.OutputNames) != len(cols) {
				return nil, fmt.Errorf("%w: recursive CTE %q expects %d columns; recursive term outputs %d",
					ErrAnalyze, cte.Name, len(cols), len(recAnalyzed.OutputNames))
			}
			cteTable.CTERecursiveAnalyzed = recAnalyzed
		}
	}
	return cteCat, nil
}

// queryReferencesTable reports whether any FROM source of the query
// (including compound members) is a bare reference to the named table.
func queryReferencesTable(q ast.Query, name string) bool {
	var check func(fi ast.FromItem) bool
	check = func(fi ast.FromItem) bool {
		switch v := fi.(type) {
		case *ast.TableRef:
			return strings.EqualFold(v.Name, name)
		case *ast.ParenJoinRef:
			return check(v.Inner)
		case *ast.JoinExpr:
			return check(v.Left) || check(v.Right)
		}
		return false
	}
	var scan func(m *ast.SelectStmt) bool
	scan = func(m *ast.SelectStmt) bool {
		if m.From != nil && check(m.From) {
			return true
		}
		return false
	}
	switch q := q.(type) {
	case *ast.SelectStmt:
		return scan(q)
	case *ast.UnionStmt:
		members, _ := q.Members()
		for _, m := range members {
			if scan(m) {
				return true
			}
		}
	}
	return false
}

// lookupTableFunc finds a registered table-valued function by name,
// case-insensitively (SQLite function names are case-insensitive).
func lookupTableFunc(name string) (vtab.FuncTable, bool) {
	for fn, mod := range vtab.TableFuncs {
		if strings.EqualFold(fn, name) {
			return mod, true
		}
	}
	return nil, false
}

// expandViewTable analyzes view against cat with circular-reference protection
// and returns a synthetic Table representing the expanded view.
func expandViewTable(view *View, name, schemaKey string, cat *Catalog) (*Table, error) {
	viewKey := schemaKey + "." + strings.ToLower(view.Name)
	if cat.activeViews[viewKey] {
		return nil, fmt.Errorf("%w: view %s is circularly defined", ErrAnalyze, name)
	}
	nextActive := make(map[string]bool, len(cat.activeViews)+1)
	for k, v := range cat.activeViews {
		nextActive[k] = v
	}
	nextActive[viewKey] = true
	viewCat := *cat
	viewCat.activeViews = nextActive

	viewAnalyzed, err := AnalyzeQuery(view.Stmt, &viewCat)
	if err != nil {
		return nil, fmt.Errorf("view %q: %w", name, err)
	}
	// A declared column list must match the SELECT's output width
	// exactly (SQLite reports the mismatch lazily, at query time).
	if len(view.Columns) > 0 && len(view.Columns) != len(viewAnalyzed.OutputNames) {
		return nil, fmt.Errorf("expected %d columns for '%s' but got %d",
			len(view.Columns), name, len(viewAnalyzed.OutputNames))
	}
	// Build a synthetic Table from the view's output columns; the
	// declared column list overrides the inferred names.
	viewAffs := ColumnAffinities(viewAnalyzed)
	viewColls := OutputCollations(viewAnalyzed)
	cols := make([]Column, len(viewAnalyzed.OutputNames))
	for i, colName := range viewAnalyzed.OutputNames {
		if i < len(view.Columns) && view.Columns[i] != "" {
			colName = view.Columns[i]
		}
		aff := AffinityNone
		if i < len(viewAffs) {
			aff = viewAffs[i]
		}
		var coll string
		if i < len(viewColls) {
			coll = viewColls[i]
		}
		cols[i] = Column{Name: colName, Affinity: aff, Collation: coll}
	}
	return &Table{
		Name:        name,
		Columns:     cols,
		RootPage:    0,
		CTEQuery:    view.Stmt, // planner uses this
		CTEAnalyzed: viewAnalyzed,
	}, nil
}

// flattenFromItem walks the FROM tree left-to-right and populates rc with
// (sources, aliases, offsets). Duplicate aliases are rejected here so
// resolveColumn can't silently pick the wrong side.
func flattenFromItem(fi ast.FromItem, cat *Catalog, rc *resolveContext) error {
	if rc.fromSources == nil {
		rc.fromSources = make(map[ast.FromItem][]int)
	}
	switch v := fi.(type) {
	case *ast.TableRef:
		var t *Table
		nameLower := strings.ToLower(v.Name)
		if v.Schema != "" {
			schemaLower := strings.ToLower(v.Schema)
			switch schemaLower {
			case "temp":
				if cat.TempTables != nil {
					t = cat.TempTables[nameLower]
				}
				if t == nil && cat.TempViews != nil {
					if view := cat.TempViews[nameLower]; view != nil {
						var err error
						t, err = expandViewTable(view, v.Name, "temp", cat)
						if err != nil {
							return err
						}
					}
				}
			case "main":
				t = cat.tables[nameLower]
				if t == nil {
					if view := cat.views[nameLower]; view != nil {
						var err error
						t, err = expandViewTable(view, v.Name, "main", cat)
						if err != nil {
							return err
						}
					}
				}
			default:
				if cat.AttachedDBs != nil {
					if adbCat := cat.AttachedDBs[schemaLower]; adbCat != nil {
						if found := adbCat.Lookup(v.Name); found != nil {
							// Clone *Table so we never mutate shared catalog entries.
							tCopy := *found
							tCopy.SourceDB = schemaLower
							t = &tCopy
						}
					}
				}
			}
			if t == nil {
				return fmt.Errorf("%w: %s.%s", ErrTableNotFound, v.Schema, v.Name)
			}
		} else {
			t = cat.Lookup(v.Name)
			if t == nil && v.Args != nil {
				// Table-valued function: FROM json_each('...', '$'). The
				// module supplies the schema; arguments are evaluated by the
				// executor at plan time.
				if mod, ok := lookupTableFunc(v.Name); ok {
					schema := mod.Schema()
					t = &Table{Name: v.Name, Virtual: true, VirtualTbl: mod, FuncArgs: v.Args, FuncCatalog: cat}
					for i, n := range schema.Names {
						affStr := ""
						if i < len(schema.Affinity) {
							affStr = schema.Affinity[i]
						}
						aff := AffinityForDeclType(affStr)
						col := Column{Name: n, DeclType: affStr, Affinity: aff}
						t.Columns = append(t.Columns, col)
					}
				}
			}
			if t == nil {
				var view *View
				schemaKey := "main"
				if cat.TempViews != nil {
					if tv, ok := cat.TempViews[nameLower]; ok {
						view = tv
						schemaKey = "temp"
					}
				}
				if view == nil {
					view = cat.views[nameLower]
				}
				if view == nil {
					return fmt.Errorf("%w: %s", ErrTableNotFound, v.Name)
				}
				var err error
				t, err = expandViewTable(view, v.Name, schemaKey, cat)
				if err != nil {
					return err
				}
			}
		}
		alias := v.Alias
		if alias == "" {
			alias = v.Name
		}
		if rc.findAlias(alias) >= 0 {
			return fmt.Errorf("%w: duplicate table alias %s", ErrAmbiguous, alias)
		}
		off := 0
		if len(rc.offsets) > 0 {
			last := rc.offsets[len(rc.offsets)-1]
			off = last + sourceWidth(rc.sources[len(rc.sources)-1])
		}
		idx := len(rc.sources)
		rc.sources = append(rc.sources, t)
		rc.aliases = append(rc.aliases, alias)
		rc.offsets = append(rc.offsets, off)
		rc.fromSources[v] = []int{idx}
		return nil
	case *ast.SubqueryRef:
		// analyze subquery and build virtual table like a CTE.
		subAnalyzed, err := AnalyzeQuery(v.Query, cat)
		if err != nil {
			return fmt.Errorf("subquery %q: %w", v.Alias, err)
		}
		subAffs := ColumnAffinities(subAnalyzed)
		subColls := OutputCollations(subAnalyzed)
		cols := make([]Column, len(subAnalyzed.OutputNames))
		for i, name := range subAnalyzed.OutputNames {
			aff := AffinityNone
			if i < len(subAffs) {
				aff = subAffs[i]
			}
			var coll string
			if i < len(subColls) {
				coll = subColls[i]
			}
			cols[i] = Column{Name: name, Affinity: aff, Collation: coll}
		}
		t := &Table{
			Name:        v.Alias,
			Columns:     cols,
			RootPage:    0,
			CTEQuery:    v.Query,
			CTEAnalyzed: subAnalyzed,
		}
		alias := v.Alias
		if alias == "" {
			// SQLite allows unaliased subqueries in FROM; their columns are
			// reachable only unqualified. Use an inert unique placeholder so
			// offset bookkeeping stays consistent without polluting name
			// resolution.
			alias = fmt.Sprintf("__subq_%d", len(rc.sources))
			t.Name = alias
		}
		if rc.findAlias(alias) >= 0 {
			return fmt.Errorf("%w: duplicate table alias %s", ErrAmbiguous, alias)
		}
		off := 0
		if len(rc.offsets) > 0 {
			last := rc.offsets[len(rc.offsets)-1]
			off = last + sourceWidth(rc.sources[len(rc.sources)-1])
		}
		idx := len(rc.sources)
		rc.sources = append(rc.sources, t)
		rc.aliases = append(rc.aliases, alias)
		rc.offsets = append(rc.offsets, off)
		rc.fromSources[v] = []int{idx}
		return nil
	case *ast.ValuesRef:
		// VALUES rows are constant expressions evaluated without access to
		// the enclosing FROM scope (SQLite: correlated refs are an error).
		width := 0
		if len(v.Rows) > 0 {
			width = len(v.Rows[0])
		}
		for _, row := range v.Rows {
			if len(row) != width {
				return fmt.Errorf("all VALUES must have the same number of terms")
			}
			vr := &resolveContext{}
			for _, e := range row {
				if err := resolveExpr(e, vr); err != nil {
					return err
				}
			}
		}
		cols := make([]Column, width)
		for i := range cols {
			cols[i] = Column{Name: fmt.Sprintf("column%d", i+1), Affinity: AffinityNone}
		}
		alias := v.Alias
		if alias == "" {
			alias = fmt.Sprintf("__values_%d", len(rc.sources))
		}
		if rc.findAlias(alias) >= 0 {
			return fmt.Errorf("%w: duplicate table alias %s", ErrAmbiguous, alias)
		}
		off := 0
		if len(rc.offsets) > 0 {
			last := rc.offsets[len(rc.offsets)-1]
			off = last + sourceWidth(rc.sources[len(rc.sources)-1])
		}
		idx := len(rc.sources)
		t := &Table{Name: alias, Columns: cols, RootPage: 0, Values: v.Rows}
		rc.sources = append(rc.sources, t)
		rc.aliases = append(rc.aliases, alias)
		rc.offsets = append(rc.offsets, off)
		rc.fromSources[v] = []int{idx}
		return nil

	case *ast.JoinExpr:
		// RIGHT JOIN swaps the physical source order so the preserved
		// (right) side comes first and SlotIndex matches the exec row
		// layout NestedLoopJoin produces (left child = preserved side).
		if v.Type == ast.JoinRight {
			if err := flattenFromItem(v.Right, cat, rc); err != nil {
				return err
			}
			if err := flattenFromItem(v.Left, cat, rc); err != nil {
				return err
			}
		} else {
			if err := flattenFromItem(v.Left, cat, rc); err != nil {
				return err
			}
			if err := flattenFromItem(v.Right, cat, rc); err != nil {
				return err
			}
		}
		leftSIs := rc.fromSources[v.Left]
		rightSIs := rc.fromSources[v.Right]
		combined := make([]int, 0, len(leftSIs)+len(rightSIs))
		combined = append(combined, leftSIs...)
		combined = append(combined, rightSIs...)
		rc.fromSources[v] = combined
		return nil
	case *ast.ParenJoinRef:
		if err := flattenFromItem(v.Inner, cat, rc); err != nil {
			return err
		}
		innerSIs := rc.fromSources[v.Inner]
		rc.fromSources[v] = innerSIs
		if v.Alias != "" {
			rc.aliasGroups[strings.ToLower(v.Alias)] = append([]int(nil), innerSIs...)
		}
		return nil
	}
	return fmt.Errorf("%w: unhandled FromItem type %T", ErrUnsupported, fi)
}

// resolveJoinOn walks the FROM tree and resolves each JoinExpr's ON
// expression against the full resolve context. USING is expanded here into
// an equivalent ON expression, using the rightmost left-subtree source
// that owns each column (SQLite semantics; also the most useful default
// when both sides carry the same column name).
//
// SQLite scopes a join's ON clause to the join's own subtree: the sources
// of the two operands, and nothing outside them (so the inner join of
// `a JOIN (b JOIN c ON ...)` cannot see `a`). Resolution runs against the
// full source list (the SlotIndexes must stay global), so afterwards every
// resolved column is checked to lie inside the join's own leaf range.
func resolveJoinOn(fi ast.FromItem, rc *resolveContext) error {
	ranges := make(map[*ast.JoinExpr][2]int)
	pos := 0
	collectJoinRanges(fi, &pos, ranges)
	return resolveJoinOnTree(fi, rc, ranges)
}

func resolveJoinOnTree(fi ast.FromItem, rc *resolveContext, ranges map[*ast.JoinExpr][2]int) error {
	switch v := fi.(type) {
	case *ast.ParenJoinRef:
		return resolveJoinOnTree(v.Inner, rc, ranges)
	case *ast.JoinExpr:
		return resolveJoinOnExpr(v, rc, ranges)
	}
	return nil
}

// collectJoinRanges walks the FROM tree in the same order flattenFromItem
// uses (including the RIGHT JOIN physical swap) and records each
// JoinExpr's leaf range [start, end) — the source indices in rc.sources
// that belong to that join's own subtree.
func collectJoinRanges(fi ast.FromItem, pos *int, out map[*ast.JoinExpr][2]int) [2]int {
	switch v := fi.(type) {
	case *ast.TableRef, *ast.SubqueryRef, *ast.ValuesRef:
		i := *pos
		*pos++
		return [2]int{i, i + 1}
	case *ast.ParenJoinRef:
		return collectJoinRanges(v.Inner, pos, out)
	case *ast.JoinExpr:
		var start int
		if v.Type == ast.JoinRight {
			start = collectJoinRanges(v.Right, pos, out)[0]
			collectJoinRanges(v.Left, pos, out)
		} else {
			start = collectJoinRanges(v.Left, pos, out)[0]
			collectJoinRanges(v.Right, pos, out)
		}
		r := [2]int{start, *pos}
		out[v] = r
		return r
	}
	return [2]int{}
}

func resolveJoinOnExpr(je *ast.JoinExpr, rc *resolveContext, ranges map[*ast.JoinExpr][2]int) error {
	if err := resolveJoinOnTree(je.Left, rc, ranges); err != nil {
		return err
	}
	if err := resolveJoinOnTree(je.Right, rc, ranges); err != nil {
		return err
	}
	expandedUsing := false
	if je.Natural {
		expanded, err := expandNatural(je, rc)
		if err != nil {
			return err
		}
		je.On = expanded
		expandedUsing = true
	}
	if je.On == nil && len(je.Using) > 0 {
		expanded, err := expandUsing(je, rc)
		if err != nil {
			return err
		}
		je.On = expanded
		expandedUsing = true
	}
	if je.On == nil {
		return fmt.Errorf("%w: JOIN without ON or USING", ErrUnsupported)
	}
	if !expandedUsing {
		rc.suppressJoinCoalesce = true
		err := resolveExpr(je.On, rc)
		rc.suppressJoinCoalesce = false
		if err != nil {
			return err
		}
	}
	if exprHasAggregate(je.On) {
		return fmt.Errorf("%w: aggregate not allowed in JOIN ON", ErrAggregate)
	}
	// ON must only reference the join's own subtree.
	if rng, ok := ranges[je]; ok {
		if err := checkJoinOnScope(je.On, rng[0], rng[1]); err != nil {
			return err
		}
	}
	return nil
}

// checkJoinOnScope verifies that every local column reference in the expression
// resolves to a source in [start, end). Correlated outer references and
// subquery bodies are separately scoped and exempt.
func checkJoinOnScope(e ast.Expr, start, end int) error {
	if e == nil {
		return nil
	}
	switch v := e.(type) {
	case *ast.ColumnRef:
		if v.Resolved != nil && !v.Resolved.Outer && (v.Resolved.TableIndex < start || v.Resolved.TableIndex >= end) {
			if v.Table != "" {
				return fmt.Errorf("%w: %s.%s", ErrColumnNotFound, v.Table, v.Column)
			}
			return fmt.Errorf("%w: %s", ErrColumnNotFound, v.Column)
		}
	case *ast.ParenExpr:
		return checkJoinOnScope(v.Expr, start, end)
	case *ast.UnaryOp:
		return checkJoinOnScope(v.Expr, start, end)
	case *ast.BinaryOp:
		if err := checkJoinOnScope(v.Left, start, end); err != nil {
			return err
		}
		return checkJoinOnScope(v.Right, start, end)
	case *ast.IsNullExpr:
		return checkJoinOnScope(v.Expr, start, end)
	case *ast.IsDistinctFromExpr:
		if err := checkJoinOnScope(v.Left, start, end); err != nil {
			return err
		}
		return checkJoinOnScope(v.Right, start, end)
	case *ast.InListExpr:
		if err := checkJoinOnScope(v.Expr, start, end); err != nil {
			return err
		}
		for _, x := range v.Values {
			if err := checkJoinOnScope(x, start, end); err != nil {
				return err
			}
		}
	case *ast.InSubqueryExpr:
		return checkJoinOnScope(v.Expr, start, end)
	case *ast.BetweenExpr:
		for _, x := range []ast.Expr{v.Expr, v.Lower, v.Upper} {
			if err := checkJoinOnScope(x, start, end); err != nil {
				return err
			}
		}
	case *ast.LikeExpr:
		if err := checkJoinOnScope(v.Expr, start, end); err != nil {
			return err
		}
		if err := checkJoinOnScope(v.Pattern, start, end); err != nil {
			return err
		}
		return checkJoinOnScope(v.Escape, start, end)
	case *ast.FuncCall:
		for _, x := range v.Args {
			if err := checkJoinOnScope(x, start, end); err != nil {
				return err
			}
		}
		if err := checkJoinOnScope(v.Filter, start, end); err != nil {
			return err
		}
		if v.Over != nil {
			for _, x := range v.Over.PartitionBy {
				if err := checkJoinOnScope(x, start, end); err != nil {
					return err
				}
			}
			for _, o := range v.Over.OrderBy {
				if err := checkJoinOnScope(o.Expr, start, end); err != nil {
					return err
				}
			}
		}
	case *ast.CaseExpr:
		if err := checkJoinOnScope(v.CaseExpr, start, end); err != nil {
			return err
		}
		for _, w := range v.Whens {
			if err := checkJoinOnScope(w.When, start, end); err != nil {
				return err
			}
			if err := checkJoinOnScope(w.Then, start, end); err != nil {
				return err
			}
		}
		return checkJoinOnScope(v.Else, start, end)
	case *ast.CollateExpr:
		return checkJoinOnScope(v.Expr, start, end)
	case *ast.RowExpr:
		for _, x := range v.Values {
			if err := checkJoinOnScope(x, start, end); err != nil {
				return err
			}
		}
	case *ast.MatchExpr:
		if err := checkJoinOnScope(v.Expr, start, end); err != nil {
			return err
		}
		return checkJoinOnScope(v.Pattern, start, end)
	case *ast.Literal, *ast.Param, *ast.SubqueryExpr, *ast.ExistsExpr:
		// Leaf, or a separately-scoped subquery body.
	}
	return nil
}

// naturalCommonColumns computes the sorted intersection of column names
// across je.Left's sources and je.Right's sources.
func naturalCommonColumns(je *ast.JoinExpr, rc *resolveContext) []string {
	rightCols := make(map[string]bool)
	for _, si := range rc.fromSources[je.Right] {
		for _, c := range rc.sources[si].Columns {
			rightCols[strings.ToLower(c.Name)] = true
		}
	}
	leftCols := make(map[string]bool)
	for _, si := range rc.fromSources[je.Left] {
		for _, c := range rc.sources[si].Columns {
			leftCols[strings.ToLower(c.Name)] = true
		}
	}
	var common []string
	for c := range leftCols {
		if rightCols[c] {
			common = append(common, c)
		}
	}
	sort.Strings(common)
	return common
}

// expandNatural computes the intersection of column names between the
// left-subtree sources and right-subtree sources, then builds the equivalent
// USING list and delegates to expandUsing.
func expandNatural(je *ast.JoinExpr, rc *resolveContext) (ast.Expr, error) {
	common := naturalCommonColumns(je, rc)
	if len(common) == 0 {
		// SQLite treats NATURAL JOIN with no shared column names as a
		// CROSS JOIN: the ON clause degenerates to a constant true.
		return &ast.Literal{Kind: ast.LitInt, Int: 1}, nil
	}
	je.Using = common
	return expandUsing(je, rc)
}

// expandUsing turns je.Using into `preserved.c = optional.c AND ...`,
// pre-resolving each operand so nested FULL OUTER JOINs preserve AltSlots.
// For INNER/LEFT/FULL joins the preserved side is je.Left and the optional
// side is je.Right; for RIGHT joins they are swapped.
func expandUsing(je *ast.JoinExpr, rc *resolveContext) (ast.Expr, error) {
	presItem, optItem := je.Left, je.Right
	presSIs := rc.fromSources[je.Left]
	optSIs := rc.fromSources[je.Right]
	if je.Type == ast.JoinRight {
		presItem, optItem = optItem, presItem
		presSIs, optSIs = optSIs, presSIs
	}

	var conj ast.Expr
	for _, col := range je.Using {
		leftRef, err := usingOperandExpr(presItem, presSIs, col, rc)
		if err != nil {
			return nil, err
		}
		rightRef, err := usingOperandExpr(optItem, optSIs, col, rc)
		if err != nil {
			return nil, err
		}
		eq := &ast.BinaryOp{
			Op:    "=",
			Left:  leftRef,
			Right: rightRef,
		}
		if conj == nil {
			conj = eq
		} else {
			conj = &ast.BinaryOp{Op: "AND", Left: conj, Right: eq}
		}
	}
	return conj, nil
}

func usingOperandExpr(item ast.FromItem, sis []int, col string, rc *resolveContext) (*ast.ColumnRef, error) {
	if jc, ok := rc.subtreeJoinCols[item][strings.ToLower(col)]; ok {
		colDef := rc.sources[jc.TableIndex].Columns[jc.ColIndex]
		return &ast.ColumnRef{
			Table:  rc.aliases[jc.TableIndex],
			Column: col,
			Resolved: &ast.ResolvedColumn{
				TableIndex: jc.TableIndex,
				ColIndex:   jc.ColIndex,
				SlotIndex:  jc.SlotIndex,
				Name:       colDef.Name,
				Affinity:   uint8(colDef.Affinity),
				Collation:  colDef.Collation,
				AltSlots:   append([]int(nil), jc.AltSlots...),
			},
		}, nil
	}
	si, ci, err := findRightmostColumnSource(sis, col, rc)
	if err != nil {
		return nil, err
	}
	colDef := rc.sources[si].Columns[ci]
	return &ast.ColumnRef{
		Table:  rc.aliases[si],
		Column: col,
		Resolved: &ast.ResolvedColumn{
			TableIndex: si,
			ColIndex:   ci,
			SlotIndex:  rc.offsets[si] + ci,
			Name:       colDef.Name,
			Affinity:   uint8(colDef.Affinity),
			Collation:  colDef.Collation,
		},
	}, nil
}

// findRightmostColumnSource picks the rightmost source index in sis whose
// underlying table declares col, returning (sourceIdx, colIdx, nil).
func findRightmostColumnSource(sis []int, col string, rc *resolveContext) (int, int, error) {
	for i := len(sis) - 1; i >= 0; i-- {
		si := sis[i]
		if ci, err := columnIndex(rc.sources, si, col); err == nil {
			return si, ci, nil
		}
	}
	return 0, 0, fmt.Errorf("%w: USING column %s not found", ErrColumnNotFound, col)
}

// tableHasColumn reports whether t declares a column with the given name
// (case-insensitive).
func tableHasColumn(t *Table, name string) bool {
	lower := strings.ToLower(name)
	for _, c := range t.Columns {
		if strings.ToLower(c.Name) == lower {
			return true
		}
	}
	return false
}

// resolveExpr walks expr and binds every ColumnRef.Resolved.
func resolveExpr(e ast.Expr, rc *resolveContext) error {
	switch v := e.(type) {
	case nil, *ast.Literal, *ast.Param, *ast.ExistsExpr, *ast.SubqueryExpr:
		return nil
	case *ast.InSubqueryExpr:
		// The operand references the outer query's columns; the subquery
		// itself is analyzed separately by the planner.
		return resolveExpr(v.Expr, rc)
	case *ast.CollateExpr:
		return resolveExpr(v.Expr, rc)
	case *ast.RowExpr:
		for _, x := range v.Values {
			if err := resolveExpr(x, rc); err != nil {
				return err
			}
		}
		return nil
	case *ast.CaseExpr:
		if v.CaseExpr != nil {
			if err := resolveExpr(v.CaseExpr, rc); err != nil {
				return err
			}
		}
		for i := range v.Whens {
			if err := resolveExpr(v.Whens[i].When, rc); err != nil {
				return err
			}
			if err := resolveExpr(v.Whens[i].Then, rc); err != nil {
				return err
			}
		}
		if v.Else != nil {
			return resolveExpr(v.Else, rc)
		}
		return nil
	case *ast.ColumnRef:
		return resolveColumn(v, rc)
	case *ast.UnaryOp:
		return resolveExpr(v.Expr, rc)
	case *ast.BinaryOp:
		if err := resolveExpr(v.Left, rc); err != nil {
			return err
		}
		return resolveExpr(v.Right, rc)
	case *ast.IsNullExpr:
		return resolveExpr(v.Expr, rc)
	case *ast.IsDistinctFromExpr:
		if err := resolveExpr(v.Left, rc); err != nil {
			return err
		}
		return resolveExpr(v.Right, rc)
	case *ast.InListExpr:
		if err := resolveExpr(v.Expr, rc); err != nil {
			return err
		}
		for _, x := range v.Values {
			if err := resolveExpr(x, rc); err != nil {
				return err
			}
		}
		return nil
	case *ast.BetweenExpr:
		if err := resolveExpr(v.Expr, rc); err != nil {
			return err
		}
		if err := resolveExpr(v.Lower, rc); err != nil {
			return err
		}
		return resolveExpr(v.Upper, rc)
	case *ast.LikeExpr:
		if err := resolveExpr(v.Expr, rc); err != nil {
			return err
		}
		if err := resolveExpr(v.Pattern, rc); err != nil {
			return err
		}
		return resolveExpr(v.Escape, rc)

	case *ast.MatchExpr:
		// MATCH: the left-hand side must resolve to a column of an FTS
		// virtual table (validated by the planner/executor); resolve both
		// sides like a binary operator.
		if err := resolveExpr(v.Expr, rc); err != nil {
			return err
		}
		return resolveExpr(v.Pattern, rc)

	case *ast.ParenExpr:
		return resolveExpr(v.Expr, rc)
	case *ast.FuncCall:
		// Window function: validate and resolve. Only ROW_NUMBER().
		if v.Over != nil {
			if !IsWindowFunc(v.Name) && !IsAggregateFunc(v.Name) {
				return fmt.Errorf("%w: %s is not a window function", ErrUnknownFunc, v.Name)
			}
			name := strings.ToUpper(v.Name)
			if name == "ROW_NUMBER" || name == "RANK" || name == "DENSE_RANK" ||
				name == "PERCENT_RANK" || name == "CUME_DIST" {
				if len(v.Args) != 0 {
					return fmt.Errorf("%w: %s takes no arguments", ErrAggregate, name)
				}
			} else if name == "LAG" || name == "LEAD" {
				if len(v.Args) < 1 || len(v.Args) > 3 {
					return fmt.Errorf("%w: %s expects 1-3 arguments", ErrAggregate, name)
				}
				for _, a := range v.Args {
					if err := resolveExpr(a, rc); err != nil {
						return err
					}
				}
			} else if name == "NTILE" {
				if len(v.Args) != 1 {
					return fmt.Errorf("%w: NTILE expects 1 argument", ErrAggregate)
				}
				if err := resolveExpr(v.Args[0], rc); err != nil {
					return err
				}
			} else if name == "FIRST_VALUE" || name == "LAST_VALUE" {
				if len(v.Args) != 1 {
					return fmt.Errorf("%w: %s expects 1 argument", ErrAggregate, name)
				}
				if err := resolveExpr(v.Args[0], rc); err != nil {
					return err
				}
			} else if name == "NTH_VALUE" {
				if len(v.Args) != 2 {
					return fmt.Errorf("%w: NTH_VALUE expects 2 arguments", ErrAggregate)
				}
				for _, a := range v.Args {
					if err := resolveExpr(a, rc); err != nil {
						return err
					}
				}
			} else if IsAggregateFunc(v.Name) {
				// Aggregate over a window (sum(x) OVER ...): the
				// argument, aggregate ORDER BY and FILTER expressions
				// are ordinary expressions resolved against the source.
				if v.Distinct {
					return fmt.Errorf("%w: DISTINCT is not supported for window functions", ErrAggregate)
				}
				for _, a := range v.Args {
					if err := resolveExpr(a, rc); err != nil {
						return err
					}
				}
				for i := range v.OrderBy {
					if err := resolveExpr(v.OrderBy[i].Expr, rc); err != nil {
						return err
					}
				}
				if v.Filter != nil {
					if err := resolveExpr(v.Filter, rc); err != nil {
						return err
					}
				}
			}
			// Resolve the OVER clause: merge with a named window base,
			// then resolve PARTITION BY / ORDER BY / frame expressions.
			resolved, err := resolveWindowSpec(v.Over, rc)
			if err != nil {
				return err
			}
			v.Over = resolved
			return nil
		}
		if v.Star {
			if strings.ToUpper(v.Name) != "COUNT" {
				return fmt.Errorf("%w: %s(*)", ErrAggregate, v.Name)
			}
			if v.Filter != nil {
				if err := resolveExpr(v.Filter, rc); err != nil {
					return err
				}
			}
			return nil
		}
		for i := range v.OrderBy {
			if err := resolveExpr(v.OrderBy[i].Expr, rc); err != nil {
				return err
			}
		}
		if IsAggregateFunc(v.Name) && !IsScalarMinMax(v.Name, len(v.Args)) {
			maxArgs := 1
			minArgs := 1
			if strings.EqualFold(v.Name, "GROUP_CONCAT") {
				maxArgs = 2
			}
			if strings.EqualFold(v.Name, "STRING_AGG") {
				// string_agg(x, sep): the separator is required.
				minArgs = 2
				maxArgs = 2
			}
			if strings.EqualFold(v.Name, "JSON_GROUP_OBJECT") || strings.EqualFold(v.Name, "JSONB_GROUP_OBJECT") {
				// json_group_object(label, value).
				minArgs = 2
				maxArgs = 2
			}
			if len(v.Args) < minArgs || len(v.Args) > maxArgs {
				return fmt.Errorf("%w: %s expects %d arguments, got %d",
					ErrAggregate, v.Name, minArgs, len(v.Args))
			}
			// DISTINCT aggregates must have exactly one argument
			// (SQLite: "DISTINCT aggregates must have exactly one
			// argument").
			if v.Distinct && len(v.Args) != 1 {
				return fmt.Errorf("%w: DISTINCT aggregates must have exactly one argument", ErrAggregate)
			}
			for _, arg := range v.Args {
				if err := resolveExpr(arg, rc); err != nil {
					return err
				}
			}
			if v.Filter != nil {
				if err := resolveExpr(v.Filter, rc); err != nil {
					return err
				}
			}
			return nil
		}
		if strings.EqualFold(v.Name, "RAISE") {
			// RAISE(action[, message]): the action is a keyword (ABORT,
			// FAIL, IGNORE, ROLLBACK), not a column reference. Arguments
			// are validated by the executor.
			return nil
		}
		if minA, maxA, ok := scalarArityOf(v.Name); ok {
			if v.Distinct {
				return fmt.Errorf("%w: DISTINCT not allowed on scalar %s", ErrAggregate, v.Name)
			}
			if len(v.Args) < minA || (maxA != -1 && len(v.Args) > maxA) {
				return fmt.Errorf("%w: %s expects %d..%d args, got %d",
					ErrAggregate, v.Name, minA, maxA, len(v.Args))
			}
			for _, a := range v.Args {
				if err := resolveExpr(a, rc); err != nil {
					return err
				}
			}
			return nil
		}
		return fmt.Errorf("%w: %s", ErrUnknownFunc, v.Name)
	}
	return fmt.Errorf("%w: unhandled expr type %T", ErrUnsupported, e)
}

// exprHasWindow reports whether e contains a window function call.
func exprHasWindow(e ast.Expr) bool {
	switch v := e.(type) {
	case nil, *ast.Literal, *ast.Param, *ast.ColumnRef:
		return false
	case *ast.FuncCall:
		if v.Over != nil {
			return true
		}
		for _, a := range v.Args {
			if exprHasWindow(a) {
				return true
			}
		}
		if exprHasWindow(v.Filter) {
			return true
		}
		for _, o := range v.OrderBy {
			if exprHasWindow(o.Expr) {
				return true
			}
		}
		return false
	case *ast.UnaryOp:
		return exprHasWindow(v.Expr)
	case *ast.BinaryOp:
		return exprHasWindow(v.Left) || exprHasWindow(v.Right)
	case *ast.IsNullExpr:
		return exprHasWindow(v.Expr)
	case *ast.IsDistinctFromExpr:
		return exprHasWindow(v.Left) || exprHasWindow(v.Right)
	case *ast.InListExpr:
		if exprHasWindow(v.Expr) {
			return true
		}
		for _, x := range v.Values {
			if exprHasWindow(x) {
				return true
			}
		}
		return false
	case *ast.InSubqueryExpr:
		return exprHasWindow(v.Expr)
	case *ast.BetweenExpr:
		return exprHasWindow(v.Expr) || exprHasWindow(v.Lower) || exprHasWindow(v.Upper)
	case *ast.LikeExpr:
		return exprHasWindow(v.Expr) || exprHasWindow(v.Pattern) || exprHasWindow(v.Escape)
	case *ast.MatchExpr:
		return exprHasWindow(v.Expr) || exprHasWindow(v.Pattern)
	case *ast.CaseExpr:
		if exprHasWindow(v.CaseExpr) || exprHasWindow(v.Else) {
			return true
		}
		for _, w := range v.Whens {
			if exprHasWindow(w.When) || exprHasWindow(w.Then) {
				return true
			}
		}
		return false
	case *ast.CollateExpr:
		return exprHasWindow(v.Expr)
	case *ast.ParenExpr:
		return exprHasWindow(v.Expr)
	case *ast.RowExpr:
		for _, x := range v.Values {
			if exprHasWindow(x) {
				return true
			}
		}
		return false
	}
	return false
}

// exprHasAggregate reports whether e (anywhere in its tree) contains an
// aggregate function call.
func exprHasAggregate(e ast.Expr) bool {
	switch v := e.(type) {
	case nil, *ast.Literal, *ast.Param, *ast.ColumnRef:
		return false
	case *ast.UnaryOp:
		return exprHasAggregate(v.Expr)
	case *ast.BinaryOp:
		return exprHasAggregate(v.Left) || exprHasAggregate(v.Right)
	case *ast.IsNullExpr:
		return exprHasAggregate(v.Expr)
	case *ast.IsDistinctFromExpr:
		return exprHasAggregate(v.Left) || exprHasAggregate(v.Right)
	case *ast.InListExpr:
		if exprHasAggregate(v.Expr) {
			return true
		}
		for _, x := range v.Values {
			if exprHasAggregate(x) {
				return true
			}
		}
		return false
	case *ast.InSubqueryExpr:
		return exprHasAggregate(v.Expr)
	case *ast.BetweenExpr:
		return exprHasAggregate(v.Expr) || exprHasAggregate(v.Lower) || exprHasAggregate(v.Upper)
	case *ast.LikeExpr:
		return exprHasAggregate(v.Expr) || exprHasAggregate(v.Pattern) || exprHasAggregate(v.Escape)
	case *ast.MatchExpr:
		return exprHasAggregate(v.Expr) || exprHasAggregate(v.Pattern)
	case *ast.CaseExpr:
		if exprHasAggregate(v.CaseExpr) || exprHasAggregate(v.Else) {
			return true
		}
		for _, w := range v.Whens {
			if exprHasAggregate(w.When) || exprHasAggregate(w.Then) {
				return true
			}
		}
		return false
	case *ast.CollateExpr:
		return exprHasAggregate(v.Expr)
	case *ast.ParenExpr:
		return exprHasAggregate(v.Expr)
	case *ast.RowExpr:
		for _, x := range v.Values {
			if exprHasAggregate(x) {
				return true
			}
		}
		return false
	case *ast.FuncCall:
		if v.Over != nil {
			// A window aggregate is not a plain aggregate: it does not
			// trigger GROUP BY semantics.
			return false
		}
		if IsAggregateFunc(v.Name) && !IsScalarMinMax(v.Name, len(v.Args)) {
			return true
		}
		for _, a := range v.Args {
			if exprHasAggregate(a) {
				return true
			}
		}
		if exprHasAggregate(v.Filter) {
			return true
		}
		for _, o := range v.OrderBy {
			if exprHasAggregate(o.Expr) {
				return true
			}
		}
		return false
	}
	return false
}

// checkAggregateContext enforces that, when aggregation is in effect,
// every non-aggregate column reference in the SELECT list / HAVING is a
// member of the GROUP BY list. ColumnRefs inside an aggregate function
// are exempt -- the aggregator consumes them.
func checkAggregateContext(out *Analyzed) error {
	groupKeys := make(map[exprKey]struct{}, len(out.GroupBy))
	for _, g := range out.GroupBy {
		groupKeys[keyOf(g)] = struct{}{}
	}
	for _, rc := range out.OutputCols {
		if err := walkNonAgg(rc.Expr, groupKeys); err != nil {
			return err
		}
	}
	if out.Having != nil {
		if err := walkNonAgg(out.Having, groupKeys); err != nil {
			return err
		}
	}
	return nil
}

// exprKey is a tiny canonical form used to compare GROUP BY entries
// against bare column refs. Only column refs need a stable key for our
// scope -- arbitrary expressions in GROUP BY are matched by reference
// equality (same *ast.Expr) which the parser doesn't produce twice.
type exprKey struct {
	kind   byte // 'c' = column ref, 't' = expression text
	tabIdx int
	colIdx int
	text   string
}

// keyOf returns a stable comparison key for e. Column refs hash by their
// resolved (table, column) tuple; everything else falls back to pointer
// identity (good enough because the parser doesn't dedup nodes).
func keyOf(e ast.Expr) exprKey {
	if cr, ok := e.(*ast.ColumnRef); ok && cr.Resolved != nil {
		return exprKey{kind: 'c',
			tabIdx: cr.Resolved.TableIndex,
			colIdx: cr.Resolved.ColIndex}
	}
	if p, ok := e.(*ast.ParenExpr); ok {
		return keyOf(p.Expr)
	}
	return exprKey{kind: 't', text: exprSQLText(e)}
}

// walkNonAgg verifies that expr's non-aggregate column refs are all
// covered by groupKeys.
func walkNonAgg(e ast.Expr, groupKeys map[exprKey]struct{}) error {
	if e == nil {
		return nil
	}
	// Whole-subtree shortcut: if this expression matches a GROUP BY
	// entry, every contained column is fine.
	if _, ok := groupKeys[keyOf(e)]; ok {
		return nil
	}
	switch v := e.(type) {
	case *ast.Literal, *ast.Param:
		return nil
	case *ast.ColumnRef:
		// SQLite 3.47+ allows bare columns in aggregate queries; the
		// value is taken from the first row of each group.
		return nil
	case *ast.FuncCall:
		if IsAggregateFunc(v.Name) && !IsScalarMinMax(v.Name, len(v.Args)) {
			return nil // aggregate consumes its arguments
		}
		for _, a := range v.Args {
			if err := walkNonAgg(a, groupKeys); err != nil {
				return err
			}
		}
		return nil
	case *ast.UnaryOp:
		return walkNonAgg(v.Expr, groupKeys)
	case *ast.BinaryOp:
		if err := walkNonAgg(v.Left, groupKeys); err != nil {
			return err
		}
		return walkNonAgg(v.Right, groupKeys)
	case *ast.IsNullExpr:
		return walkNonAgg(v.Expr, groupKeys)
	case *ast.InListExpr:
		if err := walkNonAgg(v.Expr, groupKeys); err != nil {
			return err
		}
		for _, x := range v.Values {
			if err := walkNonAgg(x, groupKeys); err != nil {
				return err
			}
		}
		return nil
	case *ast.BetweenExpr:
		if err := walkNonAgg(v.Expr, groupKeys); err != nil {
			return err
		}
		if err := walkNonAgg(v.Lower, groupKeys); err != nil {
			return err
		}
		return walkNonAgg(v.Upper, groupKeys)
	case *ast.LikeExpr:
		if err := walkNonAgg(v.Expr, groupKeys); err != nil {
			return err
		}
		return walkNonAgg(v.Pattern, groupKeys)
	case *ast.ParenExpr:
		return walkNonAgg(v.Expr, groupKeys)
	}
	return nil
}

// resolveColumn binds c.Resolved against the resolve context.
//
// resolveOuterColumn binds c to the enclosing query's scope when the
// local scope cannot satisfy it. It reports ok=false (and nil error) when
// the outer scope has no such table/column, leaving the caller to produce
// the original not-found error.
func resolveOuterColumn(c *ast.ColumnRef, rc *resolveContext) (bool, error) {
	if rc == nil || rc.outer == nil {
		return false, nil
	}
	outer := rc.outer
	colName := strings.ToLower(c.Column)

	if c.Table != "" {
		si := -1
		for i, a := range outer.Aliases {
			if strings.ToLower(a) == strings.ToLower(c.Table) {
				si = i
				break
			}
		}
		if si < 0 || si >= len(outer.Sources) {
			return false, nil
		}
		src := outer.Sources[si]
		for i, col := range src.Columns {
			if strings.ToLower(col.Name) == colName {
				c.Resolved = &ast.ResolvedColumn{
					Outer: true, TableIndex: si, ColIndex: i,
					SlotIndex: outer.Offsets[si] + i,
					Name:      col.Name,
					Affinity:  uint8(col.Affinity),
					Collation: col.Collation,
				}
				return true, nil
			}
		}
		for h, col := range src.HiddenColumns {
			if strings.ToLower(col.Name) == colName {
				c.Resolved = &ast.ResolvedColumn{
					Outer: true, TableIndex: si, ColIndex: len(src.Columns) + h,
					SlotIndex: outer.Offsets[si] + len(src.Columns) + h,
					Name:      col.Name,
					Affinity:  uint8(col.Affinity),
					Collation: col.Collation,
				}
				return true, nil
			}
		}
		if isHiddenRowIDName(colName) && HasRowID(src) {
			c.Resolved = &ast.ResolvedColumn{
				Outer: true, TableIndex: si, ColIndex: -1,
				SlotIndex: outer.Offsets[si] + len(src.Columns) + len(src.HiddenColumns),
				Name:      c.Column,
				Affinity:  uint8(AffinityInteger),
			}
			return true, nil
		}
		return false, nil
	}

	// Unqualified: the column must be unique across the outer sources.
	var match *ast.ResolvedColumn
	for si, src := range outer.Sources {
		declared := false
		for i, col := range src.Columns {
			if strings.ToLower(col.Name) == colName {
				if match != nil {
					return false, fmt.Errorf("%w: %s (ambiguous in outer query)", ErrAmbiguous, c.Column)
				}
				match = &ast.ResolvedColumn{
					Outer: true, TableIndex: si, ColIndex: i,
					SlotIndex: outer.Offsets[si] + i,
					Name:      col.Name,
					Affinity:  uint8(col.Affinity),
					Collation: col.Collation,
				}
				declared = true
			}
		}
		for h, col := range src.HiddenColumns {
			if strings.ToLower(col.Name) == colName {
				if match != nil {
					return false, fmt.Errorf("%w: %s (ambiguous in outer query)", ErrAmbiguous, c.Column)
				}
				match = &ast.ResolvedColumn{
					Outer: true, TableIndex: si, ColIndex: len(src.Columns) + h,
					SlotIndex: outer.Offsets[si] + len(src.Columns) + h,
					Name:      col.Name,
					Affinity:  uint8(col.Affinity),
					Collation: col.Collation,
				}
				declared = true
			}
		}
		if !declared && isHiddenRowIDName(colName) && HasRowID(src) {
			if match != nil {
				return false, fmt.Errorf("%w: %s (ambiguous in outer query)", ErrAmbiguous, c.Column)
			}
			name := c.Column
			if alias := RowIDAlias(src); alias >= 0 {
				name = src.Columns[alias].Name
			}
			match = &ast.ResolvedColumn{
				Outer: true, TableIndex: si, ColIndex: -1,
				SlotIndex: outer.Offsets[si] + len(src.Columns) + len(src.HiddenColumns),
				Name:      name,
				Affinity:  uint8(AffinityInteger),
			}
		}
	}
	if match != nil {
		c.Resolved = match
		return true, nil
	}
	return false, nil
}

// Qualified `t.col`: only the source with matching alias is considered.
// Unqualified `col`: search every source; ambiguous (matches in >1) is an
// error. Both fill ColIndex (local ordinal) and SlotIndex (absolute row
// slot).
func resolveColumn(c *ast.ColumnRef, rc *resolveContext) error {
	if rc == nil || len(rc.sources) == 0 {
		if ok, err := resolveOuterColumn(c, rc); ok || err != nil {
			return err
		}
		return fmt.Errorf("%w: column reference without FROM", ErrColumnNotFound)
	}
	colName := strings.ToLower(c.Column)

	// Qualified: pick the exact source (or a parenthesized-join alias
	// covering several sources, resolving to the unique column).
	if c.Table != "" {
		si := rc.findAlias(c.Table)
		if si < 0 {
			if group, ok := rc.aliasGroups[strings.ToLower(c.Table)]; ok {
				// SQLite resolves a column through a joined-table alias
				// to the leftmost table that owns it.
				for _, gsi := range group {
					if gsi < 0 || gsi >= len(rc.sources) {
						continue
					}
					src := rc.sources[gsi]
					for i, col := range src.Columns {
						if strings.ToLower(col.Name) == colName {
							c.Resolved = &ast.ResolvedColumn{
								TableIndex: gsi,
								ColIndex:   i,
								SlotIndex:  rc.offsets[gsi] + i,
								Name:       src.Columns[i].Name,
								Affinity:   uint8(src.Columns[i].Affinity),
								Collation:  src.Columns[i].Collation,
							}
							return nil
						}
					}
					for h, col := range src.HiddenColumns {
						if strings.ToLower(col.Name) == colName {
							c.Resolved = &ast.ResolvedColumn{
								TableIndex: gsi,
								ColIndex:   len(src.Columns) + h,
								SlotIndex:  rc.offsets[gsi] + len(src.Columns) + h,
								Name:       col.Name,
								Affinity:   uint8(col.Affinity),
								Collation:  col.Collation,
							}
							return nil
						}
					}
				}
				return fmt.Errorf("%w: %s.%s", ErrColumnNotFound, c.Table, c.Column)
			}
			if ok, err := resolveOuterColumn(c, rc); ok || err != nil {
				return err
			}
			return fmt.Errorf("%w: unknown table qualifier %s", ErrTableNotFound, c.Table)
		}
		src := rc.sources[si]
		for i, col := range src.Columns {
			if strings.ToLower(col.Name) == colName {
				c.Resolved = &ast.ResolvedColumn{
					TableIndex: si,
					ColIndex:   i,
					SlotIndex:  rc.offsets[si] + i,
					Name:       src.Columns[i].Name,
					Affinity:   uint8(src.Columns[i].Affinity),
					Collation:  src.Columns[i].Collation,
				}
				return nil
			}
		}
		for h, col := range src.HiddenColumns {
			if strings.ToLower(col.Name) == colName {
				c.Resolved = &ast.ResolvedColumn{
					TableIndex: si,
					ColIndex:   len(src.Columns) + h,
					SlotIndex:  rc.offsets[si] + len(src.Columns) + h,
					Name:       col.Name,
					Affinity:   uint8(col.Affinity),
					Collation:  col.Collation,
				}
				return nil
			}
		}
		if isHiddenRowIDName(colName) && HasRowID(src) {
			c.Resolved = &ast.ResolvedColumn{
				TableIndex: si, ColIndex: -1, SlotIndex: rc.offsets[si] + len(src.Columns) + len(src.HiddenColumns),
				Name: c.Column, Affinity: uint8(AffinityInteger),
			}
			return nil
		}
		return fmt.Errorf("%w: %s.%s", ErrColumnNotFound, c.Table, c.Column)
	}

	// Unqualified: a USING/NATURAL join column resolves to the coalesced
	// value without ambiguity.
	if !rc.suppressJoinCoalesce {
		if jc, ok := rc.joinCols[colName]; ok && jc.TableIndex >= 0 && jc.TableIndex < len(rc.sources) {
			src := rc.sources[jc.TableIndex]
			c.Resolved = &ast.ResolvedColumn{
				TableIndex: jc.TableIndex,
				ColIndex:   jc.ColIndex,
				SlotIndex:  jc.SlotIndex,
				Name:       src.Columns[jc.ColIndex].Name,
				Affinity:   uint8(src.Columns[jc.ColIndex].Affinity),
				Collation:  src.Columns[jc.ColIndex].Collation,
				AltSlots:   jc.AltSlots,
			}
			return nil
		}
	}

	// Unqualified: unique match across all sources.
	foundSI, foundI := -1, -1
	foundHidden := false
	foundHiddenCol := -1 // hidden-column index when the match is a hidden column
	for si, src := range rc.sources {
		declared := false
		for i, col := range src.Columns {
			if strings.ToLower(col.Name) == colName {
				if foundSI >= 0 {
					return fmt.Errorf("%w: %s (matches %s and %s)",
						ErrAmbiguous, c.Column, rc.aliases[foundSI], rc.aliases[si])
				}
				foundSI, foundI = si, i
				foundHidden = false
				foundHiddenCol = -1
				declared = true
			}
		}
		for h, col := range src.HiddenColumns {
			if strings.ToLower(col.Name) == colName {
				if foundSI >= 0 {
					return fmt.Errorf("%w: %s (matches %s and %s)",
						ErrAmbiguous, c.Column, rc.aliases[foundSI], rc.aliases[si])
				}
				foundSI, foundI = si, len(src.Columns)+h
				foundHidden = false
				foundHiddenCol = h
				declared = true
			}
		}
		if !declared && isHiddenRowIDName(colName) && HasRowID(src) {
			if foundSI >= 0 {
				return fmt.Errorf("%w: %s (matches %s and %s)", ErrAmbiguous, c.Column, rc.aliases[foundSI], rc.aliases[si])
			}
			foundSI, foundI, foundHidden = si, -1, true
		}
	}
	if foundSI < 0 {
		if ok, err := resolveOuterColumn(c, rc); ok || err != nil {
			return err
		}
		return fmt.Errorf("%w: %s", ErrColumnNotFound, c.Column)
	}
	src := rc.sources[foundSI]
	if foundHiddenCol >= 0 {
		c.Resolved = &ast.ResolvedColumn{
			TableIndex: foundSI,
			ColIndex:   len(src.Columns) + foundHiddenCol,
			SlotIndex:  rc.offsets[foundSI] + len(src.Columns) + foundHiddenCol,
			Name:       src.HiddenColumns[foundHiddenCol].Name,
			Affinity:   uint8(src.HiddenColumns[foundHiddenCol].Affinity),
			Collation:  src.HiddenColumns[foundHiddenCol].Collation,
		}
		return nil
	}
	if foundHidden {
		name := c.Column
		if alias := RowIDAlias(src); alias >= 0 {
			// SQLite exposes an INTEGER PRIMARY KEY alias under its declared
			// column name even when the query spells rowid, _rowid_, or oid.
			name = src.Columns[alias].Name
		}
		c.Resolved = &ast.ResolvedColumn{
			TableIndex: foundSI, ColIndex: -1, SlotIndex: rc.offsets[foundSI] + len(src.Columns) + len(src.HiddenColumns),
			Name: name, Affinity: uint8(AffinityInteger),
		}
		return nil
	}
	c.Resolved = &ast.ResolvedColumn{
		TableIndex: foundSI,
		ColIndex:   foundI,
		SlotIndex:  rc.offsets[foundSI] + foundI,
		Name:       src.Columns[foundI].Name,
		Affinity:   uint8(src.Columns[foundI].Affinity),
		Collation:  src.Columns[foundI].Collation,
	}
	return nil
}

func isHiddenRowIDName(name string) bool {
	switch strings.ToLower(name) {
	case "rowid", "oid", "_rowid_":
		return true
	default:
		return false
	}
}

// columnName picks a sensible output column label. Aliases win; otherwise
// for bare column refs we use the column name; otherwise we synthesize.
func columnName(rc ast.ResultCol) string {
	if rc.Alias != "" {
		return rc.Alias
	}
	if cr, ok := rc.Expr.(*ast.ColumnRef); ok {
		if cr.Resolved != nil && cr.Resolved.Name != "" {
			return cr.Resolved.Name
		}
		return cr.Column
	}
	// SQLite names unaliased expression columns by their SQL text
	// (e.g. SELECT a*2 -> column "a*2", SELECT 42 -> "42").
	return exprSQLText(rc.Expr)
}

// exprSQLText renders an expression the way SQLite names unaliased result
// columns: no spaces around operators, function names lower-cased, CASE with
// spaces. Unsupported node types yield an empty string (column stays
// unnamed), which is safe: it never produces a wrong name.
// isPlainIntegerText reports whether s is an optionally-signed run of
// digits (so a real literal rendered as such needs a trailing ".0").
func isPlainIntegerText(s string) bool {
	i := 0
	if i < len(s) && (s[i] == '-' || s[i] == '+') {
		i++
	}
	if i >= len(s) {
		return false
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func exprSQLText(expression ast.Expr) string {
	switch node := expression.(type) {
	case *ast.Literal:
		if node.Raw != "" {
			return node.Raw
		}
		switch node.Kind {
		case ast.LitNull:
			return "NULL"
		case ast.LitInt:
			return strconv.FormatInt(node.Int, 10)
		case ast.LitFloat:
			// SQLite renders real literals with a decimal point even when
			// the value is integral (7.0, not 7).
			s := strconv.FormatFloat(node.Float, 'g', -1, 64)
			if isPlainIntegerText(s) {
				s += ".0"
			}
			return s
		case ast.LitString:
			return "'" + strings.ReplaceAll(node.Str, "'", "''") + "'"
		case ast.LitBlob:
			return "X'" + strings.ToUpper(hex.EncodeToString([]byte(node.Str))) + "'"
		case ast.LitTrue:
			return "1"
		case ast.LitFalse:
			return "0"
		}
		return ""
	case *ast.Param:
		if node.Name != "" {
			return ":" + node.Name
		}
		if node.Index > 0 {
			return "?" + strconv.Itoa(node.Index)
		}
		return "?"
	case *ast.CollateExpr:
		inner := exprSQLText(node.Expr)
		if inner == "" {
			return ""
		}
		return inner + " COLLATE " + node.Name
	case *ast.RowExpr:
		parts := make([]string, len(node.Values))
		for i, x := range node.Values {
			p := exprSQLText(x)
			if p == "" {
				return ""
			}
			parts[i] = p
		}
		return "(" + strings.Join(parts, ", ") + ")"
	case *ast.ColumnRef:
		if node.Table != "" {
			return node.Table + "." + node.Column
		}
		return node.Column
	case *ast.UnaryOp:
		inner := exprSQLText(node.Expr)
		if inner == "" {
			return ""
		}
		return node.Op + inner
	case *ast.BinaryOp:
		left, right := exprSQLText(node.Left), exprSQLText(node.Right)
		if left == "" || right == "" {
			return ""
		}
		return left + node.Op + right
	case *ast.InListExpr:
		left := exprSQLText(node.Expr)
		if left == "" {
			return ""
		}
		vals := make([]string, 0, len(node.Values))
		for _, v := range node.Values {
			t := exprSQLText(v)
			if t == "" {
				return ""
			}
			vals = append(vals, t)
		}
		op := " IN ("
		if node.Not {
			op = " NOT IN ("
		}
		return left + op + strings.Join(vals, ",") + ")"
	case *ast.BetweenExpr:
		e, lo, hi := exprSQLText(node.Expr), exprSQLText(node.Lower), exprSQLText(node.Upper)
		if e == "" || lo == "" || hi == "" {
			return ""
		}
		op := " BETWEEN "
		if node.Not {
			op = " NOT BETWEEN "
		}
		return e + op + lo + " AND " + hi
	case *ast.LikeExpr:
		e, pat := exprSQLText(node.Expr), exprSQLText(node.Pattern)
		if e == "" || pat == "" {
			return ""
		}
		kw := "LIKE"
		if node.Glob {
			kw = "GLOB"
		}
		if node.Not {
			kw = "NOT " + kw
		}
		out := e + " " + kw + " " + pat
		if node.Escape != nil {
			esc := exprSQLText(node.Escape)
			if esc == "" {
				return ""
			}
			out += " ESCAPE " + esc
		}
		return out
	case *ast.IsDistinctFromExpr:
		left, right := exprSQLText(node.Left), exprSQLText(node.Right)
		if left == "" || right == "" {
			return ""
		}
		if node.Not {
			return left + " IS NOT DISTINCT FROM " + right
		}
		return left + " IS DISTINCT FROM " + right
	case *ast.MatchExpr:
		e, pat := exprSQLText(node.Expr), exprSQLText(node.Pattern)
		if e == "" || pat == "" {
			return ""
		}
		return e + " MATCH " + pat
	case *ast.FuncCall:
		var b strings.Builder
		b.WriteString(strings.ToLower(node.Name))
		b.WriteByte('(')
		if node.Star {
			b.WriteByte('*')
		} else {
			if node.Distinct {
				b.WriteString("DISTINCT ")
			}
			for i, arg := range node.Args {
				if i > 0 {
					b.WriteByte(',')
				}
				text := exprSQLText(arg)
				if text == "" {
					return ""
				}
				b.WriteString(text)
			}
			if len(node.OrderBy) > 0 {
				b.WriteString(" ORDER BY ")
				for i, ot := range node.OrderBy {
					if i > 0 {
						b.WriteByte(',')
					}
					text := exprSQLText(ot.Expr)
					if text == "" {
						return ""
					}
					b.WriteString(text)
					if ot.Desc {
						b.WriteString(" DESC")
					}
				}
			}
		}
		b.WriteByte(')')
		if node.Filter != nil {
			ft := exprSQLText(node.Filter)
			if ft == "" {
				return ""
			}
			b.WriteString(" FILTER (WHERE " + ft + ")")
		}
		if node.Over != nil {
			b.WriteString(" OVER (")
			if node.Over.Base != "" {
				b.WriteString(node.Over.Base)
			}
			if len(node.Over.PartitionBy) > 0 {
				b.WriteString("PARTITION BY ")
				for i, pe := range node.Over.PartitionBy {
					if i > 0 {
						b.WriteByte(',')
					}
					pt := exprSQLText(pe)
					if pt == "" {
						return ""
					}
					b.WriteString(pt)
				}
			}
			if len(node.Over.OrderBy) > 0 {
				if len(node.Over.PartitionBy) > 0 {
					b.WriteByte(' ')
				}
				b.WriteString("ORDER BY ")
				for i, ot := range node.Over.OrderBy {
					if i > 0 {
						b.WriteByte(',')
					}
					otText := exprSQLText(ot.Expr)
					if otText == "" {
						return ""
					}
					b.WriteString(otText)
					if ot.Desc {
						b.WriteString(" DESC")
					}
				}
			}
			b.WriteByte(')')
		}
		return b.String()
	case *ast.CaseExpr:
		var b strings.Builder
		b.WriteString("CASE")
		if node.CaseExpr != nil {
			text := exprSQLText(node.CaseExpr)
			if text == "" {
				return ""
			}
			b.WriteString(" " + text)
		}
		for _, branch := range node.Whens {
			when, then := exprSQLText(branch.When), exprSQLText(branch.Then)
			if when == "" || then == "" {
				return ""
			}
			b.WriteString(" WHEN " + when + " THEN " + then)
		}
		if node.Else != nil {
			text := exprSQLText(node.Else)
			if text == "" {
				return ""
			}
			b.WriteString(" ELSE " + text)
		}
		b.WriteString(" END")
		return b.String()
	case *ast.ParenExpr:
		inner := exprSQLText(node.Expr)
		if inner == "" {
			return ""
		}
		return "(" + inner + ")"
	case *ast.IsNullExpr:
		inner := exprSQLText(node.Expr)
		if inner == "" {
			return ""
		}
		if node.Not {
			return inner + " IS NOT NULL"
		}
		return inner + " IS NULL"
	}
	return ""
}

// buildJoinColumns walks the FROM tree and records the coalesced slot of
// every USING/NATURAL join column: SQLite exposes the common column of a
// USING/NATURAL join under both original names, resolving to the preserved
// side's value (left for INNER/LEFT/FULL, right for RIGHT).
func buildJoinColumns(fi ast.FromItem, rc *resolveContext) error {
	rc.subtreeJoinCols = make(map[ast.FromItem]map[string]resolvedJoinCol)
	_, err := buildJoinColumnsNode(fi, rc)
	return err
}

func buildJoinColumnsNode(fi ast.FromItem, rc *resolveContext) (map[string]resolvedJoinCol, error) {
	switch v := fi.(type) {
	case *ast.ParenJoinRef:
		cols, err := buildJoinColumnsNode(v.Inner, rc)
		if err != nil {
			return nil, err
		}
		rc.subtreeJoinCols[v] = cols
		return cols, nil
	case *ast.JoinExpr:
		leftCols, err := buildJoinColumnsNode(v.Left, rc)
		if err != nil {
			return nil, err
		}
		rightCols, err := buildJoinColumnsNode(v.Right, rc)
		if err != nil {
			return nil, err
		}
		var common []string
		if v.Natural {
			common = naturalCommonColumns(v, rc)
		} else {
			common = append(common, v.Using...)
		}
		presSIs := rc.fromSources[v.Left]
		optSIs := rc.fromSources[v.Right]
		presCols, optCols := leftCols, rightCols
		if v.Type == ast.JoinRight {
			presSIs, optSIs = optSIs, presSIs
			presCols, optCols = optCols, presCols
		}
		curCols := make(map[string]resolvedJoinCol, len(optCols)+len(presCols))
		for k, jc := range optCols {
			curCols[k] = jc
		}
		for k, jc := range presCols {
			curCols[k] = jc
		}
		for _, col := range common {
			colLower := strings.ToLower(col)
			var presSI, presCI int
			var altSlots []int
			if prev, ok := presCols[colLower]; ok {
				presSI = prev.TableIndex
				presCI = prev.ColIndex
				altSlots = append(altSlots, prev.AltSlots...)
			} else {
				presSI, presCI, err = findRightmostColumnSource(presSIs, col, rc)
				if err != nil {
					return nil, err
				}
			}
			if v.Type == ast.JoinFull {
				if optPrev, ok := optCols[colLower]; ok {
					altSlots = append(altSlots, optPrev.SlotIndex)
					altSlots = append(altSlots, optPrev.AltSlots...)
				} else {
					optSI, optCI, err := findRightmostColumnSource(optSIs, col, rc)
					if err != nil {
						return nil, err
					}
					altSlots = append(altSlots, rc.offsets[optSI]+optCI)
				}
			}
			jc := resolvedJoinCol{
				TableIndex: presSI,
				ColIndex:   presCI,
				SlotIndex:  rc.offsets[presSI] + presCI,
				AltSlots:   altSlots,
			}
			curCols[colLower] = jc
			rc.joinCols[colLower] = jc
			if rc.joinColBySource[presSI] == nil {
				rc.joinColBySource[presSI] = make(map[string]bool)
			}
			rc.joinColBySource[presSI][colLower] = true
			// The optional side also exposes the coalesced value.
			for _, si := range optSIs {
				if _, err := columnIndex(rc.sources, si, col); err != nil {
					continue
				}
				if rc.joinColBySource[si] == nil {
					rc.joinColBySource[si] = make(map[string]bool)
				}
				rc.joinColBySource[si][colLower] = true
			}
			if !containsFold(rc.joinColOrder, colLower) {
				rc.joinColOrder = append(rc.joinColOrder, colLower)
			}
		}
		rc.subtreeJoinCols[v] = curCols
		return curCols, nil
	}
	return nil, nil
}

func columnIndex(sources []*Table, si int, col string) (int, error) {
	if si < 0 || si >= len(sources) {
		return 0, fmt.Errorf("%w: %s", ErrTableNotFound, col)
	}
	for i, c := range sources[si].Columns {
		if strings.EqualFold(c.Name, col) {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%w: %s", ErrColumnNotFound, col)
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

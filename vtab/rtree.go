package vtab

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
)

// RTreeModule implements the "rtree" virtual-table module: a spatial
// index persisted in the three shadow tables SQLite uses (_rowid, _node,
// _parent), so data survives reopen and the database file can be read by
// SQLite itself.
type RTreeModule struct{}

// rtree limits and rounding constants mirroring SQLite's rtree.c.
const (
	rtMaxDims    = 5
	rtMaxCells   = 51
	rtMaxAuxCols = 100
	// Rounding constants used by rtreeValueDown/rtreeValueUp for the
	// directional float64->float32 conversion.
	rtRoundTowards = 1.0 - 1.0/8388608.0
	rtRoundAway    = 1.0 + 1.0/8388608.0
)

// extractRTreeColName strips an optional trailing type declaration from a
// CREATE VIRTUAL TABLE rtree column argument (e.g. "label TEXT" -> "label")
// and unquotes SQL identifiers.
func extractRTreeColName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if q := s[0]; q == '"' || q == '\'' || q == '`' || q == '[' {
		end := q
		if q == '[' {
			end = ']'
		}
		if idx := strings.IndexByte(s[1:], end); idx >= 0 {
			return s[1 : 1+idx]
		}
		return strings.Trim(s, "'\"`[] ")
	}
	if idx := strings.IndexAny(s, " \t\r\n"); idx >= 0 {
		s = s[:idx]
	}
	return strings.Trim(s, "'\"` ")
}

// Create validates the declared columns like SQLite's rtreeInit and
// builds an empty (lazily loaded) RTreeTable. args[0] is the table name;
// args[1:] are the declared columns (id, x1, x2, y1, y2, ..., +aux...).
func (m *RTreeModule) Create(args []string) (Table, error) {
	ncols := len(args) - 1
	if ncols < 3 {
		return nil, errs.New(errs.Generic, "Too few columns for an rtree table")
	}
	columns := make([]string, 0, ncols)
	seenAux := false
	nAux := 0
	for i, a := range args[1:] {
		raw := strings.TrimSpace(a)
		isAux := strings.HasPrefix(raw, "+")
		if isAux {
			if i == 0 {
				return nil, errs.New(errs.Generic, "Too few columns for an rtree table")
			}
			seenAux = true
			nAux++
			raw = strings.TrimSpace(raw[1:])
			columns = append(columns, extractRTreeColName(raw))
		} else {
			if seenAux {
				return nil, errs.New(errs.Generic, "Auxiliary rtree columns must be last")
			}
			columns = append(columns, strings.Trim(raw, "'\"` "))
		}
	}
	coords := len(columns) - 1 - nAux
	var errMsg string
	switch {
	case coords < 2:
		errMsg = "Too few columns for an rtree table"
	case coords > rtMaxDims*2:
		errMsg = "Too many columns for an rtree table"
	case nAux > rtMaxAuxCols:
		errMsg = "Too many columns for an rtree table"
	case coords%2 != 0:
		errMsg = "Wrong number of columns for an rtree table"
	}
	if errMsg != "" {
		return nil, errs.New(errs.Generic, errMsg)
	}
	t := newRTreeTable(args[0], columns, coords/2, nAux)
	t.nextNode = 1
	return t, nil
}

// RTreeTable is one rtree virtual-table instance. The tree structure is
// kept in memory and mirrored to the shadow tables on every mutation;
// caches are invalidated whenever the pager state may have been reverted
// (rollback, savepoint rollback), after which the next access reloads.
type RTreeTable struct {
	mu      sync.Mutex
	store   ShadowStore
	name    string
	columns []string
	dims    int
	nAux    int

	nodeSize int
	maxCells int
	minCells int
	conflict string

	loaded     bool
	loadErr    error
	nodes      map[int64]*rtNode
	rowidLeaf  map[int64]int64          // rowid -> leaf node number
	rowidAux   map[int64][]format.Value // rowid -> trailing +aux column values
	parent     map[int64]int64          // node -> parent node number
	nextNode   int64
	treeHeight int
	maxRowID   int64
}

// rtNode is one R-Tree node. height 0 is a leaf; internal node cells key
// the child node number, leaf cells key the user rowid.
type rtNode struct {
	nodeno int64
	height int
	cells  []rtCell
}

// rtCell is one node entry: the rowid (leaf) or child node number
// (internal) plus the 2*dims float32 bounding coordinates.
type rtCell struct {
	key   int64
	coord []float32
}

func newRTreeTable(name string, columns []string, dims, nAux int) *RTreeTable {
	t := &RTreeTable{
		name:      name,
		columns:   columns,
		dims:      dims,
		nAux:      nAux,
		nodes:     make(map[int64]*rtNode),
		rowidLeaf: make(map[int64]int64),
		rowidAux:  make(map[int64][]format.Value),
		parent:    make(map[int64]int64),
		nextNode:  1,
	}
	t.setNodeSize(4096)
	return t
}

// setNodeSize derives nodeSize/maxCells/minCells from the database page
// size using SQLite's formulas: nodeSize = min(pageSize-64, 4+cellSize*51).
func (t *RTreeTable) setNodeSize(pageSize int) {
	cellSize := 8 + t.dims*8
	nodeSize := pageSize - 64
	if max := 4 + cellSize*rtMaxCells; max < nodeSize {
		nodeSize = max
	}
	t.nodeSize = nodeSize
	t.maxCells = (nodeSize - 4) / cellSize
	t.minCells = t.maxCells / 3
}

// Schema mirrors SQLite's declared schema: the id column has INTEGER
// affinity (declared "INT"), the coordinates REAL, and +aux columns no
// affinity ("").
func (t *RTreeTable) Schema() *Schema {
	aff := make([]string, len(t.columns))
	coordEnd := 1 + t.dims*2
	for i := range aff {
		if i == 0 {
			aff[i] = "INTEGER"
		} else if i < coordEnd {
			aff[i] = "REAL"
		} else {
			aff[i] = ""
		}
	}
	return &Schema{Names: t.columns, Affinity: aff}
}

// ShadowTables lists the shadow tables owned by this rtree. DROP TABLE
// removes them together with the virtual table (SQLite semantics).
func (t *RTreeTable) ShadowTables() []string {
	return []string{
		t.name + "_node",
		t.name + "_rowid",
		t.name + "_parent",
	}
}

// ShadowDDL returns the shadow-table CREATE TABLE statements exactly as
// SQLite's rtreeSqlInit generates them (order: _rowid, _node, _parent),
// so sqlite_schema contents match the reference.
func (t *RTreeTable) ShadowDDL() []string {
	q := func(n string) string { return `"` + strings.ReplaceAll(n, `"`, `""`) + `"` }
	var rowidCols strings.Builder
	rowidCols.WriteString("(rowid INTEGER PRIMARY KEY,nodeno")
	for i := 0; i < t.nAux; i++ {
		fmt.Fprintf(&rowidCols, ",a%d", i)
	}
	rowidCols.WriteByte(')')
	return []string{
		"CREATE TABLE " + q(t.name+"_rowid") + rowidCols.String(),
		"CREATE TABLE " + q(t.name+"_node") + "(nodeno INTEGER PRIMARY KEY,data)",
		"CREATE TABLE " + q(t.name+"_parent") + "(nodeno INTEGER PRIMARY KEY,parentnode)",
	}
}

// SetStore injects the connection's shadow-table store (driver side).
func (t *RTreeTable) SetStore(store ShadowStore) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.store = store
	t.invalidateLocked()
}

// InitShadow writes the empty root node (nodeno 1, zeroblob) inside the
// CREATE VIRTUAL TABLE statement transaction, mirroring SQLite's
// "INSERT INTO '%q_node' VALUES(1,zeroblob(nodeSize))".
func (t *RTreeTable) InitShadow(ctx context.Context, tx *pager.Tx, pageSize int, reserved uint32) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setNodeSize(pageSize)
	root, ok := t.store.ShadowRoot(t.name + "_node")
	if !ok {
		return fmt.Errorf("vtab: rtree %q: %s_node shadow table not found", t.name, t.name)
	}
	blob := make([]byte, t.nodeSize)
	payload := format.EncodeRecord([]format.Value{
		{Kind: format.ValueInt, Int: 1},
		{Kind: format.ValueBlob, Bytes: blob},
	})
	in := &btree.SplittingInserter{
		Tx: tx, RootPage: pager.PageNo(root),
		PageSize: uint32(pageSize), Reserved: reserved,
	}
	return in.Insert(ctx, 1, payload)
}

// encodeNodeBlob serializes a node: [0:2] depth, [2:4] cell count, then
// per cell 8-byte big-endian key + 2*dims 4-byte big-endian float32
// coordinates, zero-padded to nodeSize (SQLite node format).
func (t *RTreeTable) encodeNodeBlob(n *rtNode) []byte {
	buf := make([]byte, t.nodeSize)
	binary.BigEndian.PutUint16(buf[0:2], uint16(n.height))
	binary.BigEndian.PutUint16(buf[2:4], uint16(len(n.cells)))
	cellSize := 8 + t.dims*8
	for i, c := range n.cells {
		off := 4 + i*cellSize
		binary.BigEndian.PutUint64(buf[off:off+8], uint64(c.key))
		for j, f := range c.coord {
			binary.BigEndian.PutUint32(buf[off+8+4*j:off+12+4*j], math.Float32bits(f))
		}
	}
	return buf
}

// decodeNodeBlob parses a node blob. The depth field is authoritative
// only for the root (SQLite leaves it zero in non-root nodes); callers
// classify leaf/internal via the _rowid/_parent tables.
func (t *RTreeTable) decodeNodeBlob(blob []byte) (*rtNode, error) {
	if len(blob) < 4 {
		return nil, fmt.Errorf("vtab: rtree %q: undersize node blob", t.name)
	}
	height := int(binary.BigEndian.Uint16(blob[0:2]))
	ncell := int(binary.BigEndian.Uint16(blob[2:4]))
	cellSize := 8 + t.dims*8
	if 4+ncell*cellSize > len(blob) {
		return nil, fmt.Errorf("vtab: rtree %q: node blob too small for %d cells", t.name, ncell)
	}
	n := &rtNode{height: height, cells: make([]rtCell, ncell)}
	for i := 0; i < ncell; i++ {
		off := 4 + i*cellSize
		c := rtCell{
			key:   int64(binary.BigEndian.Uint64(blob[off : off+8])),
			coord: make([]float32, t.dims*2),
		}
		for j := range c.coord {
			c.coord[j] = math.Float32frombits(binary.BigEndian.Uint32(blob[off+8+4*j : off+12+4*j]))
		}
		n.cells[i] = c
	}
	return n, nil
}

// ---- value conversion (sqlite3_value_double / sqlite3_value_int64) ----

// rtValueDouble converts a module value like sqlite3_value_double: NULL,
// BLOB and non-numeric TEXT become 0.0, TEXT parses a leading numeric
// prefix (sqlite3AtoF does not accept "nan"/"inf"), INTEGER widens.
func rtValueDouble(v format.Value) float64 {
	switch v.Kind {
	case format.ValueInt:
		return float64(v.Int)
	case format.ValueFloat:
		return v.Float
	case format.ValueText:
		return rtAtoF(string(v.Bytes))
	}
	return 0
}

// rtValueInt converts like sqlite3_value_int64: INTEGER affinity. REAL
// truncates toward zero, TEXT parses a leading integer (or real, then
// truncates), NULL/BLOB give 0.
func rtValueInt(v format.Value) int64 {
	switch v.Kind {
	case format.ValueInt:
		return v.Int
	case format.ValueFloat:
		return floatToInt64(v.Float)
	case format.ValueText:
		if i, ok := rtAtoi64(string(v.Bytes)); ok {
			return i
		}
		return floatToInt64(rtAtoF(string(v.Bytes)))
	}
	return 0
}

func floatToInt64(f float64) int64 {
	switch {
	case math.IsNaN(f), f == 0:
		return 0
	case f >= 9.223372036854775807e18:
		return math.MaxInt64
	case f <= -9.223372036854775808e18:
		return math.MinInt64
	}
	return int64(f)
}

// rtAtoF parses the leading numeric prefix of s like sqlite3AtoF:
// optional whitespace/sign, digits, optional fraction and exponent.
// Returns 0.0 when no number is present.
func rtAtoF(s string) float64 {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	start := i
	if i < len(s) && (s[i] == '-' || s[i] == '+') {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return 0
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '-' || s[j] == '+') {
			j++
		}
		if j < len(s) && s[j] >= '0' && s[j] <= '9' {
			i = j
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
	}
	f, err := strconv.ParseFloat(s[start:i], 64)
	if err != nil {
		return 0
	}
	return f
}

// rtAtoi64 parses a leading integer (optional sign, digits only; hex and
// exponents are not integer forms) like sqlite3Atoi64's prefix scan.
func rtAtoi64(s string) (int64, bool) {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	start := i
	neg := false
	if i < len(s) && (s[i] == '-' || s[i] == '+') {
		neg = s[i] == '-'
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if digits == 0 {
		return 0, false
	}
	var v uint64
	for j := start; j < i; j++ {
		if s[j] < '0' || s[j] > '9' {
			continue
		}
		v = v*10 + uint64(s[j]-'0')
		if v > math.MaxInt64 {
			// sqlite3Atoi64 clamps out-of-range values.
			if neg {
				return math.MinInt64, true
			}
			return math.MaxInt64, true
		}
	}
	if neg {
		return -int64(v), true
	}
	return int64(v), true
}

// ---- loading ----

// ensureLoadedLocked loads the tree from the shadow tables on first
// access (or after an invalidation). Callers must hold t.mu.
func (t *RTreeTable) ensureLoadedLocked(ctx context.Context) error {
	if t.loaded {
		return t.loadErr
	}
	err := t.loadLocked(ctx)
	t.loaded = true
	t.loadErr = err
	return err
}

func (t *RTreeTable) invalidateLocked() {
	t.loaded = false
	t.loadErr = nil
	t.conflict = ""
}

// invalidate drops the cached tree; the next operation reloads from the
// (possibly reverted) pager state.
func (t *RTreeTable) invalidate() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.invalidateLocked()
}

// loadLocked scans the three shadow tables and rebuilds the in-memory
// tree. Classification: nodes with _rowid entries are leaves; nodes that
// appear as a parentnode in _parent are internal; heights are derived
// top-down from the root's depth field.
func (t *RTreeTable) loadLocked(ctx context.Context) error {
	rowidRoot, nodeRoot, parentRoot, ok := t.shadowRoots()
	if !ok {
		if t.store == nil {
			return fmt.Errorf("vtab: rtree %q: shadow tables not found (connection store not injected)", t.name)
		}
		return fmt.Errorf("vtab: rtree %q: shadow tables not found (%s_rowid=%d %s_node=%d %s_parent=%d)",
			t.name, t.name, rowidRoot, t.name, nodeRoot, t.name, parentRoot)
	}
	pgr := t.store.ReadHandle()
	t.nodes = make(map[int64]*rtNode)
	t.rowidLeaf = make(map[int64]int64)
	t.rowidAux = make(map[int64][]format.Value)
	t.parent = make(map[int64]int64)
	t.nextNode = 1
	t.treeHeight = 0
	t.maxRowID = 0

	blobLen := 0
	if err := readShadow(ctx, pgr, nodeRoot, func(rowID int64, rec *format.Record) error {
		if len(rec.Values) < 2 || rec.Values[0].Kind != format.ValueInt {
			return fmt.Errorf("vtab: rtree %q: corrupt %s_node row", t.name, t.name)
		}
		nodeno := rec.Values[0].Int
		var blob []byte
		if len(rec.Values) >= 2 && rec.Values[1].Kind == format.ValueBlob {
			blob = rec.Values[1].Bytes
		}
		n, err := t.decodeNodeBlob(blob)
		if err != nil {
			return err
		}
		n.nodeno = nodeno
		if nodeno == 1 {
			t.treeHeight = n.height
		}
		if len(blob) > blobLen {
			blobLen = len(blob)
		}
		t.nodes[nodeno] = n
		if nodeno >= t.nextNode {
			t.nextNode = nodeno + 1
		}
		return nil
	}); err != nil {
		return err
	}

	if blobLen > 0 {
		t.nodeSize = blobLen
		cellSize := 8 + t.dims*8
		t.maxCells = (t.nodeSize - 4) / cellSize
		t.minCells = t.maxCells / 3
	}

	if err := readShadow(ctx, pgr, rowidRoot, func(rowID int64, rec *format.Record) error {
		if len(rec.Values) < 2 || rec.Values[1].Kind != format.ValueInt {
			return fmt.Errorf("vtab: rtree %q: corrupt %s_rowid row", t.name, t.name)
		}
		nodeno := rec.Values[1].Int
		leaf, ok := t.nodes[nodeno]
		if !ok {
			return fmt.Errorf("vtab: rtree %q: %s_rowid references missing node %d", t.name, t.name, nodeno)
		}
		leaf.height = 0
		t.rowidLeaf[rowID] = nodeno
		if t.nAux > 0 {
			var tail []format.Value
			if len(rec.Values) > 2 {
				tail = rec.Values[2:]
			}
			t.rowidAux[rowID] = cloneAuxValues(tail, t.nAux)
		}
		if rowID > t.maxRowID {
			t.maxRowID = rowID
		}
		return nil
	}); err != nil {
		return err
	}

	children := make(map[int64][]int64)
	if err := readShadow(ctx, pgr, parentRoot, func(rowID int64, rec *format.Record) error {
		if len(rec.Values) < 2 || rec.Values[1].Kind != format.ValueInt {
			return fmt.Errorf("vtab: rtree %q: corrupt %s_parent row", t.name, t.name)
		}
		par := rec.Values[1].Int
		child, ok := t.nodes[rowID]
		if !ok {
			return fmt.Errorf("vtab: rtree %q: %s_parent references missing node %d", t.name, t.name, rowID)
		}
		t.parent[rowID] = par
		children[par] = append(children[par], rowID)
		child.height = -1 // marked internal by its parent row below
		return nil
	}); err != nil {
		return err
	}

	// Top-down height assignment from the root.
	root := t.nodes[1]
	if root == nil {
		// No root node: an empty tree (created without InitShadow, or a
		// manually emptied file). Create an empty leaf root lazily; the
		// next mutation persists it.
		t.nodes[1] = &rtNode{nodeno: 1, height: 0}
		t.nextNode = 2
		return nil
	}
	visited := map[int64]bool{1: true}
	queue := []int64{1}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		cn := t.nodes[cur]
		for _, child := range children[cur] {
			if visited[child] {
				return fmt.Errorf("vtab: rtree %q: cyclic parent relation at node %d", t.name, child)
			}
			visited[child] = true
			cn2 := t.nodes[child]
			if cn2 == nil {
				continue
			}
			cn2.height = cn.height - 1
			queue = append(queue, child)
		}
	}
	return nil
}

// shadowRoots resolves the btree roots of the three shadow tables.
func (t *RTreeTable) shadowRoots() (rowidRoot, nodeRoot, parentRoot int64, ok bool) {
	if t.store == nil {
		return 0, 0, 0, false
	}
	r, ok1 := t.store.ShadowRoot(t.name + "_rowid")
	n, ok2 := t.store.ShadowRoot(t.name + "_node")
	p, ok3 := t.store.ShadowRoot(t.name + "_parent")
	return r, n, p, ok1 && ok2 && ok3
}

// readShadow iterates one shadow table, calling fn for each row.
func readShadow(ctx context.Context, pgr pager.Pager, root int64, fn func(rowID int64, rec *format.Record) error) error {
	cur := btree.NewTableCursor(pgr, pager.PageNo(root))
	if err := cur.First(ctx); err != nil {
		cur.Close()
		return err
	}
	defer cur.Close()
	for cur.Valid() {
		rec, _, err := format.DecodeRecord(cur.Payload())
		if err != nil {
			return err
		}
		if err := fn(cur.RowID(), &rec); err != nil {
			return err
		}
		if err := cur.Next(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ---- mutations ----

// rtDirty accumulates the shadow-table rows changed by one mutation so
// they can be flushed in a single transaction.
type rtDirty struct {
	nodes      map[int64]*rtNode
	rowid      map[int64]int64
	rowidAux   map[int64][]format.Value
	parent     map[int64]int64
	delNodes   []int64
	delRowids  []int64
	delParents []int64
}

func newRTDirty() *rtDirty {
	return &rtDirty{
		nodes:    make(map[int64]*rtNode),
		rowid:    make(map[int64]int64),
		rowidAux: make(map[int64][]format.Value),
		parent:   make(map[int64]int64),
	}
}

func cloneAuxValues(vals []format.Value, n int) []format.Value {
	if n <= 0 {
		return nil
	}
	out := make([]format.Value, n)
	for i := 0; i < n; i++ {
		if i < len(vals) {
			v := vals[i]
			if len(v.Bytes) > 0 {
				v.Bytes = append([]byte(nil), v.Bytes...)
			}
			out[i] = v
		} else {
			out[i] = format.Value{Kind: format.ValueNull}
		}
	}
	return out
}

func (t *RTreeTable) extractAux(row []format.Value) []format.Value {
	if t.nAux <= 0 {
		return nil
	}
	start := 1 + t.dims*2
	if start >= len(row) {
		return cloneAuxValues(nil, t.nAux)
	}
	return cloneAuxValues(row[start:], t.nAux)
}

// Insert adds a row. The id column may be NULL, in which case
// max(rowid)+1 is assigned (SQLite rtreeNewRowid).
func (t *RTreeTable) Insert(ctx context.Context, row []format.Value) error {
	_, err := t.InsertReturningRowID(ctx, row)
	return err
}

// InsertReturningRowID implements RowIDReturner: inserts and returns the
// assigned (or supplied) id.
func (t *RTreeTable) InsertReturningRowID(ctx context.Context, row []format.Value) (retID int64, retErr error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return 0, err
	}
	id, coords, explicit, err := t.normalizeRow(row)
	if err != nil {
		return 0, err
	}
	aux := t.extractAux(row)
	mutated := false
	defer func() {
		if retErr != nil && mutated {
			t.invalidateLocked()
		}
	}()
	d := newRTDirty()
	if explicit {
		if _, dup := t.rowidLeaf[id]; dup {
			switch t.conflict {
			case "REPLACE":
				mutated = true
				if err := t.deleteRowidLocked(ctx, id, d); err != nil {
					return 0, err
				}
			case "IGNORE":
				return 0, ErrRowIgnored
			default:
				return 0, t.uniqueConstraintError()
			}
		}
	}
	mutated = true
	if err := t.insertCellLocked(ctx, rtCell{key: id, coord: coords}, d); err != nil {
		return 0, err
	}
	if t.nAux > 0 {
		t.rowidAux[id] = aux
		d.rowidAux[id] = aux
	}
	if err := t.flushLocked(ctx, d); err != nil {
		return 0, err
	}
	return id, nil
}

// normalizeRow converts the id column and coordinates, applies the
// x1<=x2-style geometry constraints, and assigns an id for NULL.
func (t *RTreeTable) normalizeRow(row []format.Value) (id int64, coords []float32, explicit bool, err error) {
	if len(row) > 0 && row[0].Kind != format.ValueNull {
		id = rtValueInt(row[0])
		explicit = true
	}
	coords = make([]float32, t.dims*2)
	for i := 0; i < t.dims; i++ {
		var lo, hi float64
		if 1+2*i < len(row) {
			lo = rtValueDouble(row[1+2*i])
		}
		if 2+2*i < len(row) {
			hi = rtValueDouble(row[2+2*i])
		}
		if math.IsNaN(lo) || math.IsNaN(hi) {
			return 0, nil, false, errs.New(errs.Constraint,
				fmt.Sprintf("rtree constraint failed: %s.(%s<=%s)",
					t.name, t.columns[1+2*i], t.columns[2+2*i]))
		}
		fLo := rtValueDown(lo)
		fHi := rtValueUp(hi)
		if !(fLo <= fHi) {
			return 0, nil, false, errs.New(errs.Constraint,
				fmt.Sprintf("rtree constraint failed: %s.(%s<=%s)",
					t.name, t.columns[1+2*i], t.columns[2+2*i]))
		}
		coords[2*i] = fLo
		coords[2*i+1] = fHi
	}
	if !explicit {
		if t.maxRowID == math.MaxInt64 {
			return 0, nil, false, errs.New(errs.Full, "rowid out of order")
		}
		id = t.maxRowID + 1
	}
	return id, coords, explicit, nil
}

func (t *RTreeTable) uniqueConstraintError() error {
	return errs.New(errs.Constraint,
		fmt.Sprintf("UNIQUE constraint failed: %s.%s", t.name, t.columns[0]))
}

// insertCellLocked inserts a cell at the given subtree height: descends
// to the target node, splits when full, and remaps ancestors.
func (t *RTreeTable) insertCellLocked(ctx context.Context, cell rtCell, d *rtDirty) error {
	node := t.chooseLeaf(cell, 0)
	return t.insertIntoNodeLocked(ctx, node, cell, d)
}

// insertIntoNodeLocked inserts cell into node (a subtree of the cell's
// height), splitting if the node is full. The mapping for the cell's key
// (rowid or child node) is updated to the node that ends up holding it.
func (t *RTreeTable) insertIntoNodeLocked(ctx context.Context, node *rtNode, cell rtCell, d *rtDirty) error {
	if len(node.cells) < t.maxCells {
		node.cells = append(node.cells, cell)
		d.nodes[node.nodeno] = node
		t.adjustAncestors(node, d)
		t.setMapping(cell.key, node, d)
		return nil
	}
	// Node full: split. Root splits into two fresh children; non-root
	// nodes keep their number and gain a fresh right sibling.
	all := make([]rtCell, 0, len(node.cells)+1)
	all = append(all, node.cells...)
	all = append(all, cell)
	minC := t.minCells
	if minC < 1 {
		minC = 1
	}
	left, right := quadraticSplit(all, t.dims, minC)

	if node.nodeno == 1 {
		ln := &rtNode{nodeno: t.nextNode, height: node.height, cells: left}
		t.nextNode++
		rn := &rtNode{nodeno: t.nextNode, height: node.height, cells: right}
		t.nextNode++
		node.cells = []rtCell{
			{key: ln.nodeno, coord: cloneCoords(boxOf(left, t.dims))},
			{key: rn.nodeno, coord: cloneCoords(boxOf(right, t.dims))},
		}
		node.height++
		t.treeHeight = node.height
		t.nodes[ln.nodeno] = ln
		t.nodes[rn.nodeno] = rn
		t.parent[ln.nodeno] = 1
		t.parent[rn.nodeno] = 1
		d.nodes[node.nodeno] = node
		d.nodes[ln.nodeno] = ln
		d.nodes[rn.nodeno] = rn
		d.parent[ln.nodeno] = 1
		d.parent[rn.nodeno] = 1
		// Remap every cell that moved into the fresh children.
		for _, c := range left {
			t.setMapping(c.key, ln, d)
		}
		for _, c := range right {
			t.setMapping(c.key, rn, d)
		}
		return nil
	}

	// Non-root split: node keeps its number and the left half; the right
	// half gets a fresh node. The parent gains a new cell for the right
	// sibling (possibly cascading splits). The parent's cell for node is
	// updated to the shrunk left box BEFORE the parent insert/split so
	// any cascade sees the correct box.
	par := t.nodes[t.parent[node.nodeno]]
	for i := range par.cells {
		if par.cells[i].key == node.nodeno {
			par.cells[i].coord = cloneCoords(boxOf(left, t.dims))
			break
		}
	}
	rn := &rtNode{nodeno: t.nextNode, height: node.height, cells: right}
	t.nextNode++
	node.cells = left
	t.nodes[rn.nodeno] = rn
	t.parent[rn.nodeno] = t.parent[node.nodeno]
	d.nodes[node.nodeno] = node
	d.nodes[rn.nodeno] = rn
	d.parent[rn.nodeno] = t.parent[node.nodeno]
	rightCell := rtCell{key: rn.nodeno, coord: cloneCoords(boxOf(right, t.dims))}
	if err := t.insertIntoNodeLocked(ctx, par, rightCell, d); err != nil {
		return err
	}
	// Remap the moved cells.
	for _, c := range left {
		t.setMapping(c.key, node, d)
	}
	for _, c := range right {
		t.setMapping(c.key, rn, d)
	}
	return nil
}

// setMapping records where the cell's key now lives: _rowid for leaf
// cells, _parent for internal cells.
func (t *RTreeTable) setMapping(key int64, node *rtNode, d *rtDirty) {
	if node.height == 0 {
		t.rowidLeaf[key] = node.nodeno
		d.rowid[key] = node.nodeno
		if key > t.maxRowID {
			t.maxRowID = key
		}
	} else {
		t.parent[key] = node.nodeno
		d.parent[key] = node.nodeno
	}
}

// ---- tree geometry helpers ----

// chooseLeaf descends from the root to the leaf that needs the least
// area growth to contain cell, breaking ties by smaller area (SQLite's
// ChooseLeaf).
func (t *RTreeTable) chooseLeaf(cell rtCell, height int) *rtNode {
	node := t.nodes[1]
	for node != nil && node.height > height && len(node.cells) > 0 {
		bestIdx := -1
		var bestGrowth, bestArea float64
		for i, c := range node.cells {
			area := cellArea(c.coord)
			grown := unionArea(c.coord, cell.coord, t.dims)
			growth := grown - area
			if math.IsNaN(growth) {
				growth = math.Inf(1)
			}
			if bestIdx < 0 || growth < bestGrowth || (growth == bestGrowth && area < bestArea) {
				bestIdx = i
				bestGrowth = growth
				bestArea = area
			}
		}
		if bestIdx < 0 {
			break
		}
		node = t.nodes[node.cells[bestIdx].key]
	}
	return node
}

// adjustAncestors recomputes the bounding box of node from its cells and
// propagates it up through the parent cells to the root.
func (t *RTreeTable) adjustAncestors(node *rtNode, d *rtDirty) {
	cur := node
	for cur != nil && cur.nodeno != 1 {
		box := boxOf(cur.cells, t.dims)
		parNo, ok := t.parent[cur.nodeno]
		if !ok {
			return
		}
		par := t.nodes[parNo]
		if par == nil {
			return
		}
		for i := range par.cells {
			if par.cells[i].key == cur.nodeno {
				par.cells[i].coord = cloneCoords(box)
				break
			}
		}
		d.nodes[parNo] = par
		cur = par
	}
}

// boxOf computes the tight bounding box of a cell array.
func boxOf(cells []rtCell, dims int) []float32 {
	box := make([]float32, dims*2)
	if len(cells) == 0 {
		return box
	}
	copy(box, cells[0].coord)
	for _, c := range cells[1:] {
		for i := range box {
			if i%2 == 0 {
				if c.coord[i] < box[i] {
					box[i] = c.coord[i]
				}
			} else {
				if c.coord[i] > box[i] {
					box[i] = c.coord[i]
				}
			}
		}
	}
	return box
}

func cellArea(coord []float32) float64 {
	area := 1.0
	for i := 0; i+1 < len(coord); i += 2 {
		area *= float64(coord[i+1]) - float64(coord[i])
	}
	return area
}

// unionArea returns the area of the box covering both cells.
func unionArea(a, b []float32, dims int) float64 {
	area := 1.0
	for i := 0; i < dims; i++ {
		lo := a[2*i]
		if b[2*i] < lo {
			lo = b[2*i]
		}
		hi := a[2*i+1]
		if b[2*i+1] > hi {
			hi = b[2*i+1]
		}
		area *= float64(hi) - float64(lo)
	}
	return area
}

func cloneCoords(c []float32) []float32 {
	out := make([]float32, len(c))
	copy(out, c)
	return out
}

// quadraticSplit partitions cells into two groups using Guttman's
// quadratic split: pick the seed pair with the largest wasted area, then
// assign each remaining cell to the group whose box grows least (ties:
// smaller box, then fewer cells), while respecting minCells balance.
func quadraticSplit(cells []rtCell, dims, minCells int) (left, right []rtCell) {
	n := len(cells)
	if n <= 2 {
		if n == 1 {
			return cells, nil
		}
		return cells[:1], cells[1:]
	}
	if minCells > n/2 {
		minCells = n / 2
	}
	bestI, bestJ := 0, 1
	bestWaste := math.Inf(-1)
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			waste := unionArea(cells[i].coord, cells[j].coord, dims) -
				cellArea(cells[i].coord) - cellArea(cells[j].coord)
			if waste > bestWaste {
				bestWaste = waste
				bestI, bestJ = i, j
			}
		}
	}
	left = []rtCell{cells[bestI]}
	right = []rtCell{cells[bestJ]}
	leftBox := cloneCoords(left[0].coord)
	rightBox := cloneCoords(right[0].coord)
	assigned := make([]bool, n)
	assigned[bestI] = true
	assigned[bestJ] = true
	remaining := n - 2
	for k := 0; k < n; k++ {
		if assigned[k] {
			continue
		}
		assigned[k] = true
		c := cells[k]
		var toLeft bool
		if len(left)+remaining <= minCells {
			toLeft = true
		} else if len(right)+remaining <= minCells {
			toLeft = false
		} else {
			lArea := cellArea(leftBox)
			rArea := cellArea(rightBox)
			dLeft := unionArea(leftBox, c.coord, dims) - lArea
			dRight := unionArea(rightBox, c.coord, dims) - rArea
			if math.IsNaN(dLeft) {
				dLeft = math.Inf(1)
			}
			if math.IsNaN(dRight) {
				dRight = math.Inf(1)
			}
			toLeft = dLeft < dRight ||
				(dLeft == dRight && lArea < rArea) ||
				(dLeft == dRight && lArea == rArea && len(left) <= len(right))
		}
		remaining--
		if toLeft {
			left = append(left, c)
			leftBox = unionBox(leftBox, c.coord)
		} else {
			right = append(right, c)
			rightBox = unionBox(rightBox, c.coord)
		}
	}
	return left, right
}

func unionBox(a, b []float32) []float32 {
	out := cloneCoords(a)
	for i := range out {
		if i%2 == 0 {
			if b[i] < out[i] {
				out[i] = b[i]
			}
		} else {
			if b[i] > out[i] {
				out[i] = b[i]
			}
		}
	}
	return out
}

// Delete removes the row with the given id; missing ids are a no-op.
func (t *RTreeTable) Delete(ctx context.Context, rowid int64) (retErr error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			t.invalidateLocked()
		}
	}()
	d := newRTDirty()
	if err := t.deleteRowidLocked(ctx, rowid, d); err != nil {
		return err
	}
	if len(d.nodes) == 0 && len(d.delRowids) == 0 {
		return nil
	}
	if err := t.flushLocked(ctx, d); err != nil {
		return err
	}
	return nil
}

// deleteRowidLocked removes one row from the tree, rebalancing when the
// leaf underflows, and collapses the root when it has a single child.
func (t *RTreeTable) deleteRowidLocked(ctx context.Context, rowid int64, d *rtDirty) error {
	leafNo, ok := t.rowidLeaf[rowid]
	if !ok {
		return nil
	}
	leaf := t.nodes[leafNo]
	if leaf == nil {
		return fmt.Errorf("vtab: rtree %q: rowid %d maps to missing node %d", t.name, rowid, leafNo)
	}
	idx := -1
	for i, c := range leaf.cells {
		if c.key == rowid {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("vtab: rtree %q: rowid %d not found in leaf %d", t.name, rowid, leafNo)
	}
	leaf.cells = append(leaf.cells[:idx], leaf.cells[idx+1:]...)
	d.nodes[leafNo] = leaf
	delete(t.rowidLeaf, rowid)
	delete(t.rowidAux, rowid)
	delete(d.rowid, rowid)
	delete(d.rowidAux, rowid)
	d.delRowids = append(d.delRowids, rowid)
	if rowid == t.maxRowID {
		t.maxRowID = 0
		for id := range t.rowidLeaf {
			if id > t.maxRowID {
				t.maxRowID = id
			}
		}
	}

	if leaf.nodeno != 1 && len(leaf.cells) < t.minCells {
		if err := t.removeNodeLocked(ctx, leaf, d); err != nil {
			return err
		}
	} else {
		t.adjustAncestors(leaf, d)
	}
	t.collapseRoot(d)
	return nil
}

// removeNodeLocked detaches node (parent cell + _node/_parent rows) and
// reinserts its remaining cells into the tree at the same height,
// recursing upward when the parent also underflows.
func (t *RTreeTable) removeNodeLocked(ctx context.Context, node *rtNode, d *rtDirty) error {
	parNo, ok := t.parent[node.nodeno]
	if !ok {
		return nil
	}
	par := t.nodes[parNo]
	if par == nil {
		return nil
	}
	for i, c := range par.cells {
		if c.key == node.nodeno {
			par.cells = append(par.cells[:i], par.cells[i+1:]...)
			break
		}
	}
	d.nodes[parNo] = par
	delete(d.nodes, node.nodeno)
	delete(d.parent, node.nodeno)
	d.delNodes = append(d.delNodes, node.nodeno)
	d.delParents = append(d.delParents, node.nodeno)
	delete(t.parent, node.nodeno)
	delete(t.nodes, node.nodeno)

	if par.nodeno != 1 && len(par.cells) < t.minCells {
		if err := t.removeNodeLocked(ctx, par, d); err != nil {
			return err
		}
	} else {
		t.adjustAncestors(par, d)
	}
	for _, c := range node.cells {
		if err := t.reinsertCellLocked(ctx, c, node.height, d); err != nil {
			return err
		}
	}
	return nil
}

// reinsertCellLocked places a cell back into the tree at the given
// subtree height (used when an underfull node is removed).
func (t *RTreeTable) reinsertCellLocked(ctx context.Context, cell rtCell, height int, d *rtDirty) error {
	node := t.chooseLeaf(cell, height)
	if node == nil {
		return fmt.Errorf("vtab: rtree %q: no node at height %d", t.name, height)
	}
	// The chosen node holds a subtree of the cell's height; the cell
	// itself is inserted directly (it is a rowid for leaves, a child
	// node number above them).
	return t.insertIntoNodeLocked(ctx, node, cell, d)
}

// collapseRoot removes the root's single child and folds its content
// into the root, reducing the tree height (SQLite rtreeDeleteRowid).
func (t *RTreeTable) collapseRoot(d *rtDirty) {
	root := t.nodes[1]
	for root != nil && root.height > 0 && len(root.cells) == 1 {
		child := t.nodes[root.cells[0].key]
		if child == nil {
			return
		}
		delete(d.nodes, child.nodeno)
		delete(d.parent, child.nodeno)
		d.delNodes = append(d.delNodes, child.nodeno)
		d.delParents = append(d.delParents, child.nodeno)
		delete(t.parent, child.nodeno)
		delete(t.nodes, child.nodeno)
		root.cells = child.cells
		root.height--
		t.treeHeight = root.height
		for _, c := range root.cells {
			t.setMapping(c.key, root, d)
		}
		d.nodes[1] = root
	}
}

// Update replaces the row identified by oldRowID. A new id that collides
// is deleted first under OR REPLACE, or rejected otherwise; the old row
// is then removed and the new one inserted (SQLite rtree xUpdate).
func (t *RTreeTable) Update(ctx context.Context, oldRowID int64, row []format.Value) (retErr error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return err
	}
	id, coords, _, err := t.normalizeRow(row)
	if err != nil {
		return err
	}
	aux := t.extractAux(row)
	mutated := false
	defer func() {
		if retErr != nil && mutated {
			t.invalidateLocked()
		}
	}()
	d := newRTDirty()
	if id != oldRowID {
		if _, dup := t.rowidLeaf[id]; dup {
			switch t.conflict {
			case "REPLACE":
				mutated = true
				if err := t.deleteRowidLocked(ctx, id, d); err != nil {
					return err
				}
			case "IGNORE":
				return ErrRowIgnored
			default:
				return t.uniqueConstraintError()
			}
		}
	}
	mutated = true
	if err := t.deleteRowidLocked(ctx, oldRowID, d); err != nil {
		return err
	}
	if err := t.insertCellLocked(ctx, rtCell{key: id, coord: coords}, d); err != nil {
		return err
	}
	if t.nAux > 0 {
		t.rowidAux[id] = aux
		d.rowidAux[id] = aux
	}
	if err := t.flushLocked(ctx, d); err != nil {
		return err
	}
	return nil
}

// ---- shadow persistence ----

// flushLocked writes every dirty shadow-table row inside one store
// transaction (the driver's statement transaction when executing).
func (t *RTreeTable) flushLocked(ctx context.Context, d *rtDirty) error {
	return t.store.WithTx(ctx, func(ctx context.Context, tx *pager.Tx) error {
		rowidRoot, nodeRoot, parentRoot, ok := t.shadowRoots()
		if !ok {
			return fmt.Errorf("vtab: rtree %q: shadow tables not found", t.name)
		}
		// SQLite writes shadow rows with INSERT OR REPLACE; an existing
		// node/rowid/parent row is replaced in place.
		write := func(root int64, rowID int64, payload []byte) error {
			in := &btree.SplittingInserter{
				Tx: tx, RootPage: pager.PageNo(root),
				PageSize: tx.PagerPageSize(), Reserved: uint32(tx.PagerReserved()),
			}
			return in.Upsert(ctx, rowID, payload)
		}
		del := func(root int64, rowID int64) error {
			de := &btree.Deleter{
				Tx: tx, RootPage: pager.PageNo(root),
				PageSize: tx.PagerPageSize(), Reserved: uint32(tx.PagerReserved()),
			}
			return de.Delete(ctx, rowID)
		}
		// Deletes run before upserts: a key can appear in both sets (an
		// OR REPLACE id change deletes the old rowid mapping and re-inserts
		// the same key), and a late delete would undo the upsert.
		for _, nodeno := range d.delNodes {
			if err := del(nodeRoot, nodeno); err != nil {
				return fmt.Errorf("vtab: rtree %q: del %s_node(%d): %w", t.name, t.name, nodeno, err)
			}
		}
		for nodeno, n := range d.nodes {
			payload := format.EncodeRecord([]format.Value{
				{Kind: format.ValueInt, Int: nodeno},
				{Kind: format.ValueBlob, Bytes: t.encodeNodeBlob(n)},
			})
			if err := write(nodeRoot, nodeno, payload); err != nil {
				return fmt.Errorf("vtab: rtree %q: write %s_node(%d): %w", t.name, t.name, nodeno, err)
			}
		}
		for _, rowID := range d.delRowids {
			if err := del(rowidRoot, rowID); err != nil {
				return fmt.Errorf("vtab: rtree %q: del %s_rowid(%d): %w", t.name, t.name, rowID, err)
			}
		}
		for rowID, nodeno := range d.rowid {
			vals := make([]format.Value, 0, 2+t.nAux)
			vals = append(vals,
				format.Value{Kind: format.ValueInt, Int: rowID},
				format.Value{Kind: format.ValueInt, Int: nodeno},
			)
			if t.nAux > 0 {
				aux, ok := d.rowidAux[rowID]
				if !ok {
					aux = t.rowidAux[rowID]
				}
				vals = append(vals, cloneAuxValues(aux, t.nAux)...)
			}
			payload := format.EncodeRecord(vals)
			if err := write(rowidRoot, rowID, payload); err != nil {
				return fmt.Errorf("vtab: rtree %q: write %s_rowid(%d): %w", t.name, t.name, rowID, err)
			}
		}
		for _, nodeno := range d.delParents {
			if err := del(parentRoot, nodeno); err != nil {
				return fmt.Errorf("vtab: rtree %q: del %s_parent(%d): %w", t.name, t.name, nodeno, err)
			}
		}
		for nodeno, par := range d.parent {
			payload := format.EncodeRecord([]format.Value{
				{Kind: format.ValueInt, Int: nodeno},
				{Kind: format.ValueInt, Int: par},
			})
			if err := write(parentRoot, nodeno, payload); err != nil {
				return fmt.Errorf("vtab: rtree %q: write %s_parent(%d): %w", t.name, t.name, nodeno, err)
			}
		}
		return nil
	})
}

// ---- transaction / lifecycle hooks ----

// Begin is a no-op: mutations are written to the shadow tables through
// the driver's transaction, so the in-memory tree stays in sync.
func (t *RTreeTable) Begin() error { return nil }

// Commit is a no-op (see Begin).
func (t *RTreeTable) Commit() error { return nil }

// Rollback invalidates the cache; the next access reloads from the
// reverted pager state.
func (t *RTreeTable) Rollback() error {
	t.invalidate()
	return nil
}

// Savepoint invalidates the cache on ROLLBACK TO, whose pager state the
// in-memory tree may no longer match.
func (t *RTreeTable) Savepoint(kind, name string) error {
	if kind == "rollbackto" {
		t.invalidate()
	}
	return nil
}

// Rename updates the table name; shadow-table schema rows are renamed by
// the driver, so the cache is invalidated to reload from the new names.
func (t *RTreeTable) Rename(newName string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.name = newName
	t.invalidateLocked()
	return nil
}

// SetConflictAction records the statement's conflict resolution mode.
func (t *RTreeTable) SetConflictAction(action string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.conflict = strings.ToUpper(action)
}

// ---- query path ----

// BestIndex accepts constraints on the id column and on every coordinate
// column; the full WHERE is still applied as a residual filter by the
// driver, so acceptance only prunes the scan.
func (t *RTreeTable) BestIndex(info *IndexInfo) error {
	for i, c := range info.Constraints {
		switch c.Op {
		case "=", "<", "<=", ">", ">=":
			info.Used[i] = c.Column >= 0 && c.Column <= t.dims*2
		default:
			info.Used[i] = false
		}
	}
	if len(info.OrderBy) > 0 {
		info.OrderUsed = make([]bool, len(info.OrderBy))
	}
	info.Cost = 28.0
	return nil
}

// Open scans the whole tree.
func (t *RTreeTable) Open(ctx context.Context) (Cursor, error) {
	return t.OpenWithConstraints(ctx, nil)
}

// OpenWithConstraints scans the tree, pruning subtrees whose bounding
// boxes cannot contain a match (SQLite's rtreeNonleafConstraint).
func (t *RTreeTable) OpenWithConstraints(ctx context.Context, info *IndexInfo) (Cursor, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return nil, err
	}
	var cons []Constraint
	if info != nil {
		for i, c := range info.Constraints {
			if i < len(info.Used) && info.Used[i] {
				cons = append(cons, c)
			}
		}
	}
	var rows []rtRow
	root := t.nodes[1]
	if root != nil {
		stack := []*rtNode{root}
		for len(stack) > 0 {
			node := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if node == nil {
				continue
			}
			if node.height == 0 {
				for _, c := range node.cells {
					if rtRowMatches(c.key, c.coord, cons, t) {
						row := rtRow{id: c.key, coord: c.coord}
						if t.nAux > 0 {
							row.aux = cloneAuxValues(t.rowidAux[c.key], t.nAux)
						}
						rows = append(rows, row)
					}
				}
			} else {
				for _, c := range node.cells {
					if rtBoxMayMatch(c.coord, cons, t) {
						stack = append(stack, t.nodes[c.key])
					}
				}
			}
		}
	}
	return &rtCursor{table: t, rows: rows}, nil
}

// rtRow is one scan result snapshot.
type rtRow struct {
	id    int64
	coord []float32
	aux   []format.Value
}

// rtCursor iterates a snapshot of matching rows; safe against concurrent
// table mutation (UPDATE/DELETE during the scan).
type rtCursor struct {
	table *RTreeTable
	rows  []rtRow
	pos   int
}

func (c *rtCursor) Next(ctx context.Context) (*Row, error) {
	if c.pos >= len(c.rows) {
		return nil, nil
	}
	r := c.rows[c.pos]
	c.pos++
	vals := make([]format.Value, 0, 1+len(r.coord)+len(r.aux))
	vals = append(vals, format.Value{Kind: format.ValueInt, Int: r.id})
	for _, f := range r.coord {
		vals = append(vals, format.Value{Kind: format.ValueFloat, Float: float64(f)})
	}
	vals = append(vals, r.aux...)
	return &Row{RowID: r.id, Values: vals}, nil
}

func (c *rtCursor) Close(ctx context.Context) error { return nil }

// compareInt64Float64 returns -1 if a < b, 0 if a == b, +1 if a > b.
// Callers must handle NaN before calling.
func compareInt64Float64(a int64, b float64) int {
	if b < -9223372036854775808.0 {
		return 1
	}
	if b >= 9223372036854775808.0 {
		return -1
	}
	trunc := math.Trunc(b)
	bi := int64(trunc)
	if a < bi {
		return -1
	}
	if a > bi {
		return 1
	}
	if b > trunc {
		return -1
	}
	if b < trunc {
		return 1
	}
	return 0
}

func evalCmpOp(cmp int, op string) bool {
	switch op {
	case "=":
		return cmp == 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	case ">=":
		return cmp >= 0
	}
	return true
}

// rtRowMatches applies leaf-level constraints with exact float32
// comparisons against the stored coordinates (rtreeLeafConstraint).
// Non-numeric TEXT/BLOB constraints are deferred to the driver's SQL
// residual filter so SQLite storage-class ordering is never violated.
func rtRowMatches(id int64, coord []float32, cons []Constraint, t *RTreeTable) bool {
	for _, c := range cons {
		if c.Value.Kind == format.ValueNull {
			return false
		}
		if c.Value.Kind == format.ValueText || c.Value.Kind == format.ValueBlob {
			continue
		}
		if c.Column == 0 {
			var cmp int
			switch c.Value.Kind {
			case format.ValueInt:
				switch {
				case id < c.Value.Int:
					cmp = -1
				case id > c.Value.Int:
					cmp = 1
				}
			case format.ValueFloat:
				if math.IsNaN(c.Value.Float) {
					return false
				}
				cmp = compareInt64Float64(id, c.Value.Float)
			}
			if !evalCmpOp(cmp, c.Op) {
				return false
			}
			continue
		}
		if c.Column < 1 || c.Column > len(coord) {
			continue
		}
		v := rtValueDouble(c.Value)
		if math.IsNaN(v) {
			return false
		}
		f := float64(coord[c.Column-1])
		switch c.Op {
		case "=":
			if f != v {
				return false
			}
		case "<":
			if !(f < v) {
				return false
			}
		case "<=":
			if !(f <= v) {
				return false
			}
		case ">":
			if !(f > v) {
				return false
			}
		case ">=":
			if !(f >= v) {
				return false
			}
		}
	}
	return true
}

// rtBoxMayMatch applies internal-node pruning exactly like SQLite's
// rtreeNonleafConstraint: a subtree can match only when its bounding
// box overlaps the query region. Both bounds of a coordinate pair are
// tested against the pair's lower/upper floats; id-column constraints
// cannot prune internal nodes.
func rtBoxMayMatch(coord []float32, cons []Constraint, t *RTreeTable) bool {
	for _, c := range cons {
		if c.Value.Kind == format.ValueNull {
			return false
		}
		if c.Value.Kind == format.ValueText || c.Value.Kind == format.ValueBlob {
			continue
		}
		if c.Column == 0 || c.Column < 1 || c.Column > len(coord) {
			continue
		}
		v := rtValueDouble(c.Value)
		if math.IsNaN(v) {
			return false
		}
		pair := (c.Column - 1) &^ 1
		lo := float64(coord[pair])
		hi := float64(coord[pair+1])
		switch c.Op {
		case "<":
			if !(v > lo) {
				return false
			}
		case "<=":
			if !(v >= lo) {
				return false
			}
		case ">":
			if !(v < hi) {
				return false
			}
		case ">=":
			if !(v <= hi) {
				return false
			}
		case "=":
			if !(lo <= v && v <= hi) {
				return false
			}
		}
	}
	return true
}

// Compile-time interface checks.
var (
	_ Table             = (*RTreeTable)(nil)
	_ BestIndexer       = (*RTreeTable)(nil)
	_ ConstrainedOpener = (*RTreeTable)(nil)
	_ ShadowDDLer       = (*RTreeTable)(nil)
	_ Transactioner     = (*RTreeTable)(nil)
	_ Renamer           = (*RTreeTable)(nil)
	_ ShadowOwner       = (*RTreeTable)(nil)
	_ Storer            = (*RTreeTable)(nil)
	_ ShadowInitializer = (*RTreeTable)(nil)
	_ RowIDReturner     = (*RTreeTable)(nil)
	_ ConflictSetter    = (*RTreeTable)(nil)
	_ Savepointer       = (*RTreeTable)(nil)
)

// rtValueDown rounds a double toward negative infinity for float32
// storage (SQLite rtreeValueDown): if float32(d) lands above d, nudge
// toward zero so the stored lower bound never exceeds the input.
func rtValueDown(d float64) float32 {
	f := float32(d)
	if float64(f) > d {
		if d < 0 {
			f = float32(d * rtRoundAway)
		} else {
			f = float32(d * rtRoundTowards)
		}
	}
	return f
}

// rtValueUp rounds a double toward positive infinity for float32
// storage (SQLite rtreeValueUp): if float32(d) lands below d, nudge
// away from zero so the stored upper bound never falls below input.
func rtValueUp(d float64) float32 {
	f := float32(d)
	if float64(f) < d {
		if d < 0 {
			f = float32(d * rtRoundTowards)
		} else {
			f = float32(d * rtRoundAway)
		}
	}
	return f
}

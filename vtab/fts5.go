package vtab

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/eslizn/cbs/engine/btree"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
)

// FTS5Module implements the fts5 (and fts3/fts4) virtual-table module.
// Data persists through SQLite-compatible shadow tables (_data, _idx,
// _content, _docsize, _config) so files interoperate with the reference.
type FTS5Module struct {
	legacy bool // fts3/fts4 reject a second MATCH constraint on one table.
}

// Create builds a new FTS5Table from the CREATE VIRTUAL TABLE arguments.
// args[0] is the table name; the rest are column definitions and options.
func (m *FTS5Module) Create(args []string) (Table, error) {
	t, err := newFTS5Table(args)
	if err != nil {
		return nil, err
	}
	t.legacy = m.legacy
	return t, nil
}

// fts5ContentMode mirrors SQLite FTS5_CONTENT_* values.
type fts5ContentMode int

const (
	fts5ContentNormal    fts5ContentMode = iota
	fts5ContentNone                      // contentless
	fts5ContentExternal                  // external content table
	fts5ContentUnindexed                 // unindexed external content
)

const (
	fts5DetailFull   = "full"
	fts5DetailColumn = "column"
	fts5DetailNone   = "none"
)

// FTS5Table is one FTS5 virtual table instance.
type FTS5Table struct {
	mu     sync.Mutex
	name   string
	legacy bool

	cols              []string // user columns
	unindexed         []bool   // per-column unindexed flag
	content           fts5ContentMode
	contentTbl        string // external content table name ("" for normal/contentless)
	contentRow        string // external content rowid column
	contentlessDelete bool   // contentless_delete=1 option
	secureDelete      bool   // 'secure-delete' runtime command
	detail            string
	columnsize        bool
	tokenizer         string // "unicode61"/"ascii" with options
	prefix            []int

	store ShadowStore

	// write state: doclists accumulated since the last flush, keyed by
	// raw token (without the '0' prefix byte).
	pending   map[string]*fts5Doclist
	nextSegid int64

	// read state
	structure *fts5Structure
	cookie    int32
	writeCnt  int64
	pgsz      int // target leaf page size in bytes (0 = default 4096)
}

// newFTS5Table parses the CREATE VIRTUAL TABLE arguments.
func newFTS5Table(args []string) (*FTS5Table, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("fts5: expected table name")
	}
	t := &FTS5Table{
		name:       args[0],
		content:    fts5ContentNormal,
		detail:     fts5DetailFull,
		columnsize: true,
		tokenizer:  "unicode61",
		pending:    make(map[string]*fts5Doclist),
		nextSegid:  1,
	}
	type unindexedOpt struct {
		idx int
		raw string
	}
	var cols []string
	var colUnindexed []bool
	var pendingUnindexed []unindexedOpt
	for i := 1; i < len(args); i++ {
		a := strings.TrimSpace(args[i])
		if a == "" {
			continue
		}
		// Options are NAME=VALUE directives; bare words are column
		// names. Unrecognized directives and duplicates fail exactly
		// like the reference (sqlite3Fts5ConfigParse).
		if eq := strings.IndexByte(a, '='); eq >= 0 {
			name := strings.ToLower(strings.TrimSpace(a[:eq]))
			val := strings.TrimSpace(a[eq+1:])
			switch name {
			case "tokenize":
				t.tokenizer = strings.Trim(val, "'\"")
				if err := checkFTS5TokenizerSpec(t.tokenizer); err != nil {
					return nil, err
				}
			case "prefix":
				unquoted := strings.Trim(val, "'\"")
				parts := strings.Fields(unquoted)
				if len(parts) == 0 {
					return nil, fmt.Errorf("fts5: invalid prefix option: %s", a)
				}
				for _, p := range parts {
					n, err := strconv.Atoi(p)
					if err != nil || n <= 0 {
						return nil, fmt.Errorf("fts5: invalid prefix option: %s", a)
					}
					t.prefix = append(t.prefix, n)
				}
			case "content":
				if t.content != fts5ContentNormal {
					return nil, fmt.Errorf("multiple content=... directives")
				}
				v := strings.Trim(val, "'\"")
				if v == "" {
					t.content = fts5ContentNone
				} else {
					t.content = fts5ContentExternal
					t.contentTbl = v
				}
			case "content_rowid":
				if t.contentRow != "" {
					return nil, fmt.Errorf("multiple content_rowid=... directives")
				}
				t.contentRow = strings.Trim(val, "'\"")
			case "contentless_delete":
				v := strings.Trim(val, "'\"")
				if v != "0" && v != "1" {
					return nil, fmt.Errorf("malformed contentless_delete=... directive")
				}
				t.contentlessDelete = (v == "1")
			case "columnsize":
				b, err := strconv.ParseBool(strings.Trim(val, "'\""))
				if err != nil {
					return nil, fmt.Errorf("fts5: invalid columnsize option: %s", a)
				}
				t.columnsize = b
			case "detail":
				v := strings.Trim(val, "'\"")
				if v != fts5DetailFull && v != fts5DetailColumn && v != fts5DetailNone {
					return nil, fmt.Errorf("fts5: invalid detail option: %s", a)
				}
				t.detail = v
			case "unindexed":
				v := strings.Trim(val, "'\"")
				idx, err := strconv.Atoi(v)
				if err != nil || idx < 0 {
					return nil, fmt.Errorf("fts5: invalid unindexed option: %s", a)
				}
				pendingUnindexed = append(pendingUnindexed, unindexedOpt{idx: idx, raw: a})
			default:
				return nil, fmt.Errorf("unrecognized option: %q", name)
			}
			continue
		}
		colName, unindexed := parseFTS5ColumnArg(a)
		if colName == "" {
			continue
		}
		cols = append(cols, colName)
		colUnindexed = append(colUnindexed, unindexed)
	}
	if t.contentlessDelete && t.content != fts5ContentNone {
		return nil, fmt.Errorf("contentless_delete=1 requires a contentless table")
	}
	if t.contentlessDelete && !t.columnsize {
		return nil, fmt.Errorf("contentless_delete=1 is incompatible with columnsize=0")
	}
	if len(cols) == 0 {
		cols = []string{"content"}
	}
	t.cols = cols
	t.unindexed = make([]bool, len(cols))
	copy(t.unindexed, colUnindexed)
	for _, u := range pendingUnindexed {
		if u.idx >= len(cols) {
			return nil, fmt.Errorf("fts5: invalid unindexed option: %s", u.raw)
		}
		t.unindexed[u.idx] = true
	}
	return t, nil
}

// parseFTS5ColumnArg parses one column argument such as "title UNINDEXED",
// "content TEXT", or "\"my col\" UNINDEXED".
func parseFTS5ColumnArg(arg string) (string, bool) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return "", false
	}
	var name, rest string
	if arg[0] == '"' || arg[0] == '\'' || arg[0] == '`' || arg[0] == '[' {
		closeCh := arg[0]
		if closeCh == '[' {
			closeCh = ']'
		}
		if end := strings.IndexByte(arg[1:], closeCh); end >= 0 {
			name = arg[1 : 1+end]
			rest = arg[2+end:]
		}
	}
	if name == "" {
		fields := strings.Fields(arg)
		name = strings.Trim(fields[0], "'\"`,")
		rest = strings.Join(fields[1:], " ")
	}
	unindexed := false
	for _, mod := range strings.Fields(rest) {
		if strings.EqualFold(mod, "UNINDEXED") {
			unindexed = true
		}
	}
	return name, unindexed
}

// ShadowTables lists the shadow tables owned by this table.
func (t *FTS5Table) ShadowTables() []string {
	names := []string{t.name + "_data", t.name + "_idx"}
	if t.content != fts5ContentExternal && t.content != fts5ContentNone {
		names = append(names, t.name+"_content")
	}
	if t.columnsize {
		names = append(names, t.name+"_docsize")
	}
	return append(names, t.name+"_config")
}

// ShadowDDL returns the shadow-table CREATE TABLE statements exactly as
// SQLite generates them (sqlite3Fts5CreateTable quotes identifiers with
// %Q, i.e. single quotes).
func (t *FTS5Table) ShadowDDL() []string {
	q := func(n string) string { return `'` + strings.ReplaceAll(n, `'`, `''`) + `'` }
	ddl := []string{
		"CREATE TABLE " + q(t.name+"_data") + "(id INTEGER PRIMARY KEY, block BLOB)",
		"CREATE TABLE " + q(t.name+"_idx") + "(segid, term, pgno, PRIMARY KEY(segid, term)) WITHOUT ROWID",
	}
	if t.content == fts5ContentNormal || t.content == fts5ContentUnindexed {
		cols := "id INTEGER PRIMARY KEY"
		for i := range t.cols {
			cols += ", c" + strconv.Itoa(i)
		}
		ddl = append(ddl, "CREATE TABLE "+q(t.name+"_content")+"("+cols+")")
	}
	if t.columnsize {
		if t.contentlessDelete {
			ddl = append(ddl, "CREATE TABLE "+q(t.name+"_docsize")+"(id INTEGER PRIMARY KEY, sz BLOB, origin INTEGER)")
		} else {
			ddl = append(ddl, "CREATE TABLE "+q(t.name+"_docsize")+"(id INTEGER PRIMARY KEY, sz BLOB)")
		}
	}
	ddl = append(ddl, "CREATE TABLE "+q(t.name+"_config")+"(k PRIMARY KEY, v) WITHOUT ROWID")
	return ddl
}

// SetStore injects the connection's shadow-table store.
func (t *FTS5Table) SetStore(store ShadowStore) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.store = store
	t.structure = nil
}

// Begin implements Transactioner.
func (t *FTS5Table) Begin() error { return nil }

// Commit implements Transactioner.
func (t *FTS5Table) Commit() error { return nil }

// Rollback implements Transactioner: discard cached structure and pending
// writes so the next operation reloads from the reverted shadow tables.
func (t *FTS5Table) Rollback() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.structure = nil
	t.pending = make(map[string]*fts5Doclist)
	return nil
}

// Savepoint implements Savepointer: invalidate cached state on ROLLBACK TO.
func (t *FTS5Table) Savepoint(kind, _ string) error {
	if kind == "rollbackto" {
		return t.Rollback()
	}
	return nil
}

// InitShadow initializes the empty index: the averages and structure
// records plus the version config row (mirrors fts5IndexReinit and
// sqlite3Fts5StorageConfigValue).
func (t *FTS5Table) InitShadow(ctx context.Context, tx *pager.Tx, pageSize int, reserved uint32) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	dataRoot, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	put := func(rowID int64, blob []byte) error {
		in := &btree.SplittingInserter{
			Tx: tx, RootPage: pager.PageNo(dataRoot),
			PageSize: uint32(pageSize), Reserved: reserved,
		}
		payload := format.EncodeRecord([]format.Value{
			{Kind: format.ValueInt, Int: rowID},
			{Kind: format.ValueBlob, Bytes: blob},
		})
		return in.Insert(ctx, rowID, payload)
	}
	// Averages record: empty (no documents).
	if err := put(fts5AveragesRowid, nil); err != nil {
		return err
	}
	// Structure record: no levels, no segments, cookie 0, write counter 0.
	if err := put(fts5StructureRowid, fts5EncodeStructure(0, nil, 0)); err != nil {
		return err
	}
	// version config row (WITHOUT ROWID table: index b-tree keyed by
	// the (k, v) record).
	cfgRoot, ok := t.store.ShadowRoot(t.name + "_config")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_config shadow table not found", t.name, t.name)
	}
	cfgIn := &btree.IndexInserter{
		Tx: tx, RootPage: pager.PageNo(cfgRoot),
		PageSize: uint32(pageSize), Reserved: reserved,
	}
	payload := format.EncodeRecord([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("version")},
		{Kind: format.ValueInt, Int: 4},
	})
	return cfgIn.Insert(ctx, payload)
}

// Schema returns the user-facing column schema.
func (t *FTS5Table) Schema() *Schema {
	aff := make([]string, len(t.cols))
	for i := range aff {
		aff[i] = "TEXT"
	}
	return &Schema{Names: t.cols, Affinity: aff}
}

// CommandColumn returns the hidden column name (the table's own name)
// used to invoke special commands.
func (t *FTS5Table) CommandColumn() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.name
}

// Rename updates the table name after ALTER TABLE ... RENAME TO.
func (t *FTS5Table) Rename(newName string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.name = newName
	t.structure = nil
	return nil
}

var _ Module = (*FTS5Module)(nil)
var _ Table = (*FTS5Table)(nil)
var _ ShadowOwner = (*FTS5Table)(nil)
var _ ShadowDDLer = (*FTS5Table)(nil)
var _ Storer = (*FTS5Table)(nil)
var _ ShadowInitializer = (*FTS5Table)(nil)
var _ Renamer = (*FTS5Table)(nil)
var _ Transactioner = (*FTS5Table)(nil)
var _ Savepointer = (*FTS5Table)(nil)

package vtab

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/engine/format"
)

// NewKVTable exposes a cloud/kv.Store using the official bcv_kv schema. The
// store remains connection-local; transaction hooks decide when dirty values
// are committed through backend OCC.
func NewKVTable(store *kv.Store) Table {
	return &kvTable{
		store:      store,
		rows:       make(map[int64]string),
		keyToRowID: make(map[string]int64),
	}
}

// NewKVMetaTable exposes the metadata companion required by the official
// daemonless VFS. It uses the backend object's modification time for both
// date fields when a backend does not expose separate HTTP headers.
func NewKVMetaTable(store *kv.Store) Table { return &kvMetaTable{store: store} }

type kvMetaTable struct{ store *kv.Store }

func (*kvMetaTable) Schema() *Schema {
	return &Schema{Names: []string{"name", "value"}, Affinity: []string{"TEXT", "TEXT"}}
}
func (t *kvMetaTable) Open(context.Context) (Cursor, error) {
	_, dateHeader, modifiedHeader, dateTime, modified := t.store.Metadata()
	date := formatHTTPMetadata(dateHeader, dateTime)
	lastModified := formatHTTPMetadata(modifiedHeader, modified)
	return &kvCursor{rows: []Row{
		{RowID: 1, Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("date")}, {Kind: format.ValueText, Bytes: date}}},
		{RowID: 2, Values: []format.Value{{Kind: format.ValueText, Bytes: []byte("last-modified")}, {Kind: format.ValueText, Bytes: lastModified}}},
	}}, nil
}

func formatHTTPMetadata(header string, fallback time.Time) []byte {
	value := fallback
	if header != "" {
		if parsed, err := http.ParseTime(header); err == nil {
			value = parsed
		}
	}
	if value.IsZero() {
		return nil
	}
	return []byte(value.UTC().Format("2006-01-02 15:04:05"))
}
func (*kvMetaTable) Insert(context.Context, []format.Value) error {
	return errors.New("vtab: bcv_kv_meta is read-only")
}
func (*kvMetaTable) Delete(context.Context, int64) error {
	return errors.New("vtab: bcv_kv_meta is read-only")
}
func (*kvMetaTable) Update(context.Context, int64, []format.Value) error {
	return errors.New("vtab: bcv_kv_meta is read-only")
}

type kvTable struct {
	mu         sync.Mutex
	store      *kv.Store
	rows       map[int64]string
	keyToRowID map[string]int64
	nextRowID  int64
}

func (*kvTable) Schema() *Schema {
	return &Schema{Names: []string{"name", "value"}, Affinity: []string{"TEXT", "TEXT"}}
}

func (t *kvTable) Open(ctx context.Context) (Cursor, error) {
	type kvEntry struct {
		key   []byte
		value []byte
	}
	var entries []kvEntry
	err := t.store.Range(ctx, "", func(key, value []byte) error {
		var valCopy []byte
		if value != nil {
			valCopy = make([]byte, len(value))
			copy(valCopy, value)
		}
		entries = append(entries, kvEntry{
			key:   append([]byte(nil), key...),
			value: valCopy,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	rows := make([]Row, 0, len(entries))
	for _, e := range entries {
		k := string(e.key)
		rowID, ok := t.keyToRowID[k]
		if !ok {
			t.nextRowID++
			rowID = t.nextRowID
			t.keyToRowID[k] = rowID
			t.rows[rowID] = k
		}
		val := format.Value{Kind: format.ValueNull}
		if e.value != nil {
			val = format.Value{Kind: format.ValueText, Bytes: e.value}
		}
		rows = append(rows, Row{RowID: rowID, Values: []format.Value{
			{Kind: format.ValueText, Bytes: e.key},
			val,
		}})
	}
	t.mu.Unlock()
	return &kvCursor{rows: rows}, nil
}

func (t *kvTable) Insert(ctx context.Context, row []format.Value) error {
	key, value, err := kvValues(row)
	if err != nil {
		return err
	}
	return t.store.Put(ctx, key, value)
}

func (t *kvTable) Delete(ctx context.Context, rowid int64) error {
	t.mu.Lock()
	key := t.rows[rowid]
	t.mu.Unlock()
	if key == "" {
		return errors.New("vtab: bcv_kv row is no longer present")
	}
	err := t.store.Delete(ctx, key)
	if err == nil {
		t.mu.Lock()
		if t.rows[rowid] == key {
			delete(t.rows, rowid)
			delete(t.keyToRowID, key)
		}
		t.mu.Unlock()
	}
	return err
}

func (t *kvTable) Update(ctx context.Context, rowid int64, row []format.Value) error {
	newKey, value, err := kvValues(row)
	if err != nil {
		return err
	}
	t.mu.Lock()
	oldKey := t.rows[rowid]
	t.mu.Unlock()
	if oldKey != "" && oldKey != newKey {
		if err := t.store.Delete(ctx, oldKey); err != nil {
			return err
		}
	}
	err = t.store.Put(ctx, newKey, value)
	if err == nil {
		t.mu.Lock()
		if t.rows == nil {
			t.rows = make(map[int64]string)
		}
		if t.keyToRowID == nil {
			t.keyToRowID = make(map[string]int64)
		}
		if oldKey != "" && oldKey != newKey {
			delete(t.keyToRowID, oldKey)
		}
		t.rows[rowid] = newKey
		t.keyToRowID[newKey] = rowid
		t.mu.Unlock()
	}
	return err
}

func (t *kvTable) Begin() error { return nil }

func (t *kvTable) Commit() error {
	return t.store.Commit(context.Background())
}

func (t *kvTable) Rollback() error {
	t.mu.Lock()
	clear(t.rows)
	clear(t.keyToRowID)
	t.mu.Unlock()
	t.store.Discard()
	return t.store.Reload(context.Background())
}

func (t *kvTable) Savepoint(kind, name string) error {
	switch kind {
	case "savepoint":
		t.store.Savepoint(name)
	case "rollbackto":
		t.mu.Lock()
		clear(t.rows)
		clear(t.keyToRowID)
		t.mu.Unlock()
		t.store.RollbackTo(name)
	case "release":
		t.store.Release(name)
	}
	return nil
}

func kvValues(row []format.Value) (string, []byte, error) {
	if len(row) < 2 || row[0].Kind != format.ValueText {
		return "", nil, errors.New("vtab: bcv_kv requires TEXT name and value")
	}
	if len(row[0].Bytes) == 0 {
		return "", nil, errors.New("vtab: bcv_kv name must not be empty")
	}
	if row[1].Kind == format.ValueNull {
		return string(row[0].Bytes), nil, nil
	}
	if row[1].Kind != format.ValueText && row[1].Kind != format.ValueBlob {
		return "", nil, errors.New("vtab: bcv_kv requires TEXT or BLOB value")
	}
	val := make([]byte, len(row[1].Bytes))
	copy(val, row[1].Bytes)
	return string(row[0].Bytes), val, nil
}

type kvCursor struct {
	rows  []Row
	index int
}

func (c *kvCursor) Next(context.Context) (*Row, error) {
	if c.index >= len(c.rows) {
		return nil, nil
	}
	row := c.rows[c.index]
	c.index++
	return &row, nil
}

func (*kvCursor) Close(context.Context) error { return nil }

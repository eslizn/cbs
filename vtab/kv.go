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
	return &kvTable{store: store, rows: make(map[int64]string)}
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
	mu    sync.Mutex
	store *kv.Store
	rows  map[int64]string
}

func (*kvTable) Schema() *Schema {
	return &Schema{Names: []string{"name", "value"}, Affinity: []string{"TEXT", "TEXT"}}
}

func (t *kvTable) Open(ctx context.Context) (Cursor, error) {
	var rows []Row
	var rowID int64
	var keys []string
	err := t.store.Range(ctx, "", func(key, value []byte) error {
		rowID++
		keyCopy := string(key)
		keys = append(keys, keyCopy)
		rows = append(rows, Row{RowID: rowID, Values: []format.Value{
			{Kind: format.ValueText, Bytes: append([]byte(nil), key...)},
			{Kind: format.ValueText, Bytes: append([]byte(nil), value...)},
		}})
		return nil
	})
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.rows = make(map[int64]string, len(keys))
	for i, key := range keys {
		t.rows[int64(i+1)] = key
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
	return t.store.Delete(ctx, key)
}

func (t *kvTable) Update(ctx context.Context, rowid int64, row []format.Value) error {
	newKey, value, err := kvValues(row)
	if err != nil {
		return err
	}
	t.mu.Lock()
	oldKey := t.rows[rowid]
	t.rows[rowid] = newKey
	t.mu.Unlock()
	if oldKey != "" && oldKey != newKey {
		if err := t.store.Delete(ctx, oldKey); err != nil {
			return err
		}
	}
	return t.store.Put(ctx, newKey, value)
}

func (t *kvTable) Begin() error { return nil }

func (t *kvTable) Commit() error {
	return t.store.Commit(context.Background())
}

func (t *kvTable) Rollback() error {
	return t.store.Reload(context.Background())
}

func kvValues(row []format.Value) (string, []byte, error) {
	if len(row) < 2 || row[0].Kind != format.ValueText {
		return "", nil, errors.New("vtab: bcv_kv requires TEXT name and value")
	}
	if row[1].Kind != format.ValueText && row[1].Kind != format.ValueBlob {
		return "", nil, errors.New("vtab: bcv_kv requires TEXT or BLOB value")
	}
	if len(row[0].Bytes) == 0 {
		return "", nil, errors.New("vtab: bcv_kv name must not be empty")
	}
	return string(row[0].Bytes), append([]byte(nil), row[1].Bytes...), nil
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

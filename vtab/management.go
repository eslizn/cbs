package vtab

import (
	"context"
	"errors"

	"github.com/eslizn/cbs/engine/format"
)

// ManagementSource supplies connection-scoped, read-only diagnostic tables
// such as CloudSQLite's bcv_database and bcv_block. It is deliberately a
// callback rather than a global registry: each connection has different
// daemon/container state.
type ManagementSource interface {
	ManagementRows(ctx context.Context, name string) (*Schema, []Row, error)
}

// NewManagementTable creates an eponymous-style table instance that can be
// installed into a connection catalog without persisting CREATE VIRTUAL
// TABLE SQL. The source is queried for every scan, matching official VFS
// management-table freshness semantics.
func NewManagementTable(name string, source ManagementSource) Table {
	return &managementTable{name: name, source: source}
}

func NewManagementTableWithSchema(name string, source ManagementSource, schema *Schema) Table {
	return &managementTable{name: name, source: source, schema: schema}
}

type managementTable struct {
	name   string
	source ManagementSource
	schema *Schema
}

func (t *managementTable) Schema() *Schema {
	if t.schema != nil {
		return t.schema
	}
	schema, _, err := t.source.ManagementRows(context.Background(), t.name)
	if err != nil || schema == nil {
		return &Schema{}
	}
	return schema
}

func (t *managementTable) Open(ctx context.Context) (Cursor, error) {
	schema, rows, err := t.source.ManagementRows(ctx, t.name)
	if err != nil {
		return nil, err
	}
	return &managementCursor{schema: schema, rows: rows}, nil
}

func (*managementTable) Insert(context.Context, []format.Value) error {
	return errors.New("vtab: management table is read-only")
}
func (*managementTable) Delete(context.Context, int64) error {
	return errors.New("vtab: management table is read-only")
}
func (*managementTable) Update(context.Context, int64, []format.Value) error {
	return errors.New("vtab: management table is read-only")
}

type managementCursor struct {
	schema *Schema
	rows   []Row
	index  int
}

func (c *managementCursor) Next(context.Context) (*Row, error) {
	if c.index >= len(c.rows) {
		return nil, nil
	}
	row := c.rows[c.index]
	c.index++
	return &row, nil
}

func (*managementCursor) Close(context.Context) error { return nil }

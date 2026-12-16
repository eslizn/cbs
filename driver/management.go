package driver

import (
	"context"
	"fmt"
	"time"

	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/internal/daemon/client"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/vtab"
)

var daemonManagementTables = []string{
	"bcv_container", "bcv_database", "bcv_block", "bcv_http_log", "bcv_stat",
}

func installManagementTables(cat *analyzer.Catalog, source vtab.ManagementSource) {
	if cat == nil || source == nil {
		return
	}
	for _, name := range daemonManagementTables {
		if cat.Lookup(name) != nil {
			continue
		}
		schema, _, err := source.ManagementRows(context.Background(), name)
		if err != nil || schema == nil || len(schema.Names) == 0 {
			continue
		}
		table := vtab.NewManagementTableWithSchema(name, source, schema)
		columns := make([]analyzer.Column, len(schema.Names))
		for i, name := range schema.Names {
			affinity := ""
			if i < len(schema.Affinity) {
				affinity = schema.Affinity[i]
			}
			columns[i] = analyzer.Column{Name: name, DeclType: affinity, Affinity: analyzer.AffinityForDeclType(affinity)}
		}
		cat.AddTable(&analyzer.Table{Name: name, Columns: columns, Virtual: true, VirtualTbl: table, VirtualMod: "cbs_management"})
	}
}

func installKVTable(cat *analyzer.Catalog, store *kv.Store) {
	if cat == nil || store == nil {
		return
	}
	if cat.Lookup("bcv_kv") == nil {
		table := vtab.NewKVTable(store)
		schema := table.Schema()
		columns := make([]analyzer.Column, len(schema.Names))
		for i, name := range schema.Names {
			affinity := schema.Affinity[i]
			columns[i] = analyzer.Column{Name: name, DeclType: affinity, Affinity: analyzer.AffinityForDeclType(affinity)}
		}
		cat.AddTable(&analyzer.Table{Name: "bcv_kv", Columns: columns, Virtual: true, VirtualTbl: table, VirtualMod: "bcv_kv"})
	}
	if cat.Lookup("bcv_kv_meta") == nil {
		meta := vtab.NewKVMetaTable(store)
		metaSchema := meta.Schema()
		metaColumns := make([]analyzer.Column, len(metaSchema.Names))
		for i, name := range metaSchema.Names {
			metaColumns[i] = analyzer.Column{Name: name, DeclType: metaSchema.Affinity[i], Affinity: analyzer.AffinityForDeclType(metaSchema.Affinity[i])}
		}
		cat.AddTable(&analyzer.Table{Name: "bcv_kv_meta", Columns: metaColumns, Virtual: true, VirtualTbl: meta, VirtualMod: "bcv_kv_meta"})
	}
}

type daemonManagementSource struct {
	client    *client.Client
	container string
	database  string
}

type localManagementSource struct{ state *cbsState }

func (s *localManagementSource) ManagementRows(ctx context.Context, name string) (*vtab.Schema, []vtab.Row, error) {
	if s == nil || s.state == nil || s.state.cbsFile == nil {
		return nil, nil, fmt.Errorf("cbs: management state is unavailable")
	}
	schema := managementSchema(name)
	if schema == nil {
		return nil, nil, fmt.Errorf("cbs: unsupported management table %q", name)
	}
	snap := s.state.cbsFile.CurrentSnapshot()
	if snap == nil {
		return schema, nil, nil
	}
	textValue := func(v string) format.Value { return format.Value{Kind: format.ValueText, Bytes: []byte(v)} }
	intValue := func(v int64) format.Value { return format.Value{Kind: format.ValueInt, Int: v} }
	blobValue := func(v []byte) format.Value {
		return format.Value{Kind: format.ValueBlob, Bytes: append([]byte(nil), v...)}
	}
	rows := make([]vtab.Row, 0)
	add := func(values ...format.Value) {
		rows = append(rows, vtab.Row{RowID: int64(len(rows) + 1), Values: values})
	}
	switch name {
	case "bcv_container":
		add(textValue("main"), textValue(s.state.storage), textValue(s.state.account), textValue(s.state.container), intValue(0))
	case "bcv_database":
		slots, _ := s.state.cache.Stats()
		db := snap.DB
		add(textValue("main"), textValue(db.Name), intValue(int64(len(db.BlocksOrig))), intValue(int64(slots)), intValue(0), intValue(0), textValue(""), intValue(1), intValue(0), intValue(0))
	case "bcv_block":
		for i, id := range snap.DB.BlocksOrig {
			add(textValue("main"), textValue(snap.DB.Name), intValue(int64(i)), blobValue(id), intValue(0), intValue(0))
		}
	case "bcv_stat":
		slots, pinned := s.state.cache.Stats()
		add(textValue("ncache"), intValue(int64(slots)))
		add(textValue("nlock"), intValue(int64(pinned)))
		add(textValue("cachesize"), intValue(int64(slots)))
		add(textValue("memory_used"), intValue(0))
		add(textValue("memory_highwater"), intValue(0))
		add(textValue("memory_manifest"), intValue(1))
	case "bcv_http_log":
		// No HTTP log entries are retained by the daemonless backend yet.
	}
	return schema, rows, ctx.Err()
}

func (s *daemonManagementSource) ManagementRows(ctx context.Context, name string) (*vtab.Schema, []vtab.Row, error) {
	if s == nil || s.client == nil {
		return nil, nil, fmt.Errorf("cbs daemon: management client is closed")
	}
	schema := managementSchema(name)
	if schema == nil {
		return nil, nil, fmt.Errorf("cbs daemon: unsupported management table %q", name)
	}
	reply, err := s.client.VTab(ctx, name, s.container, s.database, ^uint32(0), 2)
	if err != nil {
		return nil, nil, err
	}
	r := daemonVtabReader{data: reply.Data}
	rows := make([]vtab.Row, 0)
	for !r.done() {
		values, err := decodeManagementRow(&r, name)
		if err != nil {
			return nil, nil, err
		}
		rows = append(rows, vtab.Row{RowID: int64(len(rows) + 1), Values: values})
	}
	return schema, rows, nil
}

func managementSchema(name string) *vtab.Schema {
	var names []string
	var affinity []string
	switch name {
	case "bcv_container":
		names = []string{"name", "storage", "user", "container", "ncleanup"}
		affinity = []string{"TEXT", "TEXT", "TEXT", "TEXT", "INTEGER"}
	case "bcv_database":
		names = []string{"container", "database", "nblock", "ncache", "ndirty", "walfile", "state", "nclient", "nprefetch", "ntrans"}
		affinity = []string{"TEXT", "TEXT", "INTEGER", "INTEGER", "INTEGER", "INTEGER", "TEXT", "INTEGER", "INTEGER", "INTEGER"}
	case "bcv_block":
		names = []string{"container", "database", "blockno", "blockid", "cache", "dirty"}
		affinity = []string{"TEXT", "TEXT", "INTEGER", "BLOB", "INTEGER", "INTEGER"}
	case "bcv_http_log":
		names = []string{"id", "start_time", "end_time", "method", "client", "logmsg", "uri", "httpcode"}
		affinity = []string{"INTEGER", "TEXT", "TEXT", "TEXT", "TEXT", "TEXT", "TEXT", "INTEGER"}
	case "bcv_stat":
		names = []string{"name", "value"}
		affinity = []string{"TEXT", "INTEGER"}
	default:
		return nil
	}
	return &vtab.Schema{Names: names, Affinity: affinity}
}

func decodeManagementRow(r *daemonVtabReader, name string) ([]format.Value, error) {
	textValue := func() (format.Value, error) {
		v, err := r.string()
		return format.Value{Kind: format.ValueText, Bytes: []byte(v)}, err
	}
	intValue := func() (format.Value, error) {
		v, err := r.u32()
		return format.Value{Kind: format.ValueInt, Int: int64(v)}, err
	}
	wideIntValue := func() (format.Value, error) {
		v, err := r.u64()
		return format.Value{Kind: format.ValueInt, Int: int64(v)}, err
	}
	timestampValue := func() (format.Value, error) {
		v, err := r.u64()
		if err != nil {
			return format.Value{}, err
		}
		const julianUnixEpochMs = int64(24405875) * 86400000 / 10
		return format.Value{Kind: format.ValueText, Bytes: []byte(time.UnixMilli(int64(v) - julianUnixEpochMs).UTC().Format("2006-01-02 15:04:05.000"))}, nil
	}
	blobValue := func() (format.Value, error) {
		v, err := r.blob()
		return format.Value{Kind: format.ValueBlob, Bytes: append([]byte(nil), v...)}, err
	}
	var out []format.Value
	appendText := func() error { v, err := textValue(); out = append(out, v); return err }
	appendInt := func() error { v, err := intValue(); out = append(out, v); return err }
	appendWideInt := func() error { v, err := wideIntValue(); out = append(out, v); return err }
	appendTimestamp := func() error { v, err := timestampValue(); out = append(out, v); return err }
	appendBlob := func() error { v, err := blobValue(); out = append(out, v); return err }
	switch name {
	case "bcv_container":
		for i := 0; i < 4; i++ {
			if err := appendText(); err != nil {
				return nil, err
			}
		}
		if err := appendInt(); err != nil {
			return nil, err
		}
	case "bcv_database":
		if err := appendText(); err != nil {
			return nil, err
		}
		if err := appendText(); err != nil {
			return nil, err
		}
		for i := 0; i < 4; i++ {
			if err := appendInt(); err != nil {
				return nil, err
			}
		}
		if err := appendText(); err != nil {
			return nil, err
		}
		for i := 0; i < 3; i++ {
			if err := appendInt(); err != nil {
				return nil, err
			}
		}
	case "bcv_block":
		if err := appendText(); err != nil {
			return nil, err
		}
		if err := appendText(); err != nil {
			return nil, err
		}
		if err := appendInt(); err != nil {
			return nil, err
		}
		if err := appendBlob(); err != nil {
			return nil, err
		}
		if err := appendInt(); err != nil {
			return nil, err
		}
		if err := appendInt(); err != nil {
			return nil, err
		}
	case "bcv_http_log":
		if err := appendWideInt(); err != nil {
			return nil, err
		}
		if err := appendTimestamp(); err != nil {
			return nil, err
		}
		if err := appendTimestamp(); err != nil {
			return nil, err
		}
		for i := 0; i < 4; i++ {
			if err := appendText(); err != nil {
				return nil, err
			}
		}
		if err := appendInt(); err != nil {
			return nil, err
		}
	case "bcv_stat":
		if err := appendText(); err != nil {
			return nil, err
		}
		if err := appendWideInt(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

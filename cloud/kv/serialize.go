package kv

import (
	"context"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/eslizn/cbs/engine/format"
)

// Schema string written into sqlite_schema. Plain (no UNIQUE) so we can
// emit the file without an autoindex root, which our engine does not yet
// support. The runtime guarantees uniqueness at the API level (Put
// rejects empty keys, Range/Get behave correctly with duplicates would
// they ever arise -- but the API itself never inserts duplicates).
const kvSchemaSQL = `CREATE TABLE kv(i INTEGER PRIMARY KEY, k, v)`

// emptyKVBytes returns a byte-for-byte SQLite database file holding the
// empty kv table. Two pages of 4 KiB each: page 1 is the sqlite_schema
// leaf with one entry pointing at page 2; page 2 is an empty kv leaf.
//
// The bytes are deterministic given a fixed schema string and page size,
// so multiple processes can concurrently bootstrap a container without
// risking divergence.
func emptyKVBytes() ([]byte, error) {
	return Serialize(nil)
}

// Serialize rebuilds a complete bcv_kv.bcv file from rows. Rows are
// sorted by key; rowIDs are assigned 1..N. Used by Commit to push the
// post-mutation snapshot to the backend.
//
// The output is exactly 2 pages × pageSize. If the kv content overflows
// page 2, returns ErrOverflow -- callers should consider sharding kv
// usage and avoid storing large objects in kv.
func Serialize(rows []Row) ([]byte, error) {
	const (
		pageSize uint32 = 4096
		nPages          = 2
	)
	out := make([]byte, int(pageSize)*nPages)

	// --- Page 1: header + sqlite_schema leaf -------------------------
	hdr := &format.DBHeader{
		PageSize:        pageSize,
		WriteVersion:    format.FileFormatLegacy,
		ReadVersion:     format.FileFormatLegacy,
		ReservedPerPage: 0,
		SchemaFormat:    4,
		TextEncoding:    format.UTF8,
		// DBSizePages is informational; we set it to 2 so consumers
		// using DBSizePages * PageSize get the truth.
		DBSizePages: nPages,
	}
	if err := hdr.Encode(out[:format.HeaderSize]); err != nil {
		return nil, err
	}

	// Initialise page 1 as a LeafTable with header at offset 100.
	page1 := out[:pageSize]
	pb1, err := format.NewLeafPage(format.LeafTable, page1, 1)
	if err != nil {
		return nil, err
	}
	// sqlite_schema row: (type='table', name='kv', tbl_name='kv',
	// rootpage=2, sql).
	schemaValues := []format.Value{
		{Kind: format.ValueText, Bytes: []byte("table")},
		{Kind: format.ValueText, Bytes: []byte("kv")},
		{Kind: format.ValueText, Bytes: []byte("kv")},
		{Kind: format.ValueInt, Int: 2},
		{Kind: format.ValueText, Bytes: []byte(kvSchemaSQL)},
	}
	schemaPayload := format.EncodeRecord(schemaValues)
	schemaCell := format.EncodeTableLeafCell(1, uint64(len(schemaPayload)), schemaPayload, 0)
	if err := pb1.InsertLeafCell(0, schemaCell.Bytes); err != nil {
		return nil, fmt.Errorf("kv: serialize schema cell: %w", err)
	}

	// --- Page 2: kv table leaf with one cell per row -----------------
	page2 := out[pageSize : 2*pageSize]
	pb2, err := format.NewLeafPage(format.LeafTable, page2, 2)
	if err != nil {
		return nil, err
	}

	// Sort rows by key for stable rowIDs and easier Range invariants.
	sorted := append([]Row(nil), rows...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return string(sorted[i].Key) < string(sorted[j].Key)
	})

	for i, row := range sorted {
		rowID := int64(i + 1)
		// kv schema: (i, k, v). i is INTEGER PRIMARY KEY → stored as
		// NULL in the record (the value lives in rowID).
		values := []format.Value{
			{Kind: format.ValueNull},
			{Kind: format.ValueText, Bytes: row.Key},
			valueFromBytes(row.Value),
		}
		payload := format.EncodeRecord(values)
		cell := format.EncodeTableLeafCell(rowID, uint64(len(payload)), payload, 0)
		// pb.FindLeafTablePosition is fine but we already sorted; appending
		// at end works because rowIDs are ascending.
		if err := pb2.InsertLeafCell(int(pb2.CellCount()), cell.Bytes); err != nil {
			return nil, fmt.Errorf("kv: serialize row %d (key=%q): %w (consider not storing large values)",
				i, row.Key, err)
		}
	}

	// Patch DBSizePages back into page 1 in case Encode/InsertLeafCell
	// touched the header bytes.
	binary.BigEndian.PutUint32(out[28:32], uint32(nPages))
	return out, nil
}

// Row is one kv pair. Used by Serialize and the eventual Commit path.
type Row struct {
	Key   []byte
	Value []byte
}

// valueFromBytes wraps b as a TEXT Value (kv values are usually short
// strings; if we ever need BLOB-typed values we add a second constructor).
func valueFromBytes(b []byte) format.Value {
	if b == nil {
		return format.Value{Kind: format.ValueNull}
	}
	return format.Value{Kind: format.ValueText, Bytes: append([]byte(nil), b...)}
}

// InitEmpty writes an emptyKV file to the backend at manifest.KVFile if
// the object does not already exist. Used by openCBSFs on first-touch of
// a brand-new container.
//
// Returns nil if the object existed (no-op) or was successfully created.
// Any unexpected backend error propagates.
func InitEmpty(ctx context.Context, putIfAbsent func(ctx context.Context, data []byte) error) error {
	data, err := emptyKVBytes()
	if err != nil {
		return err
	}
	return putIfAbsent(ctx, data)
}

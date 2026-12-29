package format

import "unicode/utf16"

// SchemaFormat identifies the sqlite_schema table format version.
// SQLite supports formats 1-6; CBS handles formats 1-3 as a compatibility
// baseline. See the three-valued comment in format_info_metadata comment.
type SchemaFormat uint8

const (
	SchemaFormat1 SchemaFormat = 1 // original sqlite_master: 5 columns (type, name, tbl_name, rootpage, sql)
	SchemaFormat2 SchemaFormat = 2 // sqlite_schema rename, column order unchanged
	SchemaFormat3 SchemaFormat = 3 // adds per-schema entries
)

// SchemaEntry is one row from sqlite_schema (formerly sqlite_master).
//
// Reference: https://www.sqlite.org/schematab.html
type SchemaEntry struct {
	Type      string // "table" | "index" | "view" | "trigger"
	Name      string
	TableName string
	RootPage  uint32       // 0 for views
	SQL       string       // original CREATE statement
	Format    SchemaFormat // schema format version detected
}

// LoadSchema enumerates all rows of sqlite_schema by traversing the b-tree
// rooted at page 1. fetch is a callback that returns the page bytes for any
// page number (typically backed by Pager); encoding is the database
// TextEncoding (used to decode TEXT columns).
//
// Cells with payload that overflows are reassembled by walking the overflow
// chain via fetch.
func LoadSchema(
	fetch func(pgno uint32) ([]byte, error),
	encoding TextEncoding,
	pageSize, reservedPerPage uint32,
) ([]SchemaEntry, error) {
	var entries []SchemaEntry
	visit := newPageStack()
	visit.push(1)
	visited := make(map[uint32]struct{})

	for {
		pgno, ok := visit.pop()
		if !ok {
			break
		}
		if _, seen := visited[pgno]; seen {
			return nil, ErrCorruptCellPointer
		}
		visited[pgno] = struct{}{}
		page, err := fetch(pgno)
		if err != nil {
			return nil, err
		}
		var headerOff uint16
		if pgno == 1 {
			headerOff = HeaderSize
		}
		bt, err := DecodeBTreePage(page, pgno, headerOff)
		if err != nil {
			return nil, err
		}
		// sqlite_schema is a table B-Tree.
		if bt.Type != LeafTable && bt.Type != InteriorTable {
			return nil, ErrUnknownPageType
		}

		if bt.Type == InteriorTable {
			// Push children in reverse so we visit in ascending order
			// (cosmetic: deterministic for tests).
			visit.push(bt.RightMost)
			for i := int(bt.CellCount) - 1; i >= 0; i-- {
				cellBuf, err := bt.CellSlice(i)
				if err != nil {
					return nil, err
				}
				cell, _, err := DecodeTableInteriorCell(cellBuf)
				if err != nil {
					return nil, err
				}
				visit.push(cell.LeftChild)
			}
			continue
		}

		// LeafTable: each cell is one row of sqlite_schema.
		for i := 0; i < int(bt.CellCount); i++ {
			cellBuf, err := bt.CellSlice(i)
			if err != nil {
				return nil, err
			}
			cell, _, err := DecodeTableLeafCell(cellBuf, pageSize, reservedPerPage)
			if err != nil {
				return nil, err
			}

			payload := cell.InlinePayload
			if cell.OverflowFirstPage != 0 {
				full, err := AssemblePayload(fetch, cell.InlinePayload, cell.OverflowFirstPage,
					int(cell.PayloadSize), int(pageSize-reservedPerPage))
				if err != nil {
					return nil, err
				}
				payload = full
			}

			rec, _, err := DecodeRecord(payload)
			if err != nil {
				return nil, err
			}
			entry, err := schemaEntryFromRecord(rec, encoding)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// AssemblePayload concatenates inline payload bytes with the overflow chain
// rooted at firstOverflowPgno, returning the full payload (totalPayload
// bytes). Each overflow page begins with a u32 BE next-page pointer
// followed by usable-4 bytes of payload; usable = pageSize - reservedPerPage.
//
// fetch is called once per overflow page; callers typically wire it to a
// pager / cache. The returned slice is freshly allocated and safe to retain
// past the lifetime of the inline buffer.
//
// If firstOverflowPgno == 0, AssemblePayload simply returns inline (no
// allocation) -- callers may still pass through it unconditionally.
func AssemblePayload(
	fetch func(pgno uint32) ([]byte, error),
	inline []byte,
	firstOverflowPgno uint32,
	totalPayload int,
	usable int,
) ([]byte, error) {
	if firstOverflowPgno == 0 {
		if len(inline) != totalPayload {
			return nil, ErrCellOverflow
		}
		return inline, nil
	}
	if totalPayload < len(inline) || usable <= 4 {
		return nil, ErrCellOverflow
	}
	capHint := totalPayload
	if capHint > len(inline)+64*1024 {
		capHint = len(inline) + 64*1024
	}
	out := make([]byte, 0, capHint)
	out = append(out, inline...)

	visited := make(map[uint32]struct{})
	pgno := firstOverflowPgno
	for pgno != 0 {
		if _, seen := visited[pgno]; seen {
			return nil, ErrCellOverflow
		}
		visited[pgno] = struct{}{}
		page, err := fetch(pgno)
		if err != nil {
			return nil, err
		}
		if len(page) < 4 {
			return nil, ErrCellOverflow
		}
		next := uint32(page[0])<<24 | uint32(page[1])<<16 | uint32(page[2])<<8 | uint32(page[3])

		dataLen := usable - 4
		remaining := totalPayload - len(out)
		if remaining < dataLen {
			dataLen = remaining
		}
		if 4+dataLen > len(page) {
			return nil, ErrCellOverflow
		}
		out = append(out, page[4:4+dataLen]...)
		pgno = next
		if remaining-dataLen <= 0 {
			break
		}
	}
	if len(out) != totalPayload {
		return nil, ErrCellOverflow
	}
	return out, nil
}

func schemaEntryFromRecord(rec Record, encoding TextEncoding) (SchemaEntry, error) {
	if len(rec.Values) < 5 {
		return SchemaEntry{}, ErrInvalidSerialType
	}
	e := SchemaEntry{}
	e.Type = decodeText(rec.Values[0], encoding)
	e.Name = decodeText(rec.Values[1], encoding)
	e.TableName = decodeText(rec.Values[2], encoding)
	if rec.Values[3].Kind == ValueInt {
		e.RootPage = uint32(rec.Values[3].Int)
	}
	e.SQL = decodeText(rec.Values[4], encoding)

	// Detect schema format version.
	// Format 1: 5 columns (type, name, tbl_name, rootpage, sql).
	// Format 2: same 5 columns, name changed from "sqlite_master" to "sqlite_schema".
	// Format 3: 6 columns, adds a "schema" column (the database name).
	if len(rec.Values) >= 6 {
		e.Format = SchemaFormat3
	} else {
		// Check if it's format 1 or 2. The schema table's own entry has
		// name == "sqlite_schema" in format 2+ and "sqlite_master" in
		// format 1. For non-schema-table entries this is ambiguous (formats
		// 1 and 2 have identical column layouts), but the first entry in
		// sqlite_schema is always the schema table itself.
		if e.Name == "sqlite_schema" {
			e.Format = SchemaFormat2
		} else {
			e.Format = SchemaFormat1
		}
	}
	return e, nil
}

// decodeText returns the column as a Go string. UTF-16 is converted to UTF-8.
// NULL or unexpected kinds yield "".
func decodeText(v Value, encoding TextEncoding) string {
	switch v.Kind {
	case ValueText, ValueBlob:
		return decodeTextBytes(v.Bytes, encoding)
	case ValueNull:
		return ""
	default:
		return ""
	}
}

func decodeTextBytes(b []byte, encoding TextEncoding) string {
	switch encoding {
	case UTF16LE, UTF16BE:
		return decodeUTF16(b, encoding == UTF16BE)
	default:
		return string(b)
	}
}

func decodeUTF16(b []byte, bigEndian bool) string {
	if len(b)%2 != 0 {
		return ""
	}
	units := make([]uint16, len(b)/2)
	for i := range units {
		if bigEndian {
			units[i] = uint16(b[i*2])<<8 | uint16(b[i*2+1])
		} else {
			units[i] = uint16(b[i*2+1])<<8 | uint16(b[i*2])
		}
	}
	return string(utf16.Decode(units))
}

// pageStack is a tiny LIFO of page numbers used during sqlite_schema traversal.
type pageStack struct{ s []uint32 }

func newPageStack() *pageStack { return &pageStack{} }
func (p *pageStack) push(v uint32) {
	if v != 0 {
		p.s = append(p.s, v)
	}
}
func (p *pageStack) pop() (uint32, bool) {
	if len(p.s) == 0 {
		return 0, false
	}
	v := p.s[len(p.s)-1]
	p.s = p.s[:len(p.s)-1]
	return v, true
}

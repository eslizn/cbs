// Package format — ptrmap page utility functions.
//
// Pointer-map (ptrmap) pages are used by SQLite to track which parent
// page points to each child page. This is needed for auto-vacuum and
// incremental-vacuum modes. For CBS, the ptrmap is always present in
// the database files but most CBS containers don't use auto-vacuum.
//
// Ptrmap pages live after page 1 (or page 2 when free-list is present)
// and contain 5-byte entries. Each entry maps one page number to its
// parent page number.
//
// Reference: https://www.sqlite.org/fileformat2.html#ptrmap
package format

const (
	// PtrmapEntriesPerPage is how many ptrmap entries fit in one page
	// after accounting for the page header (100 bytes for page 1, 0 for
	// subsequent pages). Each entry is 5 bytes.
	PtrmapEntrySize = 5

	// PtrmapPage1Offset is the header size on page 1 (FileHeader is 100 bytes).
	PtrmapPage1Offset = 100
)

// PtrmapPageNo returns the page number of the ptrmap page that covers
// the given database page pgno. For pageSize bytes per page, ptrmap
// pages start after the database header on page 1 (or after page 2 if
// free-list pages are present, which we simplify to always starting
// from page 1's header region).
//
// Ptrmap covers pages starting from 1: page 1 is covered by the ptrmap
// section on page 1 itself, page 2+3 in separate ptrmap pages.
//
// For simplicity, returns the ptrmap page number that would contain
// pgno's entry assuming ptrmap occupies page 2 onwards (for
// non-autovacuum databases this is largely unused).
func PtrmapPageNo(pageSize uint32, pgno uint32) uint32 {
	if pgno == 0 {
		return 0
	}
	// Page 1's ptrmap is embedded in page 1 itself.
	if pgno == 1 {
		return 1
	}
	// Each ptrmap page can hold (pageSize - 0) / 5 entries for pages beyond 1.
	// For page 1, the first (pageSize - 100) / 5 entries go on page 1 itself.
	// Pages covered by page 1's ptrmap: up to (pageSize - 100)/5 + 1.
	page1Entries := (pageSize - PtrmapPage1Offset) / PtrmapEntrySize
	page1MaxPgno := uint32(page1Entries) // last pgno covered on page 1

	if pgno <= page1MaxPgno {
		return 1
	}

	// Subsequent ptrmap pages cover pages beyond page1MaxPgno.
	perPage := pageSize / PtrmapEntrySize
	remaining := pgno - page1MaxPgno - 1
	ptrIdx := remaining / perPage
	return 2 + ptrIdx
}

// PtrmapEntryIndex returns the 0-based index within the ptrmap page for
// the given pgno's entry. Each entry is 5 bytes.
func PtrmapEntryIndex(pageSize uint32, pgno uint32) int {
	if pgno == 0 {
		return 0
	}
	if pgno == 1 {
		return 0
	}
	page1Entries := (pageSize - PtrmapPage1Offset) / PtrmapEntrySize
	page1MaxPgno := page1Entries

	if pgno <= page1MaxPgno {
		return int(pgno - 1)
	}

	perPage := pageSize / PtrmapEntrySize
	remaining := pgno - page1MaxPgno - 1
	return int(remaining % perPage)
}

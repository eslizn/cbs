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

// PtrmapPageNo returns the page number of the pointer-map page that covers
// pgno (or pgno itself when pgno is a pointer-map page), following SQLite's
// PTRMAP_PAGENO formula (fileformat2 §1.5). Returns 0 for pgno < 2 or usableSize < 5.
func PtrmapPageNo(usableSize uint32, pgno uint32) uint32 {
	if pgno < 2 || usableSize < PtrmapEntrySize {
		return 0
	}
	nPagesPerMapPage := usableSize/PtrmapEntrySize + 1
	iPtrMap := (pgno - 2) / nPagesPerMapPage
	return 2 + iPtrMap*nPagesPerMapPage
}

// PtrmapEntryIndex returns the 0-based index within the ptrmap page for
// the given pgno's entry, or -1 if pgno is page 1, invalid, or itself a ptrmap page.
func PtrmapEntryIndex(usableSize uint32, pgno uint32) int {
	pm := PtrmapPageNo(usableSize, pgno)
	if pm == 0 || pgno == pm {
		return -1
	}
	return int(pgno - pm - 1)
}

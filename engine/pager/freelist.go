package pager

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
)

// SQLite-compatible database-level freelist.
//
// The freelist is a chain of trunk pages anchored in the page-1 header
// (offset 32 = first trunk, offset 36 = free page count). A trunk page
// stores the next trunk in bytes 0-3 and its leaf-page pointers from
// offset 8. Freed pages become leaves of the first trunk while it has
// room; otherwise the freed page becomes a new first trunk pointing at
// the old one. Allocation pops the last leaf, or the trunk itself when
// it has no leaves. See fileformat2.html#freelist.

// FreelistHeaderOffsets: page-1 header fields.
const (
	freelistTrunkOff = 32
	freelistCountOff = 36
)

// errFreelistCorrupt reports an out-of-range freelist reference.
var errFreelistCorrupt = errors.New("pager: corrupt freelist")

// initFreelist snapshots the committed freelist state from page 1.
func (t *Tx) initFreelist(ctx context.Context) error {
	page1, err := t.dirtyPageLocked(ctx, 1)
	if err != nil {
		return err
	}
	t.freelistTrunk = binary.BigEndian.Uint32(page1[freelistTrunkOff : freelistTrunkOff+4])
	t.freelistCount = binary.BigEndian.Uint32(page1[freelistCountOff : freelistCountOff+4])
	// Auto-vacuum flags: bytes 52-55 non-zero select auto-vacuum (full or
	// incremental per bytes 64-67), matching sqlite3.c.
	t.autoVacuum = binary.BigEndian.Uint32(page1[52:56]) != 0
	t.incrVacuum = binary.BigEndian.Uint32(page1[64:68]) != 0
	t.freelistInit = true
	return nil
}

func (t *Tx) ensureFreelist(ctx context.Context) error {
	if !t.freelistInit {
		return t.initFreelist(ctx)
	}
	return nil
}

// maxFreelistTrunkLeaves mirrors SQLite's conservative limit: trunks hold
// at most usableSize/4 - 8 leaf pointers so older SQLite versions accept
// the file.
func (t *Tx) maxFreelistTrunkLeaves() uint32 {
	return uint32(t.pager.UsableSize()/4 - 8)
}

// setHeaderFreelist writes the freelist header fields into the page-1
// buffer (already dirty).
func setHeaderFreelist(page1 []byte, trunk, count uint32) {
	binary.BigEndian.PutUint32(page1[freelistTrunkOff:freelistTrunkOff+4], trunk)
	binary.BigEndian.PutUint32(page1[freelistCountOff:freelistCountOff+4], count)
}

// Free adds pgno to the freelist using SQLite's algorithm. The page must
// not be page 0 or page 1. When secure delete is enabled the page content is zeroed
// first.
func (t *Tx) Free(ctx context.Context, pgno PageNo) error {
	if t.mode != TxWrite {
		return ErrTxReadOnly
	}
	if pgno <= 1 {
		return fmt.Errorf("pager: cannot free page %d", pgno)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrTxClosed
	}
	if err := t.ensureFreelist(ctx); err != nil {
		return err
	}

	page1, err := t.dirtyPageLocked(ctx, 1)
	if err != nil {
		return err
	}
	freePage, err := t.dirtyPageLocked(ctx, pgno)
	if err != nil {
		return err
	}
	var trunkPage []byte
	oldCount := t.freelistCount
	if oldCount != 0 {
		trunkPage, err = t.dirtyPageLocked(ctx, PageNo(t.freelistTrunk))
		if err != nil {
			return err
		}
	}
	// In auto-vacuum databases every page is described by the pointer map;
	// a freed page is marked PTRMAP_FREEPAGE (SQLite's freePage()).
	if t.autoVacuum {
		if err := t.ptrmapSetLocked(ctx, pgno, PtrmapFreePage, 0); err != nil {
			return err
		}
	}
	// Secure delete: overwrite the content with zeros before chaining.
	if t.pager.isSecureDelete() {
		clear(freePage)
	}
	t.freed[pgno] = struct{}{}
	t.freelistCount++

	if oldCount != 0 {
		nLeaf := binary.BigEndian.Uint32(trunkPage[4:8])
		if nLeaf < t.maxFreelistTrunkLeaves() {
			// Append the freed page as a leaf of the first trunk.
			binary.BigEndian.PutUint32(trunkPage[4:8], nLeaf+1)
			binary.BigEndian.PutUint32(trunkPage[8+nLeaf*4:12+nLeaf*4], uint32(pgno))
			setHeaderFreelist(page1, t.freelistTrunk, t.freelistCount)
			return nil
		}
		// Trunk full: the freed page becomes the new first trunk pointing
		// at the old trunk.
		binary.BigEndian.PutUint32(freePage[0:4], t.freelistTrunk)
		binary.BigEndian.PutUint32(freePage[4:8], 0)
		t.freelistTrunk = uint32(pgno)
		setHeaderFreelist(page1, t.freelistTrunk, t.freelistCount)
		return nil
	}
	// Empty freelist: the freed page becomes the first trunk.
	binary.BigEndian.PutUint32(freePage[0:4], 0)
	binary.BigEndian.PutUint32(freePage[4:8], 0)
	t.freelistTrunk = uint32(pgno)
	setHeaderFreelist(page1, t.freelistTrunk, t.freelistCount)
	return nil
}

// popFreePage removes one page from the freelist. Returns (0, false) when
// the freelist is empty.
func (t *Tx) popFreePage(ctx context.Context) (PageNo, bool, error) {
	if t.freelistCount == 0 {
		return 0, false, nil
	}
	page1, err := t.dirtyPageLocked(ctx, 1)
	if err != nil {
		return 0, false, err
	}
	iTrunk := t.freelistTrunk
	if iTrunk <= 1 {
		return 0, false, errFreelistCorrupt
	}
	trunkPage, err := t.dirtyPageLocked(ctx, PageNo(iTrunk))
	if err != nil {
		return 0, false, err
	}
	k := binary.BigEndian.Uint32(trunkPage[4:8])
	if k == 0 {
		// The trunk itself is the allocated page; the next trunk takes over.
		t.freelistCount--
		t.freelistTrunk = binary.BigEndian.Uint32(trunkPage[0:4])
		setHeaderFreelist(page1, t.freelistTrunk, t.freelistCount)
		delete(t.freed, PageNo(iTrunk))
		return PageNo(iTrunk), true, nil
	}
	maxLeaves := uint32((t.pager.UsableSize() - 8) / 4)
	if k > maxLeaves {
		return 0, false, errFreelistCorrupt
	}
	// Pop the last leaf.
	pgno := binary.BigEndian.Uint32(trunkPage[8+(k-1)*4 : 12+(k-1)*4])
	if pgno <= 1 {
		return 0, false, errFreelistCorrupt
	}
	t.freelistCount--
	setHeaderFreelist(page1, t.freelistTrunk, t.freelistCount)
	binary.BigEndian.PutUint32(trunkPage[4:8], k-1)
	delete(t.freed, PageNo(pgno))
	return PageNo(pgno), true, nil
}

// popFreePageExact removes the given page from the freelist wherever it
// sits (trunk or leaf of any trunk), mirroring SQLite's BTALLOC_EXACT
// search. Returns errFreelistCorrupt when the page is not on the list.
func (t *Tx) popFreePageExact(ctx context.Context, pgno PageNo) error {
	page1, err := t.dirtyPageLocked(ctx, 1)
	if err != nil {
		return err
	}
	iTrunk := PageNo(t.freelistTrunk)
	var prevTrunk PageNo
	// Bound the walk like SQLite's allocateBtreePage search (nSearch > n):
	// a cyclic or corrupt trunk chain must error out, not loop forever.
	searchBudget := t.freelistCount + 1
	maxLeaves := uint32((t.pager.UsableSize() - 8) / 4)
	for iTrunk != 0 {
		if searchBudget == 0 {
			return errFreelistCorrupt
		}
		searchBudget--
		trunkPage, err := t.dirtyPageLocked(ctx, iTrunk)
		if err != nil {
			return err
		}
		nextTrunk := PageNo(binary.BigEndian.Uint32(trunkPage[0:4]))
		k := binary.BigEndian.Uint32(trunkPage[4:8])
		if k > maxLeaves {
			return errFreelistCorrupt
		}
		if iTrunk == pgno {
			// Remove this trunk from the chain; if it has leaves, the
			// first leaf becomes the new trunk (SQLite's promote).
			if k > 0 {
				newTrunk := PageNo(binary.BigEndian.Uint32(trunkPage[8:12]))
				newTrunkPage, err := t.dirtyPageLocked(ctx, newTrunk)
				if err != nil {
					return err
				}
				copy(newTrunkPage[0:4], trunkPage[0:4])
				binary.BigEndian.PutUint32(newTrunkPage[4:8], k-1)
				copy(newTrunkPage[8:8+(k-1)*4], trunkPage[12:12+(k-1)*4])
				if prevTrunk == 0 {
					t.freelistTrunk = uint32(newTrunk)
				} else {
					prevPage, err := t.dirtyPageLocked(ctx, prevTrunk)
					if err != nil {
						return err
					}
					binary.BigEndian.PutUint32(prevPage[0:4], uint32(newTrunk))
				}
			} else {
				if prevTrunk == 0 {
					t.freelistTrunk = uint32(nextTrunk)
				} else {
					prevPage, err := t.dirtyPageLocked(ctx, prevTrunk)
					if err != nil {
						return err
					}
					binary.BigEndian.PutUint32(prevPage[0:4], uint32(nextTrunk))
				}
			}
			t.freelistCount--
			setHeaderFreelist(page1, t.freelistTrunk, t.freelistCount)
			return nil
		}
		// Look for pgno among this trunk's leaves.
		for i := uint32(0); i < k; i++ {
			leaf := PageNo(binary.BigEndian.Uint32(trunkPage[8+i*4 : 12+i*4]))
			if leaf == pgno {
				// Swap with the last leaf and drop the count.
				last := binary.BigEndian.Uint32(trunkPage[8+(k-1)*4 : 12+(k-1)*4])
				binary.BigEndian.PutUint32(trunkPage[8+i*4:12+i*4], last)
				binary.BigEndian.PutUint32(trunkPage[4:8], k-1)
				t.freelistCount--
				setHeaderFreelist(page1, t.freelistTrunk, t.freelistCount)
				return nil
			}
		}
		prevTrunk = iTrunk
		iTrunk = nextTrunk
	}
	return errFreelistCorrupt
}

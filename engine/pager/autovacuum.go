package pager

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/eslizn/cbs/engine/format"
)

// Pointer-map and auto-vacuum support (fileformat2 §3, mirroring
// sqlite3.c btree.c).
//
// A pointer map is maintained only in auto-vacuum databases. One byte of
// type plus a 4-byte big-endian parent page number describe every
// non-ptrmap page; the map itself lives on dedicated ptrmap pages whose
// own entries are never stored. The map exists so that page relocation
// (auto-vacuum / incremental_vacuum) can find the single pointer that
// references a page and rewrite it when the page moves.

// Pointer-map entry types (PTRMAP_* in sqlite3.c).
const (
	PtrmapRootPage  = 1 // page is a b-tree root; parent unused
	PtrmapFreePage  = 2 // page is on the freelist; parent unused
	PtrmapOverflow1 = 3 // first overflow page; parent = page with the cell
	PtrmapOverflow2 = 4 // later overflow page; parent = previous overflow page
	PtrmapBTree     = 5 // non-root b-tree page; parent = interior page
)

// errPtrmapCorrupt reports an invalid pointer-map entry.
var errPtrmapCorrupt = errors.New("pager: corrupt pointer map")

// ptrmapPageno returns the pointer-map page that covers pgno, or pgno
// itself when pgno is a pointer-map page (SQLite's PTRMAP_PAGENO). Returns
// 0 for pgno < 2 (page 1 is never mapped).
func ptrmapPageno(pageSize, usable uint32, pgno PageNo) PageNo {
	if pgno < 2 {
		return 0
	}
	nPagesPerMapPage := usable/5 + 1
	iPtrMap := (uint32(pgno) - 2) / nPagesPerMapPage
	ret := iPtrMap*nPagesPerMapPage + 2
	// The pending-byte page is skipped by SQLite; it only matters for
	// files beyond 2^30 pages, so the adjustment is omitted here.
	return PageNo(ret)
}

// IsPtrmapPage reports whether pgno is a pointer-map page in an
// auto-vacuum database.
func (t *Tx) IsPtrmapPage(pgno PageNo) bool {
	if !t.autoVacuum {
		return false
	}
	return ptrmapPageno(uint32(t.pager.pageSize), uint32(t.pager.UsableSize()), pgno) == pgno
}

// PtrmapSet writes the pointer-map entry for pgno. It is a no-op when the
// database is not in auto-vacuum mode. Pointer-map pages themselves and
// page 1 are never mapped.
func (t *Tx) PtrmapSet(ctx context.Context, pgno PageNo, etype uint8, parent uint32) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrTxClosed
	}
	// Load the header flags first: the auto-vacuum mode lives on page 1
	// and is not known until the freelist/header state is initialised.
	if err := t.ensureFreelist(ctx); err != nil {
		return err
	}
	if !t.autoVacuum {
		return nil
	}
	return t.ptrmapSetLocked(ctx, pgno, etype, parent)
}

func (t *Tx) ptrmapSetLocked(ctx context.Context, pgno PageNo, etype uint8, parent uint32) error {
	if t.closed {
		return ErrTxClosed
	}
	if err := t.ensureFreelist(ctx); err != nil {
		return err
	}
	if pgno < 2 || t.IsPtrmapPage(pgno) {
		return nil
	}
	usable := uint32(t.pager.UsableSize())
	iPtrmap := ptrmapPageno(uint32(t.pager.pageSize), usable, pgno)
	page, err := t.dirtyPageLocked(ctx, iPtrmap)
	if err != nil {
		return err
	}
	off := 5 * (uint32(pgno) - uint32(iPtrmap) - 1)
	if off > usable-5 {
		return fmt.Errorf("pager: ptrmap entry offset %d out of range", off)
	}
	page[off] = etype
	binary.BigEndian.PutUint32(page[off+1:off+5], parent)
	return nil
}

// PtrmapGet reads the pointer-map entry for pgno. It returns
// errPtrmapCorrupt when the database is not in auto-vacuum mode or the
// entry type is invalid.
func (t *Tx) PtrmapGet(ctx context.Context, pgno PageNo) (uint8, uint32, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0, 0, ErrTxClosed
	}
	if err := t.ensureFreelist(ctx); err != nil {
		return 0, 0, err
	}
	return t.ptrmapGetLocked(ctx, pgno)
}

// ptrmapGetLocked is PtrmapGet for callers that already hold t.mu.
func (t *Tx) ptrmapGetLocked(ctx context.Context, pgno PageNo) (uint8, uint32, error) {
	if !t.autoVacuum {
		return 0, 0, errPtrmapCorrupt
	}
	usable := uint32(t.pager.UsableSize())
	iPtrmap := ptrmapPageno(uint32(t.pager.pageSize), usable, pgno)
	page, err := t.pageLocked(ctx, iPtrmap)
	if err != nil {
		return 0, 0, err
	}
	off := 5 * (uint32(pgno) - uint32(iPtrmap) - 1)
	if off > usable-5 {
		return 0, 0, errPtrmapCorrupt
	}
	etype := page[off]
	if etype < PtrmapRootPage || etype > PtrmapBTree {
		return 0, 0, errPtrmapCorrupt
	}
	return etype, binary.BigEndian.Uint32(page[off+1 : off+5]), nil
}

// autoVacuumMode reports 0 (none), 1 (full) or 2 (incremental) from the
// page-1 header flags. Requires the freelist (header) state to be
// initialized.
func (t *Tx) autoVacuumMode() int {
	if !t.autoVacuum {
		return 0
	}
	if t.incrVacuum {
		return 2
	}
	return 1
}

// finalDbSize returns the number of pages the database would contain after
// vacuuming nFree free pages from a database of nOrig pages (SQLite's
// finalDbSize()).
func (t *Tx) finalDbSize(nOrig, nFree uint32) uint32 {
	usable := uint32(t.pager.UsableSize())
	nEntry := usable / 5
	ptrmapOfOrig := uint32(ptrmapPageno(uint32(t.pager.pageSize), usable, PageNo(nOrig)))
	nPtrmap := (int64(nFree) - int64(nOrig) + int64(ptrmapOfOrig) + int64(nEntry)) / int64(nEntry)
	if nPtrmap < 0 {
		nPtrmap = 0
	}
	nFin := int64(nOrig) - int64(nFree) - nPtrmap
	if nFin < 0 {
		nFin = 0
	}
	for ptrmapPageno(uint32(t.pager.pageSize), usable, PageNo(nFin)) == PageNo(nFin) {
		nFin--
	}
	return uint32(nFin)
}

// incrVacuumStepLocked performs one unit of work towards an auto-vacuum:
// it makes sure the page at iLastPg (which is beyond the target size nFin)
// is either already free or has been relocated into a free page within the
// database body. Returns errVacuumDone when there is no more work.
func (t *Tx) incrVacuumStepLocked(ctx context.Context, nFin, iLastPg uint32, bCommit bool) error {
	if !t.IsPtrmapPage(PageNo(iLastPg)) {
		if t.freelistCount == 0 {
			return errVacuumDone
		}
		etype, iPtrPage, err := t.ptrmapGetLocked(ctx, PageNo(iLastPg))
		if err != nil {
			return err
		}
		// Root pages at the tail are relocated like any other page; the
		// DDL layer rewrites sqlite_schema.rootpage afterwards (SQLite
		// relocates them eagerly in sqlite3BtreeDropTable; the observable
		// end state is the same).
		if etype == PtrmapFreePage {
			// An incremental step removes the free tail page from the
			// freelist; the truncation then drops it (SQLite's
			// BTALLOC_EXACT in incrVacuumStep).
			if !bCommit {
				if err := t.popFreePageExact(ctx, PageNo(iLastPg)); err != nil {
					return err
				}
			}
		} else {
			// Relocate iLastPg into a free page.
			iFreePg, ok, err := t.popFreePage(ctx)
			if err != nil {
				return err
			}
			if !ok {
				return errVacuumDone
			}
			if bCommit {
				// Keep popping until the free page lies within the
				// final database size (SQLite's BTALLOC_ANY loop).
				for uint32(iFreePg) > nFin {
					iFreePg, ok, err = t.popFreePage(ctx)
					if err != nil {
						return err
					}
					if !ok {
						return errVacuumDone
					}
				}
			}
			if uint32(iFreePg) >= iLastPg {
				return errPtrmapCorrupt
			}
			if err := t.relocatePageLocked(ctx, iLastPg, etype, iPtrPage, uint32(iFreePg)); err != nil {
				return err
			}
		}
	}
	if !bCommit {
		// Walk past pointer-map pages (and the pending-byte page, only
		// relevant for files beyond 2^30 pages) like SQLite's loop.
		n := iLastPg - 1
		for t.IsPtrmapPage(PageNo(n)) {
			n--
		}
		t.truncateTo = PageNo(n)
		t.pager.bDoTruncate = true
	}
	return nil
}

// errVacuumDone is the pager-internal DONE sentinel for vacuum steps.
var errVacuumDone = errors.New("pager: vacuum done")

// relocatePageLocked moves the content of iDbPage to iFreePage, updates
// the pointer on the parent page (located via the pointer map), and fixes
// the pointer-map entries for the moved page and its children.
func (t *Tx) relocatePageLocked(ctx context.Context, iDbPage uint32, etype uint8, iPtrPage, iFreePage uint32) error {
	if iDbPage < 3 {
		return errPtrmapCorrupt
	}
	content, err := t.pageLocked(ctx, PageNo(iDbPage))
	if err != nil {
		return err
	}
	dst, err := t.dirtyPageLocked(ctx, PageNo(iFreePage))
	if err != nil {
		return err
	}
	copy(dst, content)
	// Keep t.dirty[PageNo(iDbPage)] intact so ROLLBACK TO an earlier savepoint
	// can restore pre-relocation dirty pages; Commit prunes pgno > totalCount.
	delete(t.freed, PageNo(iFreePage))

	if etype == PtrmapBTree || etype == PtrmapRootPage {
		if err := t.setChildPtrmapsLocked(ctx, PageNo(iFreePage)); err != nil {
			return err
		}
	} else {
		// Overflow page: the first 4 bytes may chain to the next page.
		nextOvfl := binary.BigEndian.Uint32(dst[0:4])
		if nextOvfl != 0 {
			if err := t.ptrmapSetLocked(ctx, PageNo(nextOvfl), PtrmapOverflow2, iFreePage); err != nil {
				return err
			}
		}
	}

	if etype != PtrmapRootPage {
		if err := t.modifyPagePointerLocked(ctx, PageNo(iPtrPage), iDbPage, iFreePage, etype); err != nil {
			return err
		}
		if err := t.ptrmapSetLocked(ctx, PageNo(iFreePage), etype, iPtrPage); err != nil {
			return err
		}
	} else {
		// The moved page is a b-tree root: it has no parent pointer to fix,
		// but its new location must be described as PTRMAP_ROOTPAGE, and
		// the schema's rootpage value must follow the move (the DDL layer
		// rewrites sqlite_schema after commit).
		if err := t.ptrmapSetLocked(ctx, PageNo(iFreePage), PtrmapRootPage, 0); err != nil {
			return err
		}
		if t.movedRoots != nil {
			chained := false
			for orig, cur := range t.movedRoots {
				if cur == iDbPage {
					if orig == iFreePage {
						delete(t.movedRoots, orig)
					} else {
						t.movedRoots[orig] = iFreePage
					}
					chained = true
					break
				}
			}
			if !chained {
				t.movedRoots[iDbPage] = iFreePage
			}
		}
	}
	return nil
}

// setChildPtrmapsLocked rewrites the pointer-map entries of every page
// referenced by the (already moved) b-tree page at pgno: interior cell
// children become PTRMAP_BTREE(parent=pgno), the right-most child too, and
// every cell's first overflow page becomes PTRMAP_OVERFLOW1(parent=pgno).
func (t *Tx) setChildPtrmapsLocked(ctx context.Context, pgno PageNo) error {
	raw, err := t.pageLocked(ctx, pgno)
	if err != nil {
		return err
	}
	var hdrOff uint16
	if pgno == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(raw, uint32(pgno), hdrOff)
	if err != nil {
		return err
	}
	for i := 0; i < int(bt.CellCount); i++ {
		cellBuf, err := bt.CellSlice(i)
		if err != nil {
			return err
		}
		ovfl, _, err := cellOverflowFirstPage(cellBuf, bt.Type, t.pager.pageSize, t.pager.reservedPerPage)
		if err != nil {
			return err
		}
		if ovfl != 0 {
			if err := t.ptrmapSetLocked(ctx, PageNo(ovfl), PtrmapOverflow1, uint32(pgno)); err != nil {
				return err
			}
		}
		if bt.Type == format.InteriorTable || bt.Type == format.InteriorIndex {
			child := binary.BigEndian.Uint32(cellBuf[0:4])
			if err := t.ptrmapSetLocked(ctx, PageNo(child), PtrmapBTree, uint32(pgno)); err != nil {
				return err
			}
		}
	}
	if bt.Type == format.InteriorTable || bt.Type == format.InteriorIndex {
		if err := t.ptrmapSetLocked(ctx, PageNo(bt.RightMost), PtrmapBTree, uint32(pgno)); err != nil {
			return err
		}
	}
	return nil
}

// modifyPagePointerLocked rewrites the single pointer on page pPtrPage
// that references iFrom so it references iTo instead (SQLite's
// modifyPagePointer). eType selects the pointer kind.
func (t *Tx) modifyPagePointerLocked(ctx context.Context, pPtrPage PageNo, iFrom, iTo uint32, etype uint8) error {
	raw, err := t.dirtyPageLocked(ctx, pPtrPage)
	if err != nil {
		return err
	}
	if etype == PtrmapOverflow2 {
		// The pointer is the first 4 bytes of the previous overflow page.
		if binary.BigEndian.Uint32(raw[0:4]) != iFrom {
			return errPtrmapCorrupt
		}
		binary.BigEndian.PutUint32(raw[0:4], iTo)
		return nil
	}
	var hdrOff uint16
	if pPtrPage == 1 {
		hdrOff = format.HeaderSize
	}
	bt, err := format.DecodeBTreePage(raw, uint32(pPtrPage), hdrOff)
	if err != nil {
		return err
	}
	if etype == PtrmapBTree && !bt.Type.IsInterior() {
		return errPtrmapCorrupt
	}
	for i := 0; i < int(bt.CellCount); i++ {
		cellBuf, err := bt.CellSlice(i)
		if err != nil {
			return err
		}
		if etype == PtrmapOverflow1 {
			ovfl, n, err := cellOverflowFirstPage(cellBuf, bt.Type, t.pager.pageSize, t.pager.reservedPerPage)
			if err != nil {
				return err
			}
			if ovfl == iFrom {
				// The overflow pointer is the final 4 bytes of the cell.
				binary.BigEndian.PutUint32(cellBuf[n-4:n], iTo)
				return nil
			}
		} else if etype == PtrmapBTree {
			if len(cellBuf) < 4 {
				return errPtrmapCorrupt
			}
			if binary.BigEndian.Uint32(cellBuf[0:4]) == iFrom {
				binary.BigEndian.PutUint32(cellBuf[0:4], iTo)
				return nil
			}
		}
	}
	if etype == PtrmapBTree {
		if bt.RightMost == iFrom {
			// Right-most child pointer at page header offset 8.
			binary.BigEndian.PutUint32(raw[hdrOff+8:hdrOff+12], iTo)
			return nil
		}
	}
	return errPtrmapCorrupt
}

// autoVacuumCommitLocked runs the full-mode auto-vacuum that SQLite
// performs on commit (autoVacuumCommit): every page beyond the final size
// is either already free or relocated into the database body, the freelist
// header is emptied and the database size recorded. Sets t.truncateTo so
// Commit can record the truncated size in the WAL commit marker.
func (t *Tx) autoVacuumCommitLocked(ctx context.Context) error {
	if !t.autoVacuum || t.incrVacuum {
		return nil
	}
	committed, err := t.pager.PageCount(ctx)
	if err != nil {
		return err
	}
	nOrig := uint32(committed + t.allocated)
	if t.IsPtrmapPage(PageNo(nOrig)) {
		return errPtrmapCorrupt
	}
	nFree := t.freelistCount
	nFin := t.finalDbSize(nOrig, nFree)
	if nFin > nOrig {
		return errPtrmapCorrupt
	}
	rc := error(nil)
	for iFree := nOrig; iFree > nFin && rc == nil; iFree-- {
		rc = t.incrVacuumStepLocked(ctx, nFin, iFree, true)
		if errors.Is(rc, errVacuumDone) {
			break
		}
	}
	if rc != nil && !errors.Is(rc, errVacuumDone) {
		return rc
	}
	if nFree > 0 {
		page1, err := t.dirtyPageLocked(ctx, 1)
		if err != nil {
			return err
		}
		setHeaderFreelist(page1, 0, 0)
		binary.BigEndian.PutUint32(page1[28:32], nFin)
		t.freelistTrunk = 0
		t.freelistCount = 0
		t.truncateTo = PageNo(nFin)
		t.pager.bDoTruncate = true
	}
	return nil
}

// IncrementalVacuumStep performs one step of PRAGMA incremental_vacuum
// (SQLite's sqlite3BtreeIncrVacuum). Returns done=true when there is no
// more work. Requires an open write transaction.
func (t *Tx) IncrementalVacuumStep(ctx context.Context) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false, ErrTxClosed
	}
	if t.mode != TxWrite {
		return false, ErrTxReadOnly
	}
	if err := t.ensureFreelist(ctx); err != nil {
		return false, err
	}
	if !t.autoVacuum || !t.incrVacuum {
		return true, nil
	}
	committed, err := t.pager.PageCount(ctx)
	if err != nil {
		return false, err
	}
	nOrig := uint32(committed + t.allocated)
	if t.truncateTo != 0 {
		// Earlier steps of this transaction already shrank the logical
		// size (the actual truncation happens at commit).
		nOrig = uint32(t.truncateTo)
	}
	nFree := t.freelistCount
	nFin := t.finalDbSize(nOrig, nFree)
	if nOrig < nFin || nFree >= nOrig {
		return false, errPtrmapCorrupt
	}
	if nFree == 0 {
		return true, nil
	}
	if err := t.incrVacuumStepLocked(ctx, nFin, nOrig, false); err != nil {
		if errors.Is(err, errVacuumDone) {
			return true, nil
		}
		return false, err
	}
	// Record the new database size in the page-1 header.
	page1, err := t.dirtyPageLocked(ctx, 1)
	if err != nil {
		return false, err
	}
	binary.BigEndian.PutUint32(page1[28:32], uint32(t.truncateTo))
	return false, nil
}

// cellOverflowFirstPage returns the first overflow page of the cell at the
// head of cellBuf (0 when the cell has no overflow), plus the cell's total
// encoded size. The page type determines the cell layout.
func cellOverflowFirstPage(cellBuf []byte, pageType format.PageType, pageSize, reserved int) (uint32, int, error) {
	switch pageType {
	case format.LeafTable:
		cell, n, err := format.DecodeTableLeafCell(cellBuf, uint32(pageSize), uint32(reserved))
		return cell.OverflowFirstPage, n, err
	case format.LeafIndex:
		cell, n, err := format.DecodeIndexLeafCell(cellBuf, uint32(pageSize), uint32(reserved))
		return cell.OverflowFirstPage, n, err
	case format.InteriorIndex:
		cell, n, err := format.DecodeIndexInteriorCell(cellBuf, uint32(pageSize), uint32(reserved))
		return cell.OverflowFirstPage, n, err
	case format.InteriorTable:
		_, n, err := format.DecodeTableInteriorCell(cellBuf)
		return 0, n, err
	}
	return 0, 0, errPtrmapCorrupt
}

// MovedRoots returns the root-page relocations performed by auto-vacuum in
// this transaction, old page number -> new page number. The caller (DDL
// layer) must rewrite sqlite_schema.rootpage accordingly.
func (t *Tx) MovedRoots() map[uint32]uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[uint32]uint32, len(t.movedRoots))
	for k, v := range t.movedRoots {
		out[k] = v
	}
	return out
}

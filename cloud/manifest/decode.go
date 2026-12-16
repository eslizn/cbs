package manifest

import (
	"encoding/binary"
	"fmt"
)

// Decode parses the on-disk manifest bytes into a Manifest. The returned
// value's BlockID slices reference buf; callers that retain the manifest
// past the lifetime of buf must clone first.
//
// Decode does not enforce the page-size / block-size relationship (since
// page size lives in the database file header, not the manifest); callers
// must perform that sanity check themselves after loading the db header.
//
// Reference:
//
//	bcvutil.c:639  bcvManifestParse
func Decode(buf []byte) (*Manifest, error) {
	if len(buf) < HeaderSize {
		return nil, ErrShortBuffer
	}

	m := &Manifest{
		Version:   binary.BigEndian.Uint32(buf[0:4]),
		BlockSize: binary.BigEndian.Uint32(buf[4:8]),
		// nDb at [8:12] is the count, used below.
		// nDelete at [12:16] is the count.
		NameBytes: binary.BigEndian.Uint32(buf[16:20]),
		MaxDbID:   binary.BigEndian.Uint32(buf[20:24]),
	}
	nDb := binary.BigEndian.Uint32(buf[8:12])
	nDelete := binary.BigEndian.Uint32(buf[12:16])

	if m.Version != Version {
		return nil, fmt.Errorf("%w: got %d, want %d",
			ErrUnsupportedVersion, m.Version, Version)
	}
	if m.BlockSize == 0 {
		return nil, fmt.Errorf("%w: block_size must be > 0", ErrBlockSizePageSize)
	}
	if m.NameBytes < MinNameBytes || m.NameBytes > MaxNameBytes {
		return nil, fmt.Errorf("%w: got %d", ErrInvalidNameBytes, m.NameBytes)
	}

	dbHdrEnd := uint64(HeaderSize) + uint64(DBHeaderSize)*uint64(nDb)
	if dbHdrEnd > uint64(len(buf)) {
		return nil, ErrShortBuffer
	}

	gcEntryLen := uint64(m.NameBytes) + GCEntryTimestampLen
	delEnd := dbHdrEnd + uint64(nDelete)*gcEntryLen
	if delEnd > uint64(len(buf)) {
		return nil, fmt.Errorf("%w: delete-list extends past buffer", ErrShortBuffer)
	}

	// Decode delete list first (fixed-size and after the db headers).
	if nDelete > 0 {
		m.DelBlocks = make([]GCEntry, nDelete)
		for i := uint32(0); i < nDelete; i++ {
			off := dbHdrEnd + uint64(i)*gcEntryLen
			id := make(BlockID, m.NameBytes)
			copy(id, buf[off:off+uint64(m.NameBytes)])
			ts := binary.BigEndian.Uint64(buf[off+uint64(m.NameBytes) : off+gcEntryLen])
			m.DelBlocks[i] = GCEntry{BlockID: id, Time: ts}
		}
	}

	// Decode each db header. Complete DBs (ParentID == 0) are materialized in
	// pass 1; differential DBs (ParentID != 0) are resolved in pass 2 so
	// child entries may appear before their parent in any order.
	type diffSpec struct {
		idx      int
		iOff     uint32
		nBlkOrig uint32
		nEntry   uint32
		resolved bool
	}
	var diffs []diffSpec
	if nDb > 0 {
		m.DBs = make([]DB, nDb)
	}
	for i := uint32(0); i < nDb; i++ {
		hdrOff := uint64(HeaderSize) + uint64(DBHeaderSize)*uint64(i)
		dbHdr := buf[hdrOff : hdrOff+DBHeaderSize]

		dbID := binary.BigEndian.Uint32(dbHdr[0:4])
		parentID := binary.BigEndian.Uint32(dbHdr[4:8])
		version := binary.BigEndian.Uint32(dbHdr[8:12])
		iOff := binary.BigEndian.Uint32(dbHdr[12:16])
		nBlkOrigRaw := binary.BigEndian.Uint32(dbHdr[16:20])
		nEntry := binary.BigEndian.Uint32(dbHdr[20:24])
		zDName := dbHdr[24:152]

		deleted := nBlkOrigRaw&DBDeletedFlag != 0
		nBlkOrig := nBlkOrigRaw & ^DBDeletedFlag

		// dbname is NUL-padded; locate the first NUL.
		nameEnd := 0
		for nameEnd < DBNameSize && zDName[nameEnd] != 0 {
			nameEnd++
		}
		if nameEnd == DBNameSize {
			return nil, ErrDBNameNotTerminated
		}

		db := DB{
			DbID:     dbID,
			ParentID: parentID,
			Version:  version,
			Deleted:  deleted,
			Name:     string(zDName[:nameEnd]),
		}

		if nBlkOrig > 0 {
			if parentID != 0 {
				diffs = append(diffs, diffSpec{
					idx:      int(i),
					iOff:     iOff,
					nBlkOrig: nBlkOrig,
					nEntry:   nEntry,
				})
			} else {
				// Complete: data is nBlkOrig × NameBytes contiguous bytes.
				if uint64(iOff) > uint64(len(buf)) {
					return nil, ErrManifestOffsetOOB
				}
				expectedSize := uint64(nBlkOrig) * uint64(m.NameBytes)
				if uint64(iOff)+expectedSize > uint64(len(buf)) {
					return nil, ErrManifestSizeMismatch
				}
				blocks := make([]BlockID, nBlkOrig)
				for j := uint32(0); j < nBlkOrig; j++ {
					id := make(BlockID, m.NameBytes)
					copy(id, buf[uint64(iOff)+uint64(j)*uint64(m.NameBytes):])
					blocks[j] = id
				}
				db.BlocksOrig = blocks
			}
		}

		m.DBs[i] = db
	}

	if len(diffs) > 0 {
		resolvedByID := make(map[uint32]int, len(m.DBs))
		pendingByID := make(map[uint32]bool, len(diffs))
		for _, d := range diffs {
			pendingByID[m.DBs[d.idx].DbID] = true
		}
		for i := range m.DBs {
			if !pendingByID[m.DBs[i].DbID] {
				resolvedByID[m.DBs[i].DbID] = i
			}
		}
		remaining := len(diffs)
		for remaining > 0 {
			progressed := false
			for di := range diffs {
				spec := &diffs[di]
				if spec.resolved {
					continue
				}
				db := &m.DBs[spec.idx]
				parentIdx, ok := resolvedByID[db.ParentID]
				if !ok {
					continue
				}
				parent := &m.DBs[parentIdx]
				if uint64(spec.iOff) > uint64(len(buf)) {
					return nil, ErrManifestOffsetOOB
				}
				expectedSize := uint64(spec.nEntry) * (4 + uint64(m.NameBytes))
				if uint64(spec.iOff)+expectedSize > uint64(len(buf)) {
					return nil, ErrManifestSizeMismatch
				}
				// Guard against crafted nBlkOrig causing huge allocations: any block
				// beyond len(parent.BlocksOrig) must be supplied by a differential entry.
				if uint64(spec.nBlkOrig) > uint64(len(parent.BlocksOrig))+uint64(spec.nEntry) {
					return nil, ErrManifestSizeMismatch
				}
				blocks := make([]BlockID, spec.nBlkOrig)
				nCopy := uint32(len(parent.BlocksOrig))
				if nCopy > spec.nBlkOrig {
					nCopy = spec.nBlkOrig
				}
				for j := uint32(0); j < nCopy; j++ {
					id := make(BlockID, m.NameBytes)
					copy(id, parent.BlocksOrig[j])
					blocks[j] = id
				}
				for j := uint32(0); j < spec.nEntry; j++ {
					off := uint64(spec.iOff) + uint64(j)*(4+uint64(m.NameBytes))
					blkIdx := binary.BigEndian.Uint32(buf[off : off+4])
					if blkIdx >= spec.nBlkOrig {
						return nil, ErrManifestSizeMismatch
					}
					id := make(BlockID, m.NameBytes)
					copy(id, buf[off+4:off+4+uint64(m.NameBytes)])
					blocks[blkIdx] = id
				}
				for j := nCopy; j < spec.nBlkOrig; j++ {
					if blocks[j] == nil {
						return nil, ErrManifestSizeMismatch
					}
				}
				db.BlocksOrig = blocks
				spec.resolved = true
				resolvedByID[db.DbID] = spec.idx
				remaining--
				progressed = true
			}
			if !progressed {
				for _, spec := range diffs {
					if !spec.resolved {
						db := &m.DBs[spec.idx]
						return nil, fmt.Errorf("%w: db %d parent %d", ErrParentNotFound, db.DbID, db.ParentID)
					}
				}
			}
		}
	}

	if err := m.checkInvariants(); err != nil {
		return nil, err
	}

	return m, nil
}

// checkInvariants enforces cross-record consistency rules.
func (m *Manifest) checkInvariants() error {
	// MaxDbID must be ≥ max(DBs.DbID).
	for i := range m.DBs {
		if m.DBs[i].DbID > m.MaxDbID {
			return fmt.Errorf("%w: max=%d, db=%d",
				ErrInconsistentMaxDbID, m.MaxDbID, m.DBs[i].DbID)
		}
	}
	return nil
}

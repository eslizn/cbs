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

	// Decode each db header. Block-name data regions follow at iOff offsets,
	// possibly out-of-order; we accept any order as long as iOff is in range
	// and the slice fits within the buffer.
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
				// Differential: nEntry overrides at known indexes layered
				// over the parent's BlocksOrig.
				parent := m.FindDBByID(parentID)
				if parent == nil {
					return nil, fmt.Errorf("%w: db %d parent %d", ErrParentNotFound, dbID, parentID)
				}
				if uint64(iOff) > uint64(len(buf)) {
					return nil, ErrManifestOffsetOOB
				}
				expectedSize := uint64(nEntry) * (4 + uint64(m.NameBytes))
				if uint64(iOff)+expectedSize > uint64(len(buf)) {
					return nil, ErrManifestSizeMismatch
				}
				blocks := make([]BlockID, nBlkOrig)
				// Start from a copy of the parent's array (truncated/extended).
				nCopy := uint32(len(parent.BlocksOrig))
				if nCopy > nBlkOrig {
					nCopy = nBlkOrig
				}
				for j := uint32(0); j < nCopy; j++ {
					id := make(BlockID, m.NameBytes)
					copy(id, parent.BlocksOrig[j])
					blocks[j] = id
				}
				// Overlay nEntry differential records.
				for j := uint32(0); j < nEntry; j++ {
					off := uint64(iOff) + uint64(j)*(4+uint64(m.NameBytes))
					blkIdx := binary.BigEndian.Uint32(buf[off : off+4])
					if blkIdx >= nBlkOrig {
						return nil, ErrManifestSizeMismatch
					}
					id := make(BlockID, m.NameBytes)
					copy(id, buf[off+4:off+4+uint64(m.NameBytes)])
					blocks[blkIdx] = id
				}
				db.BlocksOrig = blocks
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

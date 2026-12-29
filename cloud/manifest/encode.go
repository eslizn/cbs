package manifest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
)

// Encode serialises the manifest to its on-disk byte form.
//
// Layout:
//
//	[0..24)            fixed header (6×u32)
//	[24..24+152*nDb)   db headers (nDb × 152 bytes)
//	[next..)           delete-list (nDelete × (NameBytes + 8))
//	[next..)           per-db block-name data regions
//
// Reference:
//
//	bcvutil.c:797 bcvManifestCompose
func (m *Manifest) Encode() ([]byte, error) {
	ver := m.Version
	if ver == 0 {
		ver = Version
	}
	if ver != Version {
		return nil, fmt.Errorf("%w: cannot encode version %d", ErrUnsupportedVersion, ver)
	}
	if m.BlockSize == 0 {
		return nil, fmt.Errorf("%w: block_size must be > 0", ErrBlockSizePageSize)
	}
	if m.NameBytes < MinNameBytes || m.NameBytes > MaxNameBytes {
		return nil, fmt.Errorf("%w: got %d", ErrInvalidNameBytes, m.NameBytes)
	}
	for i := range m.DBs {
		if m.DBs[i].DbID > m.MaxDbID {
			return nil, fmt.Errorf("%w: max=%d, db=%d",
				ErrInconsistentMaxDbID, m.MaxDbID, m.DBs[i].DbID)
		}
		if len(m.DBs[i].Name) >= DBNameSize {
			return nil, fmt.Errorf("manifest: db %d name too long (%d bytes)",
				m.DBs[i].DbID, len(m.DBs[i].Name))
		}
		if strings.IndexByte(m.DBs[i].Name, 0) >= 0 {
			return nil, fmt.Errorf("manifest: db %d name contains embedded NUL",
				m.DBs[i].DbID)
		}
	}

	var buf bytes.Buffer

	// 1. Fixed header.
	hdr := make([]byte, HeaderSize)
	binary.BigEndian.PutUint32(hdr[0:4], ver)
	binary.BigEndian.PutUint32(hdr[4:8], m.BlockSize)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(m.DBs)))
	binary.BigEndian.PutUint32(hdr[12:16], uint32(len(m.DelBlocks)))
	binary.BigEndian.PutUint32(hdr[16:20], m.NameBytes)
	binary.BigEndian.PutUint32(hdr[20:24], m.MaxDbID)
	buf.Write(hdr)

	// 2. db header table; we'll fill it in-place after we know the data
	//    region offsets. Reserve the bytes here.
	dbHdrTable := make([]byte, DBHeaderSize*len(m.DBs))
	buf.Write(dbHdrTable)

	// 3. delete list (fixed size, position is determined: right after dbHdr).
	gcEntryLen := int(m.NameBytes) + GCEntryTimestampLen
	delBytes := make([]byte, len(m.DelBlocks)*gcEntryLen)
	for i, e := range m.DelBlocks {
		if len(e.BlockID) != int(m.NameBytes) {
			return nil, fmt.Errorf("%w: gc entry %d", ErrInvalidBlockID, i)
		}
		off := i * gcEntryLen
		copy(delBytes[off:off+int(m.NameBytes)], e.BlockID)
		binary.BigEndian.PutUint64(
			delBytes[off+int(m.NameBytes):off+gcEntryLen], e.Time)
	}
	buf.Write(delBytes)

	// 4. per-db data regions and on-disk db header records.
	dbHdrSliceStart := HeaderSize
	for i := range m.DBs {
		db := &m.DBs[i]
		dataOffset := uint32(buf.Len())

		nBlkOrig := uint32(len(db.BlocksOrig))
		var nEntry uint32

		if db.ParentID != 0 {
			// Differential: emit only entries that differ from parent.
			parent := m.FindDBByID(db.ParentID)
			if parent == nil {
				return nil, fmt.Errorf("%w: db %d parent %d",
					ErrParentNotFound, db.DbID, db.ParentID)
			}
			for j := uint32(0); j < nBlkOrig; j++ {
				if int(j) < len(parent.BlocksOrig) &&
					bytes.Equal(db.BlocksOrig[j], parent.BlocksOrig[j]) {
					continue
				}
				if len(db.BlocksOrig[j]) != int(m.NameBytes) {
					return nil, fmt.Errorf("%w: db %d block %d",
						ErrInvalidBlockID, db.DbID, j)
				}
				entry := make([]byte, 4+m.NameBytes)
				binary.BigEndian.PutUint32(entry[0:4], j)
				copy(entry[4:], db.BlocksOrig[j])
				buf.Write(entry)
				nEntry++
			}
		} else {
			// Complete: contiguous nBlkOrig × NameBytes bytes.
			for j := uint32(0); j < nBlkOrig; j++ {
				if len(db.BlocksOrig[j]) != int(m.NameBytes) {
					return nil, fmt.Errorf("%w: db %d block %d",
						ErrInvalidBlockID, db.DbID, j)
				}
				buf.Write(db.BlocksOrig[j])
			}
		}

		// Now patch the db header in dbHdrTable.
		hdrOff := dbHdrSliceStart + i*DBHeaderSize
		dbHdr := buf.Bytes()[hdrOff : hdrOff+DBHeaderSize]
		binary.BigEndian.PutUint32(dbHdr[0:4], db.DbID)
		binary.BigEndian.PutUint32(dbHdr[4:8], db.ParentID)
		binary.BigEndian.PutUint32(dbHdr[8:12], db.Version)
		binary.BigEndian.PutUint32(dbHdr[12:16], dataOffset)
		nBlkOrigRaw := nBlkOrig
		if db.Deleted {
			nBlkOrigRaw |= DBDeletedFlag
		}
		binary.BigEndian.PutUint32(dbHdr[16:20], nBlkOrigRaw)
		binary.BigEndian.PutUint32(dbHdr[20:24], nEntry)
		// dbname: NUL-pad to DBNameSize
		nameBytes := []byte(db.Name)
		copy(dbHdr[24:24+DBNameSize], nameBytes)
		// Zero out the rest (in case we patched over previous junk).
		for k := 24 + len(nameBytes); k < 24+DBNameSize; k++ {
			dbHdr[k] = 0
		}
	}

	return buf.Bytes(), nil
}

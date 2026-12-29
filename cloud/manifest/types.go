package manifest

// GCEntry is one row in the manifest's delete-block array. Time is the
// upstream millisecond timestamp from sqlite_timestamp() at the moment the
// block was scheduled for deletion. A Time of 0 marks a "stray block"
// detected by cleanup that may be deleted immediately (no grace period).
//
// Reference: bcvutil.c:1572.
type GCEntry struct {
	BlockID BlockID
	Time    uint64
}

// DB is one parsed db record.
//
// When ParentID != 0 the on-disk block array is *differential*: only the
// (iBlk, newID) entries that differ from the parent are stored; parsing
// reconstructs the full BlocksOrig view by overlaying parent's array.
//
// The on-disk Deleted flag (high bit of nBlkOrig) is decoded into the
// Deleted bool here; encoders must reflect Deleted into that bit again.
type DB struct {
	DbID       uint32
	ParentID   uint32 // 0 = no parent
	Version    uint32
	Deleted    bool
	Name       string    // up to 127 UTF-8 bytes + NUL
	BlocksOrig []BlockID // absolute view (parent overlay applied)
}

// Manifest is the complete manifest.bcv view.
type Manifest struct {
	Version   uint32
	BlockSize uint32
	NameBytes uint32
	MaxDbID   uint32

	DBs       []DB
	DelBlocks []GCEntry

	// ETag is filled in by the backend after a successful load; it is not
	// part of the on-disk encoding. Carried here so callers can pass the
	// manifest + ETag pair around as one value.
	ETag string
}

// FindDBByName returns the DB with the given display name, or nil if absent.
// Includes deleted dbs (callers may filter).
func (m *Manifest) FindDBByName(name string) *DB {
	for i := range m.DBs {
		if m.DBs[i].Name == name {
			return &m.DBs[i]
		}
	}
	return nil
}

// FindActiveDBByName returns the non-deleted DB with the given display name,
// or nil if absent.
func (m *Manifest) FindActiveDBByName(name string) *DB {
	for i := range m.DBs {
		if !m.DBs[i].Deleted && m.DBs[i].Name == name {
			return &m.DBs[i]
		}
	}
	return nil
}

// FindDBByID returns the DB with the given DbID, or nil if absent.
func (m *Manifest) FindDBByID(id uint32) *DB {
	for i := range m.DBs {
		if m.DBs[i].DbID == id {
			return &m.DBs[i]
		}
	}
	return nil
}

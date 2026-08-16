package format

import (
	"encoding/binary"
	"errors"
)

// SQLite database file header constants.
//
// References:
//   - https://www.sqlite.org/fileformat2.html#magic_header_string
const (
	HeaderSize  = 100
	MinPageSize = 512
	MaxPageSize = 65536

	// DefaultPageSize is the SQLite default page size (4 KiB). Both
	// driver-level DB initialisation and the VFS layer rely on this value
	// when bootstrapping an empty database or deriving block offsets.
	DefaultPageSize = 4096
)

// HeaderMagic is the 16-byte magic string at offset 0 of every SQLite db file.
var HeaderMagic = [16]byte{
	'S', 'Q', 'L', 'i', 't', 'e', ' ', 'f', 'o', 'r', 'm', 'a', 't', ' ', '3', 0,
}

// TextEncoding identifies the text encoding used by the database.
type TextEncoding uint32

const (
	UTF8    TextEncoding = 1
	UTF16LE TextEncoding = 2
	UTF16BE TextEncoding = 3
)

// FileFormatVersion is the file format read/write version field.
type FileFormatVersion uint8

const (
	FileFormatLegacy FileFormatVersion = 1 // rollback journal
	FileFormatWAL    FileFormatVersion = 2 // write-ahead log
)

// DBHeader is the parsed 100-byte database file header.
//
// Field order and naming follow the SQLite spec (fileformat2 §1.3). The
// PageSize field is the resolved physical page size (with the special
// encoding 1 -> 65536 already expanded).
type DBHeader struct {
	PageSize          uint32 // 512..65536, power of two
	WriteVersion      FileFormatVersion
	ReadVersion       FileFormatVersion
	ReservedPerPage   uint8
	FileChangeCounter uint32
	DBSizePages       uint32 // 0 means "use file size"
	FreelistTrunk     uint32 // page number, 0 = no freelist
	FreelistPages     uint32
	SchemaCookie      uint32
	SchemaFormat      uint32 // 1..4
	DefaultCacheSize  uint32
	LargestRootBTree  uint32 // autovacuum
	TextEncoding      TextEncoding
	UserVersion       uint32
	IncrementalVacuum uint32 // 0 or 1
	ApplicationID     uint32
	VersionValidFor   uint32
	SQLiteVersion     uint32
}

// DecodeDBHeader parses a 100-byte database header. The returned value's
// PageSize is the resolved physical size; the on-disk encoding 1 (= 65536)
// has already been expanded.
//
// Validation enforces the eight invariants
// §3.1; failures return one of the format errors with %w wrapping.
func DecodeDBHeader(buf []byte) (*DBHeader, error) {
	if len(buf) < HeaderSize {
		return nil, ErrShortBuffer
	}

	// Magic.
	if !bytesEqual(buf[0:16], HeaderMagic[:]) {
		return nil, ErrNotASQLiteDB
	}

	h := &DBHeader{}

	// Page size: stored as u16 BE; value 1 means 65536.
	pageSizeRaw := binary.BigEndian.Uint16(buf[16:18])
	switch {
	case pageSizeRaw == 1:
		h.PageSize = 65536
	case pageSizeRaw < MinPageSize:
		return nil, errors.Join(ErrInvalidPageSize, errInvalidValue("page_size", uint64(pageSizeRaw)))
	case !isPowerOfTwo(uint32(pageSizeRaw)):
		return nil, errors.Join(ErrInvalidPageSize, errInvalidValue("page_size", uint64(pageSizeRaw)))
	default:
		h.PageSize = uint32(pageSizeRaw)
	}
	if h.PageSize > MaxPageSize {
		return nil, errors.Join(ErrInvalidPageSize, errInvalidValue("page_size", uint64(h.PageSize)))
	}

	h.WriteVersion = FileFormatVersion(buf[18])
	h.ReadVersion = FileFormatVersion(buf[19])
	h.ReservedPerPage = buf[20]

	if h.ReadVersion < FileFormatLegacy || h.ReadVersion > FileFormatWAL {
		return nil, errors.Join(ErrUnsupportedReadVersion,
			errInvalidValue("read_version", uint64(h.ReadVersion)))
	}

	if buf[21] != 64 || buf[22] != 32 || buf[23] != 32 {
		return nil, ErrUnsupportedPayloadFraction
	}

	h.FileChangeCounter = binary.BigEndian.Uint32(buf[24:28])
	h.DBSizePages = binary.BigEndian.Uint32(buf[28:32])
	h.FreelistTrunk = binary.BigEndian.Uint32(buf[32:36])
	h.FreelistPages = binary.BigEndian.Uint32(buf[36:40])
	h.SchemaCookie = binary.BigEndian.Uint32(buf[40:44])
	h.SchemaFormat = binary.BigEndian.Uint32(buf[44:48])
	h.DefaultCacheSize = binary.BigEndian.Uint32(buf[48:52])
	h.LargestRootBTree = binary.BigEndian.Uint32(buf[52:56])
	h.TextEncoding = TextEncoding(binary.BigEndian.Uint32(buf[56:60]))
	h.UserVersion = binary.BigEndian.Uint32(buf[60:64])
	h.IncrementalVacuum = binary.BigEndian.Uint32(buf[64:68])
	h.ApplicationID = binary.BigEndian.Uint32(buf[68:72])
	// 20 reserved bytes [72:92] should be zero; we don't enforce.
	h.VersionValidFor = binary.BigEndian.Uint32(buf[92:96])
	h.SQLiteVersion = binary.BigEndian.Uint32(buf[96:100])

	if h.SchemaFormat > 4 {
		return nil, errors.Join(ErrUnsupportedSchemaFormat,
			errInvalidValue("schema_format", uint64(h.SchemaFormat)))
	}
	// SchemaFormat == 0 is permitted: a freshly created or VACUUMed empty db
	// has no schema yet. Callers that need an active value should treat 0 as
	// "use the latest" (i.e. 4).

	switch h.TextEncoding {
	case 0, UTF8, UTF16LE, UTF16BE:
		// 0 is permitted: a freshly created/VACUUMed empty db has no
		// declared encoding yet; readers should treat it as UTF-8.
	default:
		return nil, errors.Join(ErrInvalidTextEncoding,
			errInvalidValue("text_encoding", uint64(h.TextEncoding)))
	}

	return h, nil
}

// Encode writes the header to buf, which must be at least HeaderSize bytes.
// The 20 reserved bytes are zero-filled.
func (h *DBHeader) Encode(buf []byte) error {
	if len(buf) < HeaderSize {
		return ErrShortBuffer
	}
	copy(buf[0:16], HeaderMagic[:])

	pageSizeRaw := uint16(h.PageSize)
	if h.PageSize == 65536 {
		pageSizeRaw = 1
	}
	binary.BigEndian.PutUint16(buf[16:18], pageSizeRaw)

	buf[18] = byte(h.WriteVersion)
	buf[19] = byte(h.ReadVersion)
	buf[20] = h.ReservedPerPage
	buf[21] = 64
	buf[22] = 32
	buf[23] = 32

	binary.BigEndian.PutUint32(buf[24:28], h.FileChangeCounter)
	binary.BigEndian.PutUint32(buf[28:32], h.DBSizePages)
	binary.BigEndian.PutUint32(buf[32:36], h.FreelistTrunk)
	binary.BigEndian.PutUint32(buf[36:40], h.FreelistPages)
	binary.BigEndian.PutUint32(buf[40:44], h.SchemaCookie)
	binary.BigEndian.PutUint32(buf[44:48], h.SchemaFormat)
	binary.BigEndian.PutUint32(buf[48:52], h.DefaultCacheSize)
	binary.BigEndian.PutUint32(buf[52:56], h.LargestRootBTree)
	binary.BigEndian.PutUint32(buf[56:60], uint32(h.TextEncoding))
	binary.BigEndian.PutUint32(buf[60:64], h.UserVersion)
	binary.BigEndian.PutUint32(buf[64:68], h.IncrementalVacuum)
	binary.BigEndian.PutUint32(buf[68:72], h.ApplicationID)
	for i := 72; i < 92; i++ {
		buf[i] = 0
	}
	binary.BigEndian.PutUint32(buf[92:96], h.VersionValidFor)
	binary.BigEndian.PutUint32(buf[96:100], h.SQLiteVersion)
	return nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isPowerOfTwo(x uint32) bool {
	return x != 0 && x&(x-1) == 0
}

// invalidValueError carries a labelled value alongside one of the sentinel
// errors. Used via errors.Join so callers can errors.Is on the sentinel.
type invalidValueError struct {
	field string
	value uint64
}

func (e *invalidValueError) Error() string {
	return e.field + ": invalid value"
}

// Field returns the field name for diagnostics.
func (e *invalidValueError) Field() string { return e.field }

// Value returns the offending raw value.
func (e *invalidValueError) Value() uint64 { return e.value }

func errInvalidValue(field string, value uint64) error {
	return &invalidValueError{field: field, value: value}
}

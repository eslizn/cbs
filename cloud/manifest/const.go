package manifest

// On-disk constants. Values are the *real* sizes used by the upstream
// implementation in bcvutil.c -- NOT the (incorrect) public macros in
// bcv_int.h.
const (
	// Version is the only manifest format we read or write. Other values
	// reach the user as ErrUnsupportedVersion.
	Version = 4

	// HeaderSize is the manifest fixed header in bytes.
	// Layout: 6 × u32 = 24 (NOT the 20 advertised by BCV_MANIFEST_HEADER_BYTES).
	HeaderSize = 24

	// DBHeaderSize is one db-record in bytes.
	// Layout: 6 × u32 + 128 (name) = 152
	// (NOT the 156 advertised by BCV_MANIFEST_DBHEADER_BYTES).
	DBHeaderSize = 152

	// DBNameSize is the fixed-length UTF-8 display name (NUL-padded).
	DBNameSize = 128

	// Block ID size bounds. MinNameBytes allows reading/writing legacy 12-byte
	// containers; StandardMinNameBytes matches official CloudSQLite for newly
	// created containers.
	MinNameBytes         = 12
	StandardMinNameBytes = 16
	MaxNameBytes         = 32
	MinMD5NameBytes      = 24

	// DefaultNameBytes is the per-project default. We choose 24
	// rather than upstream's 16, to enable MD5-based content dedup and to
	// avoid stray-block accumulation after crashes.
	DefaultNameBytes = 24

	// DefaultBlockSize is 4 MiB.
	DefaultBlockSize = 4 * 1024 * 1024

	// DBDeletedFlag is set in the high bit of the on-disk nBlkOrig field
	// to mark a database as deleted. The low 31 bits remain the actual
	// block count.
	DBDeletedFlag uint32 = 0x80000000

	// GCEntryTimestampLen is the timestamp portion of one delete-list entry.
	GCEntryTimestampLen = 8
)

// ContainerFile names.
const (
	ManifestFile = "manifest.bcv"
	KVFile       = "bcv_kv.bcv"
)

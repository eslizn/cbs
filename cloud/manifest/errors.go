package manifest

import "errors"

var (
	ErrUnsupportedVersion    = errors.New("manifest: unsupported version")
	ErrInvalidNameBytes      = errors.New("manifest: invalid name_bytes (must be 12..32)")
	ErrBlockSizePageSize     = errors.New("manifest: block_size not a multiple of page_size")
	ErrInconsistentMaxDbID   = errors.New("manifest: max_db_id < max(db.id)")
	ErrManifestOffsetOOB     = errors.New("manifest: db iOff out of file bounds")
	ErrManifestSizeMismatch  = errors.New("manifest: db block-array size mismatch")
	ErrInconsistentNameBytes = errors.New("manifest: db references inconsistent name_bytes")
	ErrDBNameNotTerminated   = errors.New("manifest: db name lacks NUL terminator within 128 bytes")
	ErrShortBuffer           = errors.New("manifest: buffer too short")
	ErrInvalidBlockID        = errors.New("manifest: invalid block id")
	ErrParentNotFound        = errors.New("manifest: parented db references missing parent id")
)

package format

import "errors"

var (
	ErrNotASQLiteDB               = errors.New("format: not a SQLite database")
	ErrInvalidPageSize            = errors.New("format: invalid page size")
	ErrUnsupportedPayloadFraction = errors.New("format: unsupported payload fraction")
	ErrInvalidTextEncoding        = errors.New("format: invalid text encoding")
	ErrUnsupportedReadVersion     = errors.New("format: unsupported file format read version")
	ErrUnsupportedSchemaFormat    = errors.New("format: unsupported schema format")
	ErrUnknownPageType            = errors.New("format: unknown page type")
	ErrShortVarint                = errors.New("format: short varint")
	ErrInvalidSerialType          = errors.New("format: invalid serial type")
	ErrCellOverflow               = errors.New("format: cell overflow chain truncated")
	ErrPageFull                   = errors.New("format: page has insufficient free space")
	ErrCorruptCellPointer         = errors.New("format: cell pointer out of bounds")
	ErrShortBuffer                = errors.New("format: buffer too short")
)

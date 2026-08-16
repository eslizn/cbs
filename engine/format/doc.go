// Package format implements byte-level encoding and decoding of the SQLite
// database file format (https://www.sqlite.org/fileformat2.html).
//
// The package is purely stateless: input is a byte slice, output is a typed
// Go struct (and vice versa). It performs no I/O and holds no connections.
//
// Decoded values reference the original buffer where possible (zero-copy
// slices for BLOB / TEXT and Cell payloads); callers must not retain those
// slices past the lifetime of the buffer.
//
// All multi-byte integers in the SQLite file format are big-endian. SQLite
// varints are big-endian variable-length integers (NOT Protobuf-compatible);
// see varint.go.
package format

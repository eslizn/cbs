// Package manifest implements byte-level encode/decode of CBS container
// metadata: manifest.bcv, block IDs, and the on-disk filename mapping.
//
// The on-disk format is based on the Cloud Backed SQLite (CBS) block
// container protocol (bcvutil.c from sqlite.org/cloudsqlite).
//
// All multi-byte integers are big-endian.
package manifest

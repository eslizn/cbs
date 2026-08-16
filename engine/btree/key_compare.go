package btree

import (
	"strings"

	"github.com/eslizn/cbs/engine/format"
	valuecmp "github.com/eslizn/cbs/engine/value"
)

// KeySpec describes the sort order for one leading index-key column.
// Columns beyond len(KeySpecs) (rowid / WITHOUT ROWID PK suffix / payload)
// always compare BINARY ascending, matching SQLite.
type KeySpec struct {
	Desc      bool
	Collation string // empty or "BINARY" → BINARY
}

// CompareRecords compares two full index records with optional per-column
// DESC and collation. A nil/short specs slice means BINARY ASC for those
// columns.
func CompareRecords(a, b format.Record, specs []KeySpec) int {
	n := len(a.Values)
	if len(b.Values) < n {
		n = len(b.Values)
	}
	for i := 0; i < n; i++ {
		if c := compareIndexValue(a.Values[i], b.Values[i], keySpecAt(specs, i)); c != 0 {
			return c
		}
	}
	if len(a.Values) < len(b.Values) {
		return -1
	}
	if len(a.Values) > len(b.Values) {
		return 1
	}
	return 0
}

// CompareRecordPrefix compares rec's first len(keyValues) columns with
// keyValues under the same KeySpec rules as CompareRecords.
func CompareRecordPrefix(rec format.Record, keyValues []format.Value, specs []KeySpec) int {
	for i, k := range keyValues {
		if i >= len(rec.Values) {
			return -1
		}
		if c := compareIndexValue(rec.Values[i], k, keySpecAt(specs, i)); c != 0 {
			return c
		}
	}
	return 0
}

func keySpecAt(specs []KeySpec, i int) KeySpec {
	if i < len(specs) {
		return specs[i]
	}
	return KeySpec{}
}

func compareIndexValue(a, b format.Value, spec KeySpec) int {
	coll := valuecmp.Binary
	if spec.Collation != "" {
		coll = valuecmp.Collation(strings.ToUpper(spec.Collation))
	}
	c := valuecmp.CompareCollated(a, b, coll)
	if spec.Desc {
		return -c
	}
	return c
}

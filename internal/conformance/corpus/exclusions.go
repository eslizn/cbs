package corpus

// Exclusion documents a corpus record that is out of scope for the CBS
// compatibility profile (see docs/compatibility/requirements.md
// section 2). Excluded cases are not skipped: they are classified, and the
// runner verifies the classification by asserting the CBS behavior matches
// the declared reason (unsupported error, missing module, CLI-only syntax).
type Exclusion struct {
	File   string // testdata-relative file name
	Line   int    // 1-based record line; 0 matches any line in File
	SQL    string // optional substring that must appear in the record SQL
	Reason string // requirements section that puts the feature out of scope
	// Assert pins the CBS behavior the exclusion promises. Syntax:
	//   "error <substring>" - CBS must fail with a message containing the
	//       substring (the reference fails the same way);
	//   "rows <rows>" - CBS must succeed and return exactly these rows
	//       (values tab-joined, rows newline-joined, canonical rendering
	//       as in the differential runner). Empty means "no assertion".
	Assert string
}

// Exclusions lists every corpus case classified out of scope. The list is
// intentionally small: supported manifest entries must never be excluded.
var Exclusions = []Exclusion{
	{File: "evidence/slt_lang_droptrigger.test", SQL: "DROP TRIGGER t1r1",
		Reason: "cascade of the excluded empty-trigger-body CREATE: the trigger never exists, so the drop fails exactly like the pinned reference",
		Assert: "error no such trigger"},
	{File: "evidence/slt_lang_droptrigger.test", SQL: "BEGIN END",
		Reason: "upstream file declares statement ok for an empty trigger body, but pinned SQLite 3.53.4 rejects it (near END: syntax error); CBS matches the reference",
		Assert: "error before END"},
	{File: "evidence/slt_lang_aggfunc.test", Line: 482, SQL: "SELECT sum(DISTINCT x) FROM t1",
		Reason: "the reference integer-overflow is plan-order dependent: with index t1i1 present SQLite accumulates DISTINCT values in sorted order and overflows; CBS aggregates in insertion order and returns the exact integer sum. The upstream expectation is an empty TBD placeholder, so the artifact is outside the differential contract",
		Assert: "rows -9223372036854775802"},
}

// Classify reports the reason when a record is an out-of-scope exclusion.
func Classify(file string, line int, sql string) (reason, assertion string) {
	for _, e := range Exclusions {
		if e.File != file {
			continue
		}
		if e.Line != 0 && e.Line != line {
			continue
		}
		if e.SQL != "" && !contains(sql, e.SQL) {
			continue
		}
		return e.Reason, e.Assert
	}
	return "", ""
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(sub) <= len(s) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

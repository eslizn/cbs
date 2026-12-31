package exec

import "testing"

// Regression: lexAlterSQL must keep the full source extent of string and
// blob literals (their token Value is unquoted/unescaped, so naive
// Pos+len(Value) extents cut the literal short and corrupt the schema SQL).
func TestStripColumnDefinition_QuotedDefaults(t *testing.T) {
	cases := []struct {
		sql  string
		col  string
		want string
	}{
		{
			sql:  "CREATE TABLE t(a TEXT, z TEXT DEFAULT 'zz')",
			col:  "z",
			want: "CREATE TABLE t(a TEXT)",
		},
		{
			sql:  "CREATE TABLE t(a TEXT, z TEXT DEFAULT 'it''s', b INT)",
			col:  "z",
			want: "CREATE TABLE t(a TEXT, b INT)",
		},
		{
			sql:  "CREATE TABLE t(a TEXT, z BLOB DEFAULT X'0102', b INT)",
			col:  "z",
			want: "CREATE TABLE t(a TEXT, b INT)",
		},
		{
			sql:  "CREATE TABLE t(z TEXT DEFAULT 'zz')",
			col:  "z",
			want: "CREATE TABLE t()",
		},
		{
			sql:  "CREATE TABLE t(a INT, b INT, z TEXT DEFAULT 'x,y', c INT)",
			col:  "z",
			want: "CREATE TABLE t(a INT, b INT, c INT)",
		},
	}
	for _, tc := range cases {
		got := stripColumnDefinition(tc.sql, tc.col)
		if got != tc.want {
			t.Errorf("stripColumnDefinition(%q, %q) = %q, want %q", tc.sql, tc.col, got, tc.want)
		}
	}
}

func TestLexAlterSQL_LiteralExtents(t *testing.T) {
	sql := "CREATE TABLE t(a TEXT, z TEXT DEFAULT 'ab''cd', b BLOB DEFAULT X'00FF')"
	toks := lexAlterSQL(sql)
	var zTok, bTok *alterToken
	for i := range toks {
		if toks[i].value == "z" || toks[i].value == "b" {
			continue
		}
		if toks[i].raw == "'ab''cd'" {
			zTok = &toks[i]
		}
		if toks[i].raw == "X'00FF'" {
			bTok = &toks[i]
		}
	}
	if zTok == nil || zTok.end != zTok.start+len("'ab''cd'") {
		t.Fatalf("string literal extent wrong: %+v", zTok)
	}
	if bTok == nil || bTok.end != bTok.start+len("X'00FF'") {
		t.Fatalf("blob literal extent wrong: %+v", bTok)
	}
}

func TestNotNullRewriteEdges(t *testing.T) {
	if got, changed := stripColumnNotNullFromSQL("CREATE TABLE t(a INT)", "missing"); changed || got != "CREATE TABLE t(a INT)" {
		t.Fatalf("missing col = (%q, %v)", got, changed)
	}
	src := "CREATE TABLE t(a INT DEFAULT (1+2) CONSTRAINT nn_a NOT NULL ON CONFLICT IGNORE, b INT)"
	got, changed := stripColumnNotNullFromSQL(src, "a")
	if !changed || got != "CREATE TABLE t(a INT DEFAULT (1+2), b INT)" {
		t.Fatalf("strip named CONSTRAINT NOT NULL = (%q, %v)", got, changed)
	}
	if same := setColumnNotNullInSQL("CREATE TABLE t(a INT)", "missing", "ABORT"); same != "CREATE TABLE t(a INT)" {
		t.Fatalf("setColumnNotNullInSQL missing = %q", same)
	}
}

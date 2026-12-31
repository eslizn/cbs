package exec

import (
	"fmt"
	"strings"

	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/sql/lexer"
	sqlparser "github.com/eslizn/cbs/sql/parser"
)

// This file implements token-based SQL text rewriting for ALTER TABLE.
//
// sqlite_schema stores CREATE TABLE / CREATE INDEX / CREATE VIEW / CREATE
// TRIGGER statements as text, and ALTER TABLE must rewrite that text so the
// schema round-trips through a reload. SQLite re-renders statements from its
// parse tree; CBS approximates that by rewriting identifier tokens in the
// original text, which preserves comments/whitespace and is byte-identical
// for the common cases.
//
// Known limitations (exotic cases only): an unqualified column reference
// inside a view/trigger is assumed to resolve to the renamed table when the
// name matches, and alias-qualified references to a renamed table are not
// rewritten.

// alterToken is a lexed token with its raw source extent.
type alterToken struct {
	kind  lexer.Kind
	value string // unquoted value (original case)
	raw   string // exact source text
	start int    // byte offset of raw in the source
	end   int    // byte offset one past raw
}

// lexAlterSQL lexes sql and records each token's raw extent. Quoted
// identifiers are detected from the source so their full quoted text is kept.
func lexAlterSQL(sql string) []alterToken {
	lex := lexer.New(sql)
	var out []alterToken
	for {
		tok := lex.Next()
		if tok.Kind == lexer.TokEOF {
			return out
		}
		if tok.Kind == lexer.TokIdent && tok.Pos < len(sql) {
			switch sql[tok.Pos] {
			case '"', '`', '[':
				end := quotedIdentEnd(sql, tok.Pos)
				out = append(out, alterToken{kind: tok.Kind, value: tok.Value, raw: sql[tok.Pos:end], start: tok.Pos, end: end})
				continue
			}
		}
		// String and blob literal tokens carry the unquoted/unescaped value,
		// so their raw extent must be computed from the source (a doubled
		// quote is an escape, not a terminator).
		if tok.Kind == lexer.TokString || tok.Kind == lexer.TokBlob {
			end := quotedLiteralEnd(sql, tok.Pos)
			out = append(out, alterToken{kind: tok.Kind, value: tok.Value, raw: sql[tok.Pos:end], start: tok.Pos, end: end})
			continue
		}
		out = append(out, alterToken{kind: tok.Kind, value: tok.Value, raw: tok.Value, start: tok.Pos, end: tok.Pos + len(tok.Value)})
	}
}

// quotedLiteralEnd returns the offset one past the closing quote of a
// string ('...') or blob (X'...') literal starting at start. Doubled
// quotes (”) are escapes and do not terminate the literal.
func quotedLiteralEnd(sql string, start int) int {
	i := start
	if i < len(sql) && (sql[i] == 'x' || sql[i] == 'X') && i+1 < len(sql) && sql[i+1] == '\'' {
		i++ // blob literal: skip the X prefix; the quote loop below closes it
	}
	if i >= len(sql) || sql[i] != '\'' {
		return start + 1
	}
	i++
	for i < len(sql) {
		if sql[i] == '\'' {
			if i+1 < len(sql) && sql[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(sql)
}

// quotedIdentEnd returns the offset one past the closing quote of a quoted
// identifier starting at start (which must be a quote character).
func quotedIdentEnd(sql string, start int) int {
	open := sql[start]
	closeCh := open
	if open == '[' {
		closeCh = ']'
	}
	i := start + 1
	for i < len(sql) {
		if sql[i] == closeCh {
			if (open == '"' || open == '`') && i+1 < len(sql) && sql[i+1] == open {
				i += 2 // doubled quote escape
				continue
			}
			return i + 1
		}
		i++
	}
	return len(sql)
}

// isNameToken reports whether the token can carry an identifier (column or
// table name). Keywords are included because SQLite accepts keyword names in
// many positions and the lexer emits unquoted keywords as TokKeyword.
func isNameToken(tok alterToken) bool {
	return tok.kind == lexer.TokIdent || tok.kind == lexer.TokKeyword
}

// nameEquals reports whether the token's value equals name, case-insensitively.
func nameEquals(tok alterToken, name string) bool {
	return isNameToken(tok) && strings.EqualFold(tok.value, name)
}

// quoteName returns name double-quoted, escaping embedded double quotes the
// way SQLite does.
func quoteName(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// applyRewrites splices replacements into sql. Replacements are applied from
// the end of the source so earlier offsets stay valid.
func applyRewrites(sql string, rewrites []rewrite) string {
	if len(rewrites) == 0 {
		return sql
	}
	var b strings.Builder
	b.Grow(len(sql) + 16*len(rewrites))
	last := 0
	for _, r := range rewrites {
		if r.start < last {
			continue // overlapping; keep the earliest
		}
		b.WriteString(sql[last:r.start])
		b.WriteString(r.text)
		last = r.end
	}
	b.WriteString(sql[last:])
	return b.String()
}

type rewrite struct {
	start, end int
	text       string
}

func isKeywordToken(tok alterToken, kw string) bool {
	return tok.kind == lexer.TokKeyword && strings.EqualFold(tok.value, kw)
}

// skipObjectNameAfter reports whether the name token at index i is the object
// name that follows one of the given keywords in a CREATE statement (e.g. the
// table name after CREATE TABLE, the view name after CREATE VIEW, the index
// name after CREATE [UNIQUE] INDEX). It skips the optional IF NOT EXISTS and
// TEMP phrases.
func skipObjectNameAfter(tokens []alterToken, i int, keywords ...string) bool {
	j := i - 1
	if j >= 0 && isKeywordToken(tokens[j], "EXISTS") && j-1 >= 0 && isKeywordToken(tokens[j-1], "NOT") && j-2 >= 0 && isKeywordToken(tokens[j-2], "IF") {
		j -= 3
	} else if j >= 0 && isKeywordToken(tokens[j], "TEMPORARY") {
		j--
	} else if j >= 0 && isKeywordToken(tokens[j], "TEMP") {
		j--
	}
	if j < 0 {
		return false
	}
	for _, kw := range keywords {
		if isKeywordToken(tokens[j], kw) {
			return true
		}
	}
	// CREATE UNIQUE INDEX: UNIQUE sits between CREATE and INDEX.
	if j >= 0 && isKeywordToken(tokens[j], "UNIQUE") && j-1 >= 0 && isKeywordToken(tokens[j-1], "CREATE") && containsKeyword(keywords, "INDEX") {
		return true
	}
	return false
}

func containsKeyword(list []string, kw string) bool {
	for _, k := range list {
		if strings.EqualFold(k, kw) {
			return true
		}
	}
	return false
}

func needsQuoting(name string) bool {
	if name == "" {
		return true
	}
	lex := lexer.New(name)
	tok := lex.Next()
	if tok.Kind != lexer.TokIdent || tok.Pos != 0 || len(tok.Value) != len(name) {
		return true
	}
	return lex.Next().Kind != lexer.TokEOF
}

// rewriteNameToken builds the replacement text for a renamed identifier,
// preserving the quoting style of the original token and quoting whenever
// newName is a keyword or contains non-identifier characters.
func rewriteNameToken(tok alterToken, newName string) string {
	if strings.HasPrefix(tok.raw, `"`) || strings.HasPrefix(tok.raw, "`") || strings.HasPrefix(tok.raw, "[") || needsQuoting(newName) {
		return quoteName(newName)
	}
	return newName
}

// rewriteColumnNameInTableSQL rewrites column-name tokens inside a CREATE
// TABLE statement, protecting the table name after CREATE TABLE.
func rewriteColumnNameInTableSQL(sql, oldName, newName string) string {
	tokens := lexAlterSQL(sql)
	var rewrites []rewrite
	for i, tok := range tokens {
		if !nameEquals(tok, oldName) {
			continue
		}
		if skipObjectNameAfter(tokens, i, "TABLE") {
			continue
		}
		rewrites = append(rewrites, rewrite{start: tok.start, end: tok.end, text: rewriteNameToken(tok, newName)})
	}
	return applyRewrites(sql, rewrites)
}

// rewriteColumnNameInIndexSQL rewrites column-name tokens inside a CREATE
// INDEX statement, protecting the index name after CREATE INDEX and the
// table name after ON.
func rewriteColumnNameInIndexSQL(sql, oldName, newName string) string {
	tokens := lexAlterSQL(sql)
	var rewrites []rewrite
	for i, tok := range tokens {
		if !nameEquals(tok, oldName) {
			continue
		}
		if skipObjectNameAfter(tokens, i, "INDEX") || (i > 0 && isKeywordToken(tokens[i-1], "ON")) {
			continue
		}
		rewrites = append(rewrites, rewrite{start: tok.start, end: tok.end, text: rewriteNameToken(tok, newName)})
	}
	return applyRewrites(sql, rewrites)
}

// rewriteColumnNameInFKReferences rewrites column-name tokens inside the
// parenthesized column lists of `REFERENCES <table> (...)` clauses whose
// referenced table matches table. Used when a column of table is renamed and
// other tables' foreign keys reference it.
func rewriteColumnNameInFKReferences(sql, table, oldCol, newCol string) string {
	tokens := lexAlterSQL(sql)
	var rewrites []rewrite
	for i := 0; i < len(tokens); i++ {
		if !isKeywordToken(tokens[i], "REFERENCES") {
			continue
		}
		// Optional schema qualifier: REFERENCES main.t (...)
		j := i + 1
		refTable := ""
		if j < len(tokens) && isNameToken(tokens[j]) {
			refTable = tokens[j].value
			j++
			if j+1 < len(tokens) && tokens[j].kind == lexer.TokDot && isNameToken(tokens[j+1]) {
				refTable = tokens[j+1].value
				j += 2
			}
		}
		if !strings.EqualFold(refTable, table) || j >= len(tokens) || tokens[j].kind != lexer.TokLParen {
			continue
		}
		depth := 0
		for k := j; k < len(tokens); k++ {
			if tokens[k].kind == lexer.TokLParen {
				depth++
				continue
			}
			if tokens[k].kind == lexer.TokRParen {
				depth--
				if depth == 0 {
					break
				}
				continue
			}
			if depth == 1 && nameEquals(tokens[k], oldCol) {
				rewrites = append(rewrites, rewrite{start: tokens[k].start, end: tokens[k].end, text: rewriteNameToken(tokens[k], newCol)})
			}
		}
	}
	return applyRewrites(sql, rewrites)
}

// clauseKeyword reports whether the keyword ends a FROM-list.
func clauseKeyword(tok alterToken) bool {
	if tok.kind != lexer.TokKeyword {
		return false
	}
	switch strings.ToUpper(tok.value) {
	case "WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "ON", "UNION", "EXCEPT",
		"INTERSECT", "SET", "VALUES", "WHEN", "THEN", "ELSE", "END", "AND", "OR",
		"NOT", "IN", "LIKE", "BETWEEN", "IS", "RETURNING":
		return true
	}
	return false
}

// rewriteTableNameInSQL rewrites references to oldTable inside a view or
// trigger body (or any SQL text), replacing them with the quoted new name
// like SQLite does after RENAME TO. The object's own name after CREATE VIEW /
// CREATE TRIGGER is protected, as are column references.
func rewriteTableNameInSQL(sql, oldTable, newTable string) string {
	tokens := lexAlterSQL(sql)
	quoted := quoteName(newTable)
	var rewrites []rewrite
	inFromList := false
	for i, tok := range tokens {
		prev := alterToken{}
		if i > 0 {
			prev = tokens[i-1]
		}
		next := alterToken{}
		if i+1 < len(tokens) {
			next = tokens[i+1]
		}
		if !nameEquals(tok, oldTable) {
			if isKeywordToken(tok, "FROM") || isKeywordToken(tok, "JOIN") {
				inFromList = true
			} else if clauseKeyword(tok) {
				inFromList = false
			}
			continue
		}
		// Protect the object's own name in CREATE VIEW / CREATE TRIGGER.
		if skipObjectNameAfter(tokens, i, "VIEW", "TRIGGER") {
			continue
		}
		relationPos := prev.kind == lexer.TokKeyword && (isKeywordToken(prev, "FROM") || isKeywordToken(prev, "JOIN") ||
			isKeywordToken(prev, "INTO") || isKeywordToken(prev, "UPDATE"))
		commaInFrom := prev.kind == lexer.TokComma && inFromList
		schemaQualified := prev.kind == lexer.TokDot && i >= 2 && isNameToken(tokens[i-2]) &&
			(strings.EqualFold(tokens[i-2].value, "main") || strings.EqualFold(tokens[i-2].value, "temp"))
		relationQualifier := next.kind == lexer.TokDot // t.col — t is a relation
		afterRParen := prev.kind == lexer.TokRParen
		afterLParen := prev.kind == lexer.TokLParen
		if (relationPos || commaInFrom || schemaQualified || relationQualifier) && !afterRParen && !afterLParen {
			rewrites = append(rewrites, rewrite{start: tok.start, end: tok.end, text: quoted})
		}
	}
	return applyRewrites(sql, rewrites)
}

// rewriteTableNameInFKReferences rewrites the referenced table name in
// `REFERENCES oldTable (...)` clauses, including schema-qualified forms.
func rewriteTableNameInFKReferences(sql, oldTable, newTable string) string {
	tokens := lexAlterSQL(sql)
	quoted := quoteName(newTable)
	var rewrites []rewrite
	for i := 0; i < len(tokens); i++ {
		if !isKeywordToken(tokens[i], "REFERENCES") {
			continue
		}
		j := i + 1
		if j < len(tokens) && isNameToken(tokens[j]) {
			if strings.EqualFold(tokens[j].value, oldTable) {
				rewrites = append(rewrites, rewrite{start: tokens[j].start, end: tokens[j].end, text: quoted})
			} else if j+2 < len(tokens) && tokens[j+1].kind == lexer.TokDot && isNameToken(tokens[j+2]) &&
				strings.EqualFold(tokens[j+2].value, oldTable) {
				rewrites = append(rewrites, rewrite{start: tokens[j+2].start, end: tokens[j+2].end, text: quoted})
			}
		}
	}
	return applyRewrites(sql, rewrites)
}

// columnDefSpan returns the token span (start inclusive, end exclusive) of
// the top-level column definition named colName, plus the token index of the
// closing paren of the column list. found is false when colName has no
// definition.
func columnDefSpan(sql, colName string) (spanStart, spanEnd, closeParen int, found bool) {
	tokens := lexAlterSQL(sql)
	paren := -1
	for i, tok := range tokens {
		if isKeywordToken(tok, "TABLE") {
			j := i + 1
			if j < len(tokens) && isKeywordToken(tokens[j], "TEMP") {
				j++
			}
			if j < len(tokens) && isKeywordToken(tokens[j], "TEMPORARY") {
				j++
			}
			if j < len(tokens) && isKeywordToken(tokens[j], "IF") && j+1 < len(tokens) && isKeywordToken(tokens[j+1], "NOT") && j+2 < len(tokens) && isKeywordToken(tokens[j+2], "EXISTS") {
				j += 3
			}
			for j < len(tokens) && isNameToken(tokens[j]) {
				j++
				if j < len(tokens) && tokens[j].kind == lexer.TokDot {
					j++
				} else {
					break
				}
			}
			for j < len(tokens) && tokens[j].kind != lexer.TokLParen && tokens[j].kind != lexer.TokSemicolon {
				j++
			}
			if j < len(tokens) && tokens[j].kind == lexer.TokLParen {
				paren = j
			}
			break
		}
	}
	if paren < 0 {
		return 0, 0, -1, false
	}
	depth := 0
	type defSpan struct{ start, end int }
	var spans []defSpan
	cur := -1
	closeParen = -1
	for i := paren; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok.kind {
		case lexer.TokLParen:
			if depth == 0 {
				cur = i + 1
			}
			depth++
		case lexer.TokRParen:
			depth--
			if depth == 0 {
				closeParen = i
				i = len(tokens)
			}
		case lexer.TokComma:
			if depth == 1 {
				if cur >= 0 {
					spans = append(spans, defSpan{start: cur, end: i})
				}
				cur = i + 1
			}
		}
	}
	if cur >= 0 && closeParen >= 0 {
		spans = append(spans, defSpan{start: cur, end: closeParen})
	}
	for _, span := range spans {
		first := -1
		for k := span.start; k < span.end; k++ {
			if isNameToken(tokens[k]) {
				first = k
				break
			}
		}
		if first >= 0 && strings.EqualFold(tokens[first].value, colName) {
			return span.start, span.end, closeParen, true
		}
	}
	return 0, 0, -1, false
}

// stripColumnDefinition removes the top-level column definition named colName
// from a CREATE TABLE statement, including its trailing (or leading) comma.
func stripColumnDefinition(sql, colName string) string {
	startIdx, endIdx, closeParenIdx, found := columnDefSpan(sql, colName)
	if !found {
		return sql
	}
	tokens := lexAlterSQL(sql)
	start := tokens[startIdx].start
	var end int
	if endIdx < closeParenIdx {
		// The span ends at the following comma token; remove it too.
		end = tokens[endIdx].end
		// Eat the whitespace between the preceding comma and the column
		// so the surviving text stays tidy ("a TEXT, b INT").
		if startIdx > 0 && tokens[startIdx-1].kind == lexer.TokComma {
			for start > tokens[startIdx-1].end {
				c := sql[start-1]
				if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
					break
				}
				start--
			}
		}
	} else {
		// Last column: stop before the closing paren and remove the
		// preceding comma instead.
		end = tokens[endIdx-1].end
		if startIdx > 0 && tokens[startIdx-1].kind == lexer.TokComma {
			start = tokens[startIdx-1].start
		}
	}
	return applyRewrites(sql, []rewrite{{start: start, end: end, text: ""}})
}

// constraintClauseEnd returns the byte offset just past the end of a
// constraint clause whose first token (after the constraint name) is at
// token index start: CHECK '(' expr ')' with an optional ON CONFLICT clause.
func constraintClauseEnd(tokens []alterToken, start int) int {
	i := start
	if i+1 < len(tokens) && isKeywordToken(tokens[i], "NOT") && isKeywordToken(tokens[i+1], "NULL") {
		i += 2
	} else if i < len(tokens) && isKeywordToken(tokens[i], "CHECK") {
		i++
	}
	if i < len(tokens) && tokens[i].kind == lexer.TokLParen {
		depth := 0
		for ; i < len(tokens); i++ {
			if tokens[i].kind == lexer.TokLParen {
				depth++
				continue
			}
			if tokens[i].kind == lexer.TokRParen {
				depth--
				if depth == 0 {
					i++
					break
				}
			}
		}
	}
	if i+1 < len(tokens) && isKeywordToken(tokens[i], "ON") && isKeywordToken(tokens[i+1], "CONFLICT") {
		i += 2
		if i < len(tokens) && isNameToken(tokens[i]) {
			i++
		}
	}
	if i > len(tokens) {
		i = len(tokens)
	}
	if i == 0 {
		return 0
	}
	return tokens[i-1].end
}

// stripConstraintFromSQL removes a named table-level constraint clause
// (`CONSTRAINT <name> CHECK (...)`) from a CREATE TABLE statement.
func stripConstraintFromSQL(sql, name string) string {
	tokens := lexAlterSQL(sql)
	for i := 0; i < len(tokens); i++ {
		if !isKeywordToken(tokens[i], "CONSTRAINT") || i+1 >= len(tokens) || !nameEquals(tokens[i+1], name) {
			continue
		}
		end := constraintClauseEnd(tokens, i+2)
		start := tokens[i].start
		if i > 0 && tokens[i-1].kind == lexer.TokComma {
			start = tokens[i-1].start
		}
		return applyRewrites(sql, []rewrite{{start: start, end: end, text: ""}})
	}
	return sql
}

// stripColumnConstraintFromSQL removes a named column-level CHECK constraint
// from the definition of the given column.
func stripColumnConstraintFromSQL(sql, colName, name string) string {
	tokens := lexAlterSQL(sql)
	spanStart, spanEnd, _, found := columnDefSpan(sql, colName)
	if !found {
		return sql
	}
	for i := spanStart; i < spanEnd; i++ {
		if !isKeywordToken(tokens[i], "CONSTRAINT") || i+1 >= spanEnd || !nameEquals(tokens[i+1], name) {
			continue
		}
		end := constraintClauseEnd(tokens, i+2)
		return applyRewrites(sql, []rewrite{{start: tokens[i].start, end: end, text: ""}})
	}
	return sql
}

// stripColumnNotNullFromSQL removes any explicit [CONSTRAINT name] NOT NULL
// [ON CONFLICT action] clause from colName's definition in a CREATE TABLE SQL.
// Returns (sql, false) when the column has no NOT NULL clause (SQLite 3.55
// treats DROP NOT NULL on a nullable column as a no-op).
func stripColumnNotNullFromSQL(sql, colName string) (string, bool) {
	tokens := lexAlterSQL(sql)
	spanStart, spanEnd, _, found := columnDefSpan(sql, colName)
	if !found {
		return sql, false
	}
	var rewrites []rewrite
	depth := 0
	for i := spanStart; i < spanEnd; i++ {
		if tokens[i].kind == lexer.TokLParen {
			depth++
			continue
		}
		if tokens[i].kind == lexer.TokRParen {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth > 0 {
			continue
		}
		if isKeywordToken(tokens[i], "CONSTRAINT") && i+3 < spanEnd && isKeywordToken(tokens[i+2], "NOT") && isKeywordToken(tokens[i+3], "NULL") {
			end := constraintClauseEnd(tokens, i+2)
			start := tokens[i].start
			for start > 0 && (sql[start-1] == ' ' || sql[start-1] == '\t') {
				start--
			}
			rewrites = append(rewrites, rewrite{start: start, end: end, text: ""})
			i += 3
			continue
		}
		if isKeywordToken(tokens[i], "NOT") && i+1 < spanEnd && isKeywordToken(tokens[i+1], "NULL") {
			end := constraintClauseEnd(tokens, i)
			start := tokens[i].start
			for start > 0 && (sql[start-1] == ' ' || sql[start-1] == '\t') {
				start--
			}
			rewrites = append(rewrites, rewrite{start: start, end: end, text: ""})
			i++
		}
	}
	if len(rewrites) == 0 {
		return sql, false
	}
	return applyRewrites(sql, rewrites), true
}

// setColumnNotNullInSQL replaces any existing NOT NULL clause on colName with
// "NOT NULL [ON CONFLICT action]" appended at the end of the column definition.
func setColumnNotNullInSQL(sql, colName, conflict string) string {
	cleaned, _ := stripColumnNotNullFromSQL(sql, colName)
	tokens := lexAlterSQL(cleaned)
	spanStart, spanEnd, _, found := columnDefSpan(cleaned, colName)
	if !found || spanEnd <= spanStart {
		return cleaned
	}
	clause := " NOT NULL"
	if conflict != "" {
		clause += " ON CONFLICT " + strings.ToUpper(conflict)
	}
	insertAt := tokens[spanEnd-1].end
	return cleaned[:insertAt] + clause + cleaned[insertAt:]
}

// rewriteCreateTableName replaces the table-name token of a CREATE TABLE
// statement with the quoted new name (SQLite's RENAME TO rendering).
func rewriteCreateTableName(sql, newName string) string {
	tokens := lexAlterSQL(sql)
	quoted := quoteName(newName)
	for i := 0; i < len(tokens); i++ {
		if !isKeywordToken(tokens[i], "CREATE") {
			continue
		}
		j := i + 1
		if j < len(tokens) && (isKeywordToken(tokens[j], "TEMP") || isKeywordToken(tokens[j], "TEMPORARY")) {
			j++
		}
		// CREATE VIRTUAL TABLE name ... (virtual-table schema rows).
		if j < len(tokens) && isKeywordToken(tokens[j], "VIRTUAL") {
			j++
		}
		if j < len(tokens) && isKeywordToken(tokens[j], "TABLE") {
			j++
			if j+1 < len(tokens) && isKeywordToken(tokens[j], "IF") && isKeywordToken(tokens[j+1], "NOT") && j+2 < len(tokens) && isKeywordToken(tokens[j+2], "EXISTS") {
				j += 3
			}
			// Optional schema qualifier: CREATE TABLE main.t (...)
			if j+1 < len(tokens) && isNameToken(tokens[j]) && tokens[j+1].kind == lexer.TokDot {
				j += 2
			}
			if j < len(tokens) && isNameToken(tokens[j]) {
				return applyRewrites(sql, []rewrite{{start: tokens[j].start, end: tokens[j].end, text: quoted}})
			}
		}
	}
	return sql
}

// rewriteIndexTableName replaces the table-name token after ON in a CREATE
// INDEX statement with the quoted new name.
func rewriteIndexTableName(sql, newName string) string {
	tokens := lexAlterSQL(sql)
	quoted := quoteName(newName)
	for i := 0; i < len(tokens); i++ {
		if isKeywordToken(tokens[i], "ON") && i+1 < len(tokens) && isNameToken(tokens[i+1]) {
			return applyRewrites(sql, []rewrite{{start: tokens[i+1].start, end: tokens[i+1].end, text: quoted}})
		}
	}
	return sql
}

// rewriteColumnNameInSchemaSQL rewrites references to a renamed column inside
// a view or trigger body. Unqualified references are rewritten; qualified
// references are rewritten only when the qualifier is the renamed table
// (t.oldCol), so other tables' columns with the same name survive.
func rewriteColumnNameInSchemaSQL(sql, table, oldCol, newCol string) string {
	tokens := lexAlterSQL(sql)
	var rewrites []rewrite

	// Track INSERT ... (column list) targets.  An unqualified column name
	// inside the column list of a different table (e.g. an audit-log INSERT
	// inside a trigger body) resolves against that table, so it must not be
	// rewritten; SQLite only rewrites references attributable to the renamed
	// table.  Only a parenthesised list immediately after the table name is
	// a column list; VALUES/expression parens are not.  A column list is a
	// single paren pair, so no nesting depth is needed.
	insertTable := ""
	inColList := false
	for i, tok := range tokens {
		if tok.kind == lexer.TokLParen {
			if insertTable != "" && !inColList {
				inColList = true
			}
			continue
		}
		if tok.kind == lexer.TokRParen {
			if inColList {
				inColList = false
				insertTable = ""
			}
			continue
		}
		if isKeywordToken(tok, "INTO") && i+1 < len(tokens) && isNameToken(tokens[i+1]) {
			if i+2 < len(tokens) && tokens[i+2].kind == lexer.TokLParen {
				insertTable = tokens[i+1].value
				inColList = false
			} else {
				insertTable = ""
				inColList = false
			}
			continue
		}
		if !nameEquals(tok, oldCol) {
			continue
		}
		if skipObjectNameAfter(tokens, i, "VIEW", "TRIGGER") {
			continue
		}
		prev := alterToken{}
		if i > 0 {
			prev = tokens[i-1]
		}
		next := alterToken{}
		if i+1 < len(tokens) {
			next = tokens[i+1]
		}
		if next.kind == lexer.TokDot {
			// Relation or alias qualifier (t.col), not a column reference.
			continue
		}
		if prev.kind == lexer.TokDot {
			// Qualified reference: rewrite only when the qualifier is the
			// renamed table itself, or the NEW/OLD trigger row aliases.
			if i < 2 {
				continue
			}
			qual := tokens[i-2]
			if !nameEquals(qual, table) && !isTriggerRowAlias(qual) {
				continue
			}
		}
		if inColList && prev.kind != lexer.TokDot && !strings.EqualFold(insertTable, table) {
			// Unqualified name in the column list of another table: the
			// name belongs to that table.
			continue
		}
		rewrites = append(rewrites, rewrite{start: tok.start, end: tok.end, text: rewriteNameToken(tok, newCol)})
	}
	return applyRewrites(sql, rewrites)
}

// isTriggerRowAlias reports whether tok is the NEW or OLD row alias used
// to qualify column references inside trigger bodies.
func isTriggerRowAlias(tok alterToken) bool {
	return isNameToken(tok) && (strings.EqualFold(tok.value, "NEW") || strings.EqualFold(tok.value, "OLD"))
}

// schemaSQLReferencesTable reports whether sql references the table in a
// relation position (FROM/JOIN/INTO/UPDATE or a qualified/qualifier name).
func schemaSQLReferencesTable(sql, table string) bool {
	tokens := lexAlterSQL(sql)
	for i, tok := range tokens {
		if !nameEquals(tok, table) {
			continue
		}
		prev := alterToken{}
		if i > 0 {
			prev = tokens[i-1]
		}
		next := alterToken{}
		if i+1 < len(tokens) {
			next = tokens[i+1]
		}
		if isKeywordToken(prev, "FROM") || isKeywordToken(prev, "JOIN") || isKeywordToken(prev, "INTO") || isKeywordToken(prev, "UPDATE") {
			return true
		}
		if next.kind == lexer.TokDot || (prev.kind == lexer.TokDot && i >= 2 &&
			(strings.EqualFold(tokens[i-2].value, "main") || strings.EqualFold(tokens[i-2].value, "temp"))) {
			return true
		}
	}
	return false
}

// schemaSQLReferencesColumn reports whether sql contains an identifier token
// matching name (used to reject DROP COLUMN when a view references it).
func schemaSQLReferencesColumn(sql, name string) bool {
	tokens := lexAlterSQL(sql)
	for i, tok := range tokens {
		if !nameEquals(tok, name) {
			continue
		}
		if skipObjectNameAfter(tokens, i, "VIEW") {
			continue
		}
		next := alterToken{}
		if i+1 < len(tokens) {
			next = tokens[i+1]
		}
		if next.kind == lexer.TokDot {
			continue // relation qualifier, not a column reference
		}
		return true
	}
	return false
}

// exprReferencesColumn reports whether expression references a column whose
// name matches name (case-insensitively).
func exprReferencesColumn(expression ast.Expr, name string) bool {
	if expression == nil {
		return false
	}
	found := false
	walkExpr(expression, func(node ast.Expr) {
		if ref, ok := node.(*ast.ColumnRef); ok && strings.EqualFold(ref.Column, name) {
			found = true
		}
	})
	return found
}

// walkExpr visits every node of an expression tree depth-first.
func walkExpr(expression ast.Expr, visit func(ast.Expr)) {
	if expression == nil {
		return
	}
	visit(expression)
	switch node := expression.(type) {
	case *ast.UnaryOp:
		walkExpr(node.Expr, visit)
	case *ast.BinaryOp:
		walkExpr(node.Left, visit)
		walkExpr(node.Right, visit)
	case *ast.FuncCall:
		for _, arg := range node.Args {
			walkExpr(arg, visit)
		}
		for _, term := range node.OrderBy {
			walkExpr(term.Expr, visit)
		}
		if node.Over != nil {
			for _, p := range node.Over.PartitionBy {
				walkExpr(p, visit)
			}
			for _, term := range node.Over.OrderBy {
				walkExpr(term.Expr, visit)
			}
		}
		walkExpr(node.Filter, visit)
	case *ast.CaseExpr:
		walkExpr(node.CaseExpr, visit)
		for _, branch := range node.Whens {
			walkExpr(branch.When, visit)
			walkExpr(branch.Then, visit)
		}
		walkExpr(node.Else, visit)
	case *ast.InListExpr:
		walkExpr(node.Expr, visit)
		for _, item := range node.Values {
			walkExpr(item, visit)
		}
	case *ast.IsNullExpr:
		walkExpr(node.Expr, visit)
	case *ast.IsDistinctFromExpr:
		walkExpr(node.Left, visit)
		walkExpr(node.Right, visit)
	case *ast.BetweenExpr:
		walkExpr(node.Expr, visit)
		walkExpr(node.Lower, visit)
		walkExpr(node.Upper, visit)
	case *ast.LikeExpr:
		walkExpr(node.Expr, visit)
		walkExpr(node.Pattern, visit)
		walkExpr(node.Escape, visit)
	case *ast.MatchExpr:
		walkExpr(node.Expr, visit)
		walkExpr(node.Pattern, visit)
	case *ast.CollateExpr:
		walkExpr(node.Expr, visit)
	case *ast.RowExpr:
		for _, item := range node.Values {
			walkExpr(item, visit)
		}
	case *ast.ParenExpr:
		walkExpr(node.Expr, visit)
	}
}

// checkRenameColumnInJoin checks whether renaming oldCol on table would affect
// a USING(...) clause or NATURAL JOIN in a view or trigger definition
// (mirroring SQLite 3.55.0's renameColumnJoinCheck).
func checkRenameColumnInJoin(sql, objType, objName, table, oldCol string, cat Catalog) error {
	stmts, err := sqlparser.Parse(sql)
	if err != nil || len(stmts) != 1 {
		return nil
	}
	prepFor := func(isNat bool) string {
		if objType == "trigger" {
			return "within TRIGGER"
		}
		if isNat {
			return "in VIEW"
		}
		return "of VIEW"
	}
	var checkErr error
	tableHasCol := func(tblName string) bool {
		if cat == nil {
			return false
		}
		t := cat.Lookup(tblName)
		if t == nil {
			return false
		}
		for _, c := range t.Columns {
			if strings.EqualFold(c.Name, oldCol) {
				return true
			}
		}
		return false
	}

	var walkQuery func(q ast.Query)
	var walkExprSubqueries func(e ast.Expr)
	var walkFromItem func(item ast.FromItem) []string

	walkExprSubqueries = func(e ast.Expr) {
		if e == nil || checkErr != nil {
			return
		}
		walkExpr(e, func(node ast.Expr) {
			if checkErr != nil {
				return
			}
			switch v := node.(type) {
			case *ast.SubqueryExpr:
				walkQuery(v.Query)
			case *ast.ExistsExpr:
				walkQuery(v.Query)
			case *ast.InSubqueryExpr:
				walkExprSubqueries(v.Expr)
				walkQuery(v.Query)
			}
		})
	}

	// walkFromItem walks a FROM tree left-to-right, validating every JoinExpr's
	// USING / NATURAL clause and returning the base table names on the left.
	walkFromItem = func(item ast.FromItem) []string {
		if item == nil || checkErr != nil {
			return nil
		}
		switch v := item.(type) {
		case *ast.TableRef:
			return []string{v.Name}
		case *ast.SubqueryRef:
			walkQuery(v.Query)
		case *ast.ParenJoinRef:
			return walkFromItem(v.Inner)
		case *ast.JoinExpr:
			leftTables := walkFromItem(v.Left)
			if checkErr != nil {
				return leftTables
			}
			rightTables := walkFromItem(v.Right)
			if checkErr != nil {
				return append(leftTables, rightTables...)
			}
			walkExprSubqueries(v.On)
			if checkErr != nil {
				return append(leftTables, rightTables...)
			}

			// Determine whether oldCol is matched by USING(...) or NATURAL JOIN.
			matchedUsing := false
			for _, u := range v.Using {
				if strings.EqualFold(u, oldCol) {
					matchedUsing = true
					break
				}
			}
			if matchedUsing || v.Natural {
				rightMatch := ""
				for _, rt := range rightTables {
					if tableHasCol(rt) {
						rightMatch = rt
						break
					}
				}
				leftMatch := ""
				for _, lt := range leftTables {
					if tableHasCol(lt) {
						leftMatch = lt
						break
					}
				}
				// For NATURAL JOIN, oldCol participates only when present on both sides.
				participates := matchedUsing || (leftMatch != "" && rightMatch != "")
				if participates && (strings.EqualFold(rightMatch, table) || strings.EqualFold(leftMatch, table)) {
					if v.Natural {
						checkErr = fmt.Errorf("cannot rename %s because it participates in a NATURAL JOIN %s %s", oldCol, prepFor(true), objName)
					} else {
						checkErr = fmt.Errorf("cannot rename %s because it appears in a USING clause %s %s", oldCol, prepFor(false), objName)
					}
					return nil
				}
			}
			return append(leftTables, rightTables...)
		}
		return nil
	}

	walkWith := func(w *ast.WithClause) {
		if w == nil || checkErr != nil {
			return
		}
		for _, cte := range w.CTEs {
			walkQuery(cte.Query)
			if cte.RecursiveQuery != nil {
				walkQuery(cte.RecursiveQuery)
			}
		}
	}

	walkQuery = func(q ast.Query) {
		if q == nil || checkErr != nil {
			return
		}
		switch s := q.(type) {
		case *ast.SelectStmt:
			walkWith(s.With)
			walkFromItem(s.From)
			for _, c := range s.Cols {
				walkExprSubqueries(c.Expr)
			}
			walkExprSubqueries(s.Where)
			for _, g := range s.GroupBy {
				walkExprSubqueries(g)
			}
			walkExprSubqueries(s.Having)
			for _, o := range s.OrderBy {
				walkExprSubqueries(o.Expr)
			}
			walkExprSubqueries(s.Limit)
			walkExprSubqueries(s.Offset)
		case *ast.UnionStmt:
			walkWith(s.With)
			if s.Left != nil {
				walkQuery(s.Left)
			}
			if s.Right != nil {
				walkQuery(s.Right)
			}
			for _, o := range s.OrderBy {
				walkExprSubqueries(o.Expr)
			}
			walkExprSubqueries(s.Limit)
			walkExprSubqueries(s.Offset)
		}
	}

	walkStmt := func(st ast.Stmt) {
		if st == nil || checkErr != nil {
			return
		}
		switch s := st.(type) {
		case *ast.SelectStmt:
			walkQuery(s)
		case *ast.UnionStmt:
			walkQuery(s)
		case *ast.InsertStmt:
			walkWith(s.With)
			if s.Select != nil {
				walkQuery(s.Select)
			}
			for _, row := range s.Rows {
				for _, e := range row {
					walkExprSubqueries(e)
				}
			}
		case *ast.UpdateStmt:
			walkWith(s.With)
			if s.From != nil {
				// Target table is implicitly the leftmost source in UPDATE ... FROM.
				walkFromItem(&ast.JoinExpr{Left: s.Table, Right: s.From})
			}
			for _, set := range s.Sets {
				walkExprSubqueries(set.Value)
			}
			walkExprSubqueries(s.Where)
		case *ast.DeleteStmt:
			walkWith(s.With)
			walkExprSubqueries(s.Where)
		}
	}

	switch st := stmts[0].(type) {
	case *ast.CreateViewStmt:
		walkQuery(st.Query)
	case *ast.CreateTriggerStmt:
		walkExprSubqueries(st.When)
		for _, b := range st.Bodies {
			walkStmt(b)
		}
	}
	return checkErr
}

// unused guard to keep analyzer referenced if catalog lookup grows.
var _ *analyzer.Table

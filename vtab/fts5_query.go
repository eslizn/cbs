package vtab

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/eslizn/cbs/engine/format"
)

// FTS5 MATCH query parsing and evaluation.
//
// The grammar mirrors the reference FTS5 expression parser
// (fts5ExprGetToken / fts5parse.y in sqlite3.c): OR < AND < NOT <
// implicit AND, colsets, phrases, prefix terms, NEAR() clusters, the
// caret ("must be first token") modifier, and the reference error texts.

// ---- lexer ----

type fts5QTokKind int

const (
	fts5TokEOF fts5QTokKind = iota
	fts5TokString
	fts5TokLP
	fts5TokRP
	fts5TokLCP
	fts5TokRCP
	fts5TokColon
	fts5TokComma
	fts5TokPlus
	fts5TokStar
	fts5TokMinus
	fts5TokCaret
	fts5TokAND
	fts5TokOR
	fts5TokNOT
)

type fts5QToken struct {
	kind fts5QTokKind
	text string
}

type fts5QLexer struct {
	src string
	pos int
	err error
}

// fts5IsBarewordByte mirrors sqlite3Fts5IsBareword: [0-9A-Za-z_], 0x12
// and every byte >= 0x80 are bareword characters.
func fts5IsBarewordByte(b byte) bool {
	if b >= 0x80 {
		return true
	}
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == 0x12
}

func (l *fts5QLexer) next() fts5QToken {
	if l.err != nil {
		return fts5QToken{kind: fts5TokEOF}
	}
	src := l.src
	for l.pos < len(src) {
		c := src[l.pos]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			break
		}
		l.pos++
	}
	if l.pos >= len(src) {
		return fts5QToken{kind: fts5TokEOF}
	}
	start := l.pos
	c := src[l.pos]
	switch c {
	case '(':
		l.pos++
		return fts5QToken{kind: fts5TokLP}
	case ')':
		l.pos++
		return fts5QToken{kind: fts5TokRP}
	case '{':
		l.pos++
		return fts5QToken{kind: fts5TokLCP}
	case '}':
		l.pos++
		return fts5QToken{kind: fts5TokRCP}
	case ':':
		l.pos++
		return fts5QToken{kind: fts5TokColon}
	case ',':
		l.pos++
		return fts5QToken{kind: fts5TokComma}
	case '+':
		l.pos++
		return fts5QToken{kind: fts5TokPlus}
	case '*':
		l.pos++
		return fts5QToken{kind: fts5TokStar}
	case '-':
		l.pos++
		return fts5QToken{kind: fts5TokMinus}
	case '^':
		l.pos++
		return fts5QToken{kind: fts5TokCaret}
	case '"':
		i := l.pos + 1
		for {
			if i >= len(src) {
				l.err = fmt.Errorf("unterminated string")
				return fts5QToken{kind: fts5TokEOF}
			}
			if src[i] == '"' {
				if i+1 < len(src) && src[i+1] == '"' {
					i += 2
					continue
				}
				break
			}
			i++
		}
		l.pos = i + 1
		return fts5QToken{kind: fts5TokString, text: src[start:l.pos]}
	}
	if !fts5IsBarewordByte(c) {
		l.err = fmt.Errorf("fts5: syntax error near %q", string(c))
		return fts5QToken{kind: fts5TokEOF}
	}
	l.pos++
	for l.pos < len(src) && fts5IsBarewordByte(src[l.pos]) {
		l.pos++
	}
	text := src[start:l.pos]
	switch text {
	case "OR":
		return fts5QToken{kind: fts5TokOR, text: text}
	case "NOT":
		return fts5QToken{kind: fts5TokNOT, text: text}
	case "AND":
		return fts5QToken{kind: fts5TokAND, text: text}
	}
	return fts5QToken{kind: fts5TokString, text: text}
}

// fts5Dequote strips surrounding double quotes, unescaping "" -> ".
func fts5Dequote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		body := s[1 : len(s)-1]
		return strings.ReplaceAll(body, `""`, `"`)
	}
	return s
}

// ---- AST ----

// fts5QNode evaluates to a rowid set. Phrase nodes additionally record
// their per-document instance/token positions for ranking and the
// auxiliary functions.
type fts5QNode interface {
	eval(ctx context.Context, qe *fts5QueryEval) (map[int64]struct{}, error)
}

// fts5QPhrase is one phrase: one or more tokenized terms that must
// appear consecutively (detail=full), or just co-occur otherwise.
type fts5QPhrase struct {
	terms    []string
	prefixes []bool // per-term '*' prefix flag, parallel to terms
	first    bool   // '^' caret: anchor must be at position 0
	cols     []int  // nil = unrestricted; non-nil empty = matches nothing
	query    *fts5Query
	// evaluation results
	docs map[int64]*fts5PhraseRow
}

type fts5PhraseRow struct {
	instances []uint64 // anchor positions, packed col<<32|pos
	tokens    []uint64 // all matched token positions, packed
}

type fts5QAnd struct {
	left, right fts5QNode
}

type fts5QOr struct {
	left, right fts5QNode
}

type fts5QNot struct {
	left, right fts5QNode
}

// fts5QColset applies a column filter to every phrase below child.
type fts5QColset struct {
	cols  []int
	child fts5QNode
}

// fts5QNear matches a NEAR(a b, n) cluster.
type fts5QNear struct {
	phrases []*fts5QPhrase
	near    int
}

// fts5Query is a parsed MATCH expression.
type fts5Query struct {
	root    fts5QNode
	phrases []*fts5QPhrase
	raw     string             // original pattern text
	rows    map[int64]struct{} // final rowid set (filled by evalMatchQuery)
}

// fts5QueryEval carries per-evaluation state (term doclist cache).
type fts5QueryEval struct {
	t       *FTS5Table
	tok     *fts5Tokenizer
	termDoc map[string][]fts5DocEntry
	prefix  map[string]map[int64][]uint64
}

func (p *fts5QPhrase) eval(ctx context.Context, qe *fts5QueryEval) (map[int64]struct{}, error) {
	termPos := make([]map[int64][]uint64, len(p.terms))
	for i, term := range p.terms {
		isPrefix := i < len(p.prefixes) && p.prefixes[i]
		positions, err := qe.loadTermPositions(ctx, term, isPrefix)
		if err != nil {
			return nil, err
		}
		termPos[i] = positions
	}
	docs := make(map[int64]*fts5PhraseRow)
	if len(termPos) == 0 || (p.cols != nil && len(p.cols) == 0) {
		p.docs = docs
		return make(map[int64]struct{}), nil
	}
	fullDetail := qe.t.detail == fts5DetailFull
	if !fullDetail {
		// detail=column/none stores no positions: a phrase matches a row
		// when every term occurs in it (AND semantics), and column
		// filters cannot be applied (documented deviation: the reference
		// stores column info for detail=column).
		rows := make(map[int64][]uint64, len(termPos[0]))
		for rowID, pos := range termPos[0] {
			rows[rowID] = pos
		}
		for i := 1; i < len(termPos); i++ {
			for rowID := range rows {
				if _, ok := termPos[i][rowID]; !ok {
					delete(rows, rowID)
				}
			}
		}
		for rowID := range rows {
			docs[rowID] = &fts5PhraseRow{instances: []uint64{0}, tokens: []uint64{0}}
		}
		p.docs = docs
		result := make(map[int64]struct{}, len(docs))
		for rowID := range docs {
			result[rowID] = struct{}{}
		}
		return result, nil
	}
	// Positions per row per term, filtered by the column set.
	type rowTerm struct {
		pos []uint64
	}
	perRow := make(map[int64][]rowTerm)
	for i := range termPos {
		for rowID, pos := range termPos[i] {
			filtered := filterPositionsByCols(pos, p.cols)
			if len(filtered) == 0 {
				continue
			}
			perRow[rowID] = append(perRow[rowID], rowTerm{pos: filtered})
		}
	}
	for rowID, terms := range perRow {
		if len(terms) != len(p.terms) {
			continue
		}
		if len(p.terms) == 1 {
			// Single term: every position is an instance.
			anchors := terms[0].pos
			if p.first {
				anchors = filterFirstPositions(anchors)
			}
			if len(anchors) == 0 {
				continue
			}
			docs[rowID] = &fts5PhraseRow{instances: anchors, tokens: terms[0].pos}
			continue
		}
		var anchors, tokens []uint64
		for _, anchor := range terms[0].pos {
			if p.first && anchor&0xffffffff != 0 {
				continue
			}
			ok := true
			run := []uint64{anchor}
			for j := 1; j < len(p.terms); j++ {
				want := anchor + uint64(j)
				if !containsUint64(terms[j].pos, want) {
					ok = false
					break
				}
				run = append(run, want)
			}
			if ok {
				anchors = append(anchors, anchor)
				tokens = append(tokens, run...)
			}
		}
		if len(anchors) > 0 {
			docs[rowID] = &fts5PhraseRow{instances: anchors, tokens: tokens}
		}
	}
	p.docs = docs
	result := make(map[int64]struct{}, len(docs))
	for rowID := range docs {
		result[rowID] = struct{}{}
	}
	return result, nil
}

func filterPositionsByCols(pos []uint64, cols []int) []uint64 {
	if cols == nil {
		return pos
	}
	if len(cols) == 0 {
		return nil
	}
	var out []uint64
	for _, p := range pos {
		for _, c := range cols {
			if int(p>>32) == c {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func filterFirstPositions(pos []uint64) []uint64 {
	var out []uint64
	for _, p := range pos {
		if p&0xffffffff == 0 {
			out = append(out, p)
		}
	}
	return out
}

func containsUint64(sorted []uint64, v uint64) bool {
	i := sort.Search(len(sorted), func(i int) bool { return sorted[i] >= v })
	return i < len(sorted) && sorted[i] == v
}

func (n *fts5QAnd) eval(ctx context.Context, qe *fts5QueryEval) (map[int64]struct{}, error) {
	l, err := n.left.eval(ctx, qe)
	if err != nil {
		return nil, err
	}
	r, err := n.right.eval(ctx, qe)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]struct{})
	for rowID := range l {
		if _, ok := r[rowID]; ok {
			out[rowID] = struct{}{}
		}
	}
	return out, nil
}

func (n *fts5QOr) eval(ctx context.Context, qe *fts5QueryEval) (map[int64]struct{}, error) {
	l, err := n.left.eval(ctx, qe)
	if err != nil {
		return nil, err
	}
	r, err := n.right.eval(ctx, qe)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]struct{}, len(l)+len(r))
	for rowID := range l {
		out[rowID] = struct{}{}
	}
	for rowID := range r {
		out[rowID] = struct{}{}
	}
	return out, nil
}

func (n *fts5QNot) eval(ctx context.Context, qe *fts5QueryEval) (map[int64]struct{}, error) {
	l, err := n.left.eval(ctx, qe)
	if err != nil {
		return nil, err
	}
	r, err := n.right.eval(ctx, qe)
	if err != nil {
		return nil, err
	}
	for rowID := range r {
		delete(l, rowID)
	}
	return l, nil
}

func (n *fts5QColset) eval(ctx context.Context, qe *fts5QueryEval) (map[int64]struct{}, error) {
	applyColsetToTree(n.child, n.cols)
	return n.child.eval(ctx, qe)
}

// applyColsetToTree intersects cols into every phrase below node.
func applyColsetToTree(node fts5QNode, cols []int) {
	switch v := node.(type) {
	case *fts5QPhrase:
		v.cols = intersectCols(v.cols, cols)
	case *fts5QAnd:
		applyColsetToTree(v.left, cols)
		applyColsetToTree(v.right, cols)
	case *fts5QOr:
		applyColsetToTree(v.left, cols)
		applyColsetToTree(v.right, cols)
	case *fts5QNot:
		applyColsetToTree(v.left, cols)
		applyColsetToTree(v.right, cols)
	case *fts5QColset:
		applyColsetToTree(v.child, intersectCols(v.cols, cols))
	case *fts5QNear:
		for _, ph := range v.phrases {
			ph.cols = intersectCols(ph.cols, cols)
		}
	}
}

func intersectCols(a, b []int) []int {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	out := make([]int, 0)
	for _, x := range a {
		for _, y := range b {
			if x == y {
				out = append(out, x)
				break
			}
		}
	}
	return out
}

func (n *fts5QNear) eval(ctx context.Context, qe *fts5QueryEval) (map[int64]struct{}, error) {
	rowsets := make([]map[int64]struct{}, len(n.phrases))
	anchors := make([][]uint64, len(n.phrases))
	for i, ph := range n.phrases {
		set, err := ph.eval(ctx, qe)
		if err != nil {
			return nil, err
		}
		rowsets[i] = set
	}
	// Union of rowids that appear in every phrase set.
	candidates := make(map[int64]struct{})
	for rowID := range rowsets[0] {
		ok := true
		for i := 1; i < len(rowsets); i++ {
			if _, ok2 := rowsets[i][rowID]; !ok2 {
				ok = false
				break
			}
		}
		if ok {
			candidates[rowID] = struct{}{}
		}
	}
	fullDetail := qe.t.detail == fts5DetailFull
	out := make(map[int64]struct{})
	for rowID := range candidates {
		if !fullDetail {
			out[rowID] = struct{}{}
			continue
		}
		for i, ph := range n.phrases {
			anchors[i] = ph.docs[rowID].instances
		}
		if nearPositionsMatch(anchors, n.phrases, n.near) {
			out[rowID] = struct{}{}
		}
	}
	return out, nil
}

// nearPositionsMatch implements the reference fts5ExprNearIsMatch
// greedy sliding-window: starting from the phrase with the largest
// current position, every phrase must have an anchor position within
// [iMax - nTerm - nNear, iMax]. Positions too old for the window are
// advanced; when a phrase is newer than iMax the window grows and the
// check repeats (mirrors the reference do/while loop).
func nearPositionsMatch(anchors [][]uint64, phrases []*fts5QPhrase, near int) bool {
	k := len(anchors)
	ptr := make([]int, k)
	for i := range anchors {
		if len(anchors[i]) == 0 {
			return false
		}
	}
	iMax := int64(anchors[0][0])
	for {
		ok := true
		for i := 0; i < k; i++ {
			iMin := iMax - int64(len(phrases[i].terms)) - int64(near)
			for ptr[i] < len(anchors[i]) && int64(anchors[i][ptr[i]]) < iMin {
				ptr[i]++
			}
			if ptr[i] >= len(anchors[i]) {
				return false
			}
			if int64(anchors[i][ptr[i]]) > iMax {
				iMax = int64(anchors[i][ptr[i]])
				ok = false
			}
		}
		if ok {
			return true
		}
	}
}

// loadTermPositions returns rowid -> sorted packed positions for one
// stored term (optionally a prefix of the term set).
func (qe *fts5QueryEval) loadTermPositions(ctx context.Context, term string, prefix bool) (map[int64][]uint64, error) {
	if prefix {
		if qe.prefix == nil {
			qe.prefix = make(map[string]map[int64][]uint64)
		}
		if cached, ok := qe.prefix[term]; ok {
			return cached, nil
		}
		merged := make(map[int64]map[uint64]bool)
		err := qe.t.scanIndexTerms(ctx, func(stored string, docs []fts5DocEntry) error {
			if !strings.HasPrefix(stored, term) {
				return nil
			}
			for _, d := range docs {
				set := merged[d.rowid]
				if set == nil {
					set = make(map[uint64]bool)
					merged[d.rowid] = set
				}
				for _, p := range d.poslist {
					set[p] = true
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		out := make(map[int64][]uint64, len(merged))
		for rowID, set := range merged {
			pos := make([]uint64, 0, len(set))
			for p := range set {
				pos = append(pos, p)
			}
			sort.Slice(pos, func(i, j int) bool { return pos[i] < pos[j] })
			out[rowID] = pos
		}
		qe.prefix[term] = out
		return out, nil
	}
	if qe.termDoc == nil {
		qe.termDoc = make(map[string][]fts5DocEntry)
	}
	if cached, ok := qe.termDoc[term]; ok {
		return doclistPositions(cached), nil
	}
	docs, err := qe.t.loadTermIndex(ctx, term)
	if err != nil {
		return nil, err
	}
	qe.termDoc[term] = docs
	return doclistPositions(docs), nil
}

func doclistPositions(docs []fts5DocEntry) map[int64][]uint64 {
	out := make(map[int64][]uint64, len(docs))
	for i := range docs {
		d := &docs[i]
		if len(d.poslist) == 0 {
			// detail=column/none or a live entry with no positions.
			out[d.rowid] = nil
			continue
		}
		pos := append([]uint64(nil), d.poslist...)
		sort.Slice(pos, func(i, j int) bool { return pos[i] < pos[j] })
		out[d.rowid] = pos
	}
	return out
}

// ---- parser ----

type fts5QParser struct {
	lex    *fts5QLexer
	tok    fts5QToken
	cols   []string
	detail string
	tokTok *fts5Tokenizer
	query  *fts5Query
}

func (p *fts5QParser) advance() {
	p.tok = p.lex.next()
}

func (p *fts5QParser) syntaxErr() error {
	text := p.tok.text
	return fmt.Errorf("fts5: syntax error near %q", text)
}

// parseFTS5Query parses a MATCH pattern. iCol is the implicit column
// filter from the SQL MATCH LHS (-1 for the table-name column).
func parseFTS5Query(text string, cols []string, iCol int, tok *fts5Tokenizer, detail string) (*fts5Query, error) {
	if detail == "" {
		detail = fts5DetailFull
	}
	q := &fts5Query{}
	p := &fts5QParser{lex: &fts5QLexer{src: text}, cols: cols, detail: detail, tokTok: tok, query: q}
	p.advance()
	node, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if p.lex.err != nil {
		return nil, p.lex.err
	}
	if p.tok.kind != fts5TokEOF {
		return nil, p.syntaxErr()
	}
	if node == nil {
		return nil, fmt.Errorf("fts5: syntax error near %q", "")
	}
	if iCol >= 0 {
		if detail == fts5DetailNone {
			return nil, fmt.Errorf("fts5: column queries are not supported (detail=none)")
		}
		applyColsetToTree(node, []int{iCol})
	}
	q.root = node
	q.raw = text
	return q, nil
}

// parseExpr parses OR < AND < NOT < exprlist.
func (p *fts5QParser) parseExpr() (fts5QNode, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.tok.kind == fts5TokOR {
		if left == nil {
			return nil, p.syntaxErr()
		}
		p.advance()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		if right == nil {
			return nil, p.syntaxErr()
		}
		left = &fts5QOr{left: left, right: right}
	}
	return left, nil
}

func (p *fts5QParser) parseAnd() (fts5QNode, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.tok.kind == fts5TokAND {
		if left == nil {
			return nil, p.syntaxErr()
		}
		p.advance()
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		if right == nil {
			return nil, p.syntaxErr()
		}
		left = &fts5QAnd{left: left, right: right}
	}
	return left, nil
}

func (p *fts5QParser) parseNot() (fts5QNode, error) {
	left, err := p.parseExprlist()
	if err != nil {
		return nil, err
	}
	for p.tok.kind == fts5TokNOT {
		if left == nil {
			// NOT is strictly infix in the FTS5 grammar (expr NOT expr).
			return nil, p.syntaxErr()
		}
		p.advance()
		right, err := p.parseExprlist()
		if err != nil {
			return nil, err
		}
		if right == nil {
			return nil, p.syntaxErr()
		}
		left = &fts5QNot{left: left, right: right}
	}
	return left, nil
}

func (p *fts5QParser) startsCnearset(k fts5QTokKind) bool {
	switch k {
	case fts5TokString, fts5TokLP, fts5TokCaret, fts5TokMinus, fts5TokLCP:
		return true
	}
	return false
}

func (p *fts5QParser) parseExprlist() (fts5QNode, error) {
	if !p.startsCnearset(p.tok.kind) {
		return nil, nil
	}
	first, err := p.parseCnearset()
	if err != nil {
		return nil, err
	}
	nodes := []fts5QNode{first}
	for p.startsCnearset(p.tok.kind) {
		n, err := p.parseCnearset()
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	if len(nodes) == 1 {
		return nodes[0], nil
	}
	node := nodes[0]
	for _, n := range nodes[1:] {
		node = &fts5QAnd{left: node, right: n}
	}
	return node, nil
}

// parseCnearset parses an optional colset COLON prefix followed by a
// nearset (phrase, caret-phrase, parenthesized expr, or NEAR cluster).
func (p *fts5QParser) parseCnearset() (fts5QNode, error) {
	cols, hasColset, err := p.tryParseColset()
	if err != nil {
		return nil, err
	}
	if hasColset {
		if p.detail == fts5DetailNone {
			return nil, fmt.Errorf("fts5: column queries are not supported (detail=none)")
		}
		if p.tok.kind != fts5TokColon {
			return nil, p.syntaxErr()
		}
		p.advance()
		if p.tok.kind == fts5TokLP {
			p.advance()
			child, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if child == nil {
				return nil, p.syntaxErr()
			}
			if p.tok.kind != fts5TokRP {
				return nil, p.syntaxErr()
			}
			p.advance()
			return &fts5QColset{cols: cols, child: child}, nil
		}
		child, err := p.parseNearset()
		if err != nil {
			return nil, err
		}
		return &fts5QColset{cols: cols, child: child}, nil
	}
	return p.parseNearset()
}

// tryParseColset attempts to parse a column set at the current
// position. A bare STRING is only treated as a colset when followed by
// COLON; MINUS and LCP always start a colset (and column names are
// validated eagerly, like the reference).
func (p *fts5QParser) tryParseColset() ([]int, bool, error) {
	switch p.tok.kind {
	case fts5TokMinus:
		p.advance()
		if p.tok.kind == fts5TokLCP {
			cols, err := p.parseColsetList()
			if err != nil {
				return nil, false, err
			}
			return invertColset(cols, len(p.cols)), true, nil
		}
		if p.tok.kind != fts5TokString {
			return nil, false, p.syntaxErr()
		}
		cols, err := p.resolveColsetName(p.tok.text)
		if err != nil {
			return nil, false, err
		}
		p.advance()
		return invertColset(cols, len(p.cols)), true, nil
	case fts5TokLCP:
		p.advance()
		cols, err := p.parseColsetList()
		if err != nil {
			return nil, false, err
		}
		return cols, true, nil
	case fts5TokString:
		// Peek: STRING COLON only.
		if p.peekIsColon() {
			cols, err := p.resolveColsetName(p.tok.text)
			if err != nil {
				return nil, false, err
			}
			p.advance()
			return cols, true, nil
		}
	}
	return nil, false, nil
}

func (p *fts5QParser) peekIsColon() bool {
	savedLex := *p.lex
	savedTok := p.tok
	p.advance()
	isColon := p.tok.kind == fts5TokColon
	p.lex = &savedLex
	p.tok = savedTok
	return isColon
}

func (p *fts5QParser) parseColsetList() ([]int, error) {
	var cols []int
	for {
		if p.tok.kind != fts5TokString {
			return nil, p.syntaxErr()
		}
		c, err := p.resolveColsetName(p.tok.text)
		if err != nil {
			return nil, err
		}
		cols = append(cols, c...)
		p.advance()
		if p.tok.kind != fts5TokString {
			break
		}
	}
	if p.tok.kind != fts5TokRCP {
		return nil, p.syntaxErr()
	}
	p.advance()
	return dedupeCols(cols), nil
}

func (p *fts5QParser) resolveColsetName(raw string) ([]int, error) {
	name := fts5Dequote(raw)
	for i, c := range p.cols {
		if strings.EqualFold(c, name) {
			return []int{i}, nil
		}
	}
	return nil, fmt.Errorf("no such column: %s", name)
}

func invertColset(cols []int, nCol int) []int {
	in := make(map[int]bool, len(cols))
	for _, c := range cols {
		in[c] = true
	}
	out := make([]int, 0)
	for i := 0; i < nCol; i++ {
		if !in[i] {
			out = append(out, i)
		}
	}
	return out
}

func dedupeCols(cols []int) []int {
	seen := make(map[int]bool)
	var out []int
	for _, c := range cols {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// parseNearset parses a parenthesized expression, a phrase, a caret-phrase,
// or NEAR(...).
func (p *fts5QParser) parseNearset() (fts5QNode, error) {
	if p.tok.kind == fts5TokLP {
		p.advance()
		child, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if child == nil {
			return nil, p.syntaxErr()
		}
		if p.tok.kind != fts5TokRP {
			return nil, p.syntaxErr()
		}
		p.advance()
		return child, nil
	}
	if p.tok.kind == fts5TokCaret {
		p.advance()
		ph, err := p.parsePhrase()
		if err != nil {
			return nil, err
		}
		if ph != nil {
			ph.first = true
			p.query.phrases = append(p.query.phrases, ph)
		}
		return ph, nil
	}
	if p.tok.kind == fts5TokString && p.peekIsLP() {
		name := fts5Dequote(p.tok.text)
		if name != "NEAR" {
			return nil, fmt.Errorf("fts5: syntax error near %q", name)
		}
		p.advance() // NEAR
		p.advance() // (
		near := &fts5QNear{near: 10}
		for {
			ph, err := p.parsePhrase()
			if err != nil {
				return nil, err
			}
			if ph == nil || len(ph.terms) == 0 {
				return nil, p.syntaxErr()
			}
			near.phrases = append(near.phrases, ph)
			if p.tok.kind == fts5TokComma {
				p.advance()
				if p.tok.kind != fts5TokString {
					return nil, p.syntaxErr()
				}
				d := fts5Dequote(p.tok.text)
				if !allDigits(d) {
					return nil, fmt.Errorf("expected integer, got %q", d)
				}
				n := 0
				for i := 0; i < len(d); i++ {
					if n < 214748363 {
						n = n*10 + int(d[i]-'0')
					}
				}
				near.near = n
				p.advance()
				break
			}
			if p.tok.kind != fts5TokString {
				break
			}
		}
		if p.tok.kind != fts5TokRP {
			return nil, p.syntaxErr()
		}
		p.advance()
		// NEAR member phrases take part in bm25 ranking and the
		// auxiliary functions, so register them like ordinary phrases.
		p.query.phrases = append(p.query.phrases, near.phrases...)
		return near, nil
	}
	ph, err := p.parsePhrase()
	if err != nil {
		return nil, err
	}
	if ph != nil {
		p.query.phrases = append(p.query.phrases, ph)
	}
	return ph, nil
}

func (p *fts5QParser) peekIsLP() bool {
	savedLex := *p.lex
	savedTok := p.tok
	p.advance()
	isLP := p.tok.kind == fts5TokLP
	p.lex = &savedLex
	p.tok = savedTok
	return isLP
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parsePhrase parses STRING star_opt (PLUS STRING star_opt)*. Every
// STRING is tokenized; the resulting tokens become phrase terms, with
// per-term prefix flags for any trailing '*'.
func (p *fts5QParser) parsePhrase() (*fts5QPhrase, error) {
	if p.tok.kind != fts5TokString {
		return nil, p.syntaxErr()
	}
	ph := &fts5QPhrase{}
	for {
		text := fts5Dequote(p.tok.text)
		p.advance()
		star := false
		if p.tok.kind == fts5TokStar {
			star = true
			p.advance()
		}
		toks := p.tokTok.tokenize(text, 0)
		for i, tk := range toks {
			ph.terms = append(ph.terms, tk.text)
			ph.prefixes = append(ph.prefixes, star && i == len(toks)-1)
		}
		if p.tok.kind != fts5TokPlus {
			break
		}
		p.advance()
		if p.tok.kind != fts5TokString {
			return nil, p.syntaxErr()
		}
	}
	return ph, nil
}

// ---- FTSMatchState (shared with the executor for auxiliary functions) ----

// FTSMatchToken is one token of re-tokenized text, with byte offsets
// into the source, used by highlight/snippet.
type FTSMatchToken struct {
	Text  string
	Col   int
	Pos   int
	Start int
	End   int
}

// FTSMatchDoc carries the per-row match data for one query result row.
type FTSMatchDoc struct {
	RowID   int64
	Phrases [][]uint64 // per phrase: instance anchor positions (packed col<<32|pos)
	D       int        // total token count of the row
}

// FTSMatchState is the shared per-statement FTS5 MATCH state. The driver
// allocates one per MATCH scan, registers it in EvalContext.MatchFTS
// under the analyzer source index, and the executor's auxiliary
// functions (bm25/highlight/snippet) and residual MATCH predicates read
// it. RowID is the rowid of the row most recently emitted by the owning
// scan.
type FTSMatchState struct {
	TableName  string
	TableIndex int
	Query      string
	Cols       []string
	Detail     string
	RowID      int64

	nRow    int64
	avgdl   float64
	nHit    []int
	Docs    map[int64]*FTSMatchDoc
	phrases []*fts5QPhrase
	legacy  bool

	tok *fts5Tokenizer
	t   *FTS5Table

	// sets caches rowid sets of residual MATCH patterns (keyed by the
	// pattern text plus column filter).
	sets map[string]map[int64]struct{}
}

// Tokenize splits text with the table's tokenizer, returning tokens
// with byte offsets.
func (s *FTSMatchState) Tokenize(text string, col int) []FTSMatchToken {
	toks := s.tok.tokenize(text, col)
	out := make([]FTSMatchToken, len(toks))
	for i := range toks {
		out[i] = FTSMatchToken{Text: toks[i].text, Col: toks[i].col, Pos: toks[i].pos, Start: toks[i].start, End: toks[i].end}
	}
	return out
}

// Bm25 computes the BM25 score for rowID with per-column weights (nil
// means weight 1.0 for every column), mirroring fts5Bm25Function.
func (s *FTSMatchState) Bm25(rowID int64, weights []float64) float64 {
	if s.nRow <= 0 || s.avgdl <= 0 {
		// -0.0 as a literal constant folds to +0.0 in Go; Copysign
		// preserves the reference's negative zero.
		return math.Copysign(0, -1)
	}
	doc := s.Docs[rowID]
	if doc == nil {
		// No instances for this row (no MATCH query, or the row is not
		// part of the result set): the reference sums zero frequencies,
		// yielding -0.0.
		return math.Copysign(0, -1)
	}
	const k1 = 1.2
	const b = 0.75
	score := 0.0
	D := float64(doc.D)
	for i := 0; i < len(s.phrases) && i < len(s.nHit); i++ {
		var freq float64
		if i < len(doc.Phrases) {
			for _, inst := range doc.Phrases[i] {
				col := int(inst >> 32)
				w := 1.0
				if col < len(weights) {
					w = weights[col]
				}
				freq += w
			}
		}
		idf := math.Log((float64(s.nRow) - float64(s.nHit[i]) + 0.5) / (float64(s.nHit[i]) + 0.5))
		if idf <= 0 {
			idf = 1e-6
		}
		score += idf * (freq * (k1 + 1.0)) / (freq + k1*(1-b+b*D/s.avgdl))
	}
	// -score preserves the reference's negative zero for empty rows.
	return -score
}

// Match returns the match data for a row, or nil.
func (s *FTSMatchState) Match(rowID int64) *FTSMatchDoc {
	return s.Docs[rowID]
}

// MatchSet returns the rowid set for a residual MATCH pattern (a second
// MATCH term evaluated per row by the executor), parsing and evaluating
// lazily and caching the result. iCol is the implicit column filter from
// the MATCH left-hand side (-1 for the table-name column).
func (s *FTSMatchState) MatchSet(ctx context.Context, pattern string, iCol int) (map[int64]struct{}, error) {
	key := pattern
	if iCol >= 0 {
		key = fmt.Sprintf("%d:%s", iCol, pattern)
	}
	if s.sets == nil {
		s.sets = make(map[string]map[int64]struct{})
	}
	if set, ok := s.sets[key]; ok {
		return set, nil
	}
	if s.legacy && len(s.sets) != 0 {
		return nil, fmt.Errorf("unable to use function MATCH in the requested context")
	}
	q, err := parseFTS5Query(pattern, s.Cols, iCol, s.tok, s.Detail)
	if err != nil {
		return nil, err
	}
	qe := &fts5QueryEval{t: s.t, tok: s.tok}
	set, err := q.root.eval(ctx, qe)
	if err != nil {
		return nil, err
	}
	s.sets[key] = set
	return set, nil
}

// fts5MatchSpan is one coalesced phrase instance span in a column:
// start/end are inclusive token positions.
type fts5MatchSpan struct {
	start, end int
}

// rowSpans returns the coalesced phrase instance spans of rowID within
// column col (sorted by start). Spans overlap or touch when any phrase
// instance overlaps, mirroring fts5CInstIterNext.
func (s *FTSMatchState) rowSpans(rowID int64, col int) []fts5MatchSpan {
	doc := s.Docs[rowID]
	if doc == nil {
		return nil
	}
	type inst struct {
		start, end int
	}
	var ins []inst
	for pi, phrase := range s.phrases {
		size := len(phrase.terms)
		if size == 0 {
			size = 1
		}
		if pi >= len(doc.Phrases) {
			continue
		}
		for _, anchor := range doc.Phrases[pi] {
			c := int(anchor >> 32)
			if c != col {
				continue
			}
			p := int(anchor & 0xffffffff)
			ins = append(ins, inst{start: p, end: p + size - 1})
		}
	}
	if len(ins) == 0 {
		return nil
	}
	sort.Slice(ins, func(i, j int) bool {
		if ins[i].start != ins[j].start {
			return ins[i].start < ins[j].start
		}
		return ins[i].end < ins[j].end
	})
	var out []fts5MatchSpan
	cur := fts5MatchSpan{start: ins[0].start, end: ins[0].end}
	for _, in := range ins[1:] {
		if in.start <= cur.end {
			if in.end > cur.end {
				cur.end = in.end
			}
			continue
		}
		out = append(out, cur)
		cur = fts5MatchSpan{start: in.start, end: in.end}
	}
	return append(out, cur)
}

// rowText returns the stored content of one column of rowID.
func (s *FTSMatchState) rowText(ctx context.Context, rowID int64, col int) (string, bool, error) {
	if s.t == nil || col < 0 || col >= len(s.Cols) {
		return "", false, nil
	}
	s.t.mu.Lock()
	contentMode := s.t.content
	store := s.t.store
	name := s.t.name
	s.t.mu.Unlock()
	if store == nil {
		return "", false, nil
	}
	if contentMode == fts5ContentExternal {
		vals, found, err := s.t.readExternalRow(ctx, store.ReadHandle(), rowID)
		if err != nil || !found {
			return "", false, err
		}
		if col < len(vals) && vals[col].Kind != format.ValueNull {
			return fts5ValueText(vals[col]), true, nil
		}
		return "", true, nil
	}
	if contentMode != fts5ContentNormal && contentMode != fts5ContentUnindexed {
		return "", false, nil
	}
	root, ok := store.ShadowRoot(name + "_content")
	if !ok {
		return "", false, nil
	}
	rec, found, err := readFTS5ContentRow(ctx, store.ReadHandle(), root, rowID)
	if err != nil || !found {
		return "", false, err
	}
	if 1+col < len(rec) && rec[1+col].Kind == format.ValueText {
		return string(rec[1+col].Bytes), true, nil
	}
	return "", true, nil
}

// Highlight renders the text of column col of rowID with matched phrase
// spans wrapped in open/close, mirroring fts5HighlightFunction. An
// out-of-range column returns "" like the reference.
func (s *FTSMatchState) Highlight(ctx context.Context, rowID int64, col int, open, closeText string) (string, error) {
	text, ok, err := s.rowText(ctx, rowID, col)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	spans := s.rowSpans(rowID, col)
	if len(spans) == 0 {
		return text, nil
	}
	tokens := s.tok.tokenize(text, col)
	var sb strings.Builder
	si := 0
	prevEnd := 0
	for _, tok := range tokens {
		for si < len(spans) && tok.pos > spans[si].end {
			si++
		}
		if si < len(spans) && tok.pos >= spans[si].start && tok.pos <= spans[si].end {
			if tok.pos == spans[si].start {
				sb.WriteString(text[prevEnd:tok.start])
				sb.WriteString(open)
				sb.WriteString(text[tok.start:tok.end])
			} else {
				sb.WriteString(text[prevEnd:tok.end])
			}
			prevEnd = tok.end
			if tok.pos == spans[si].end {
				sb.WriteString(closeText)
				si++
			}
		} else {
			sb.WriteString(text[prevEnd:tok.end])
			prevEnd = tok.end
		}
	}
	sb.WriteString(text[prevEnd:])
	return sb.String(), nil
}

// fts5SnippetScore mirrors fts5SnippetScore: score a window of nToken
// tokens starting at iPos in column iCol, returning the score and the
// adjusted window start.
func (s *FTSMatchState) fts5SnippetScore(rowID int64, col, iPos, nToken int) (int, int) {
	doc := s.Docs[rowID]
	if doc == nil {
		return 0, iPos
	}
	iEnd := iPos + nToken
	seen := make(map[int]bool)
	score := 0
	iFirst := -1
	iLast := 0
	for pi, phrase := range s.phrases {
		size := len(phrase.terms)
		if size == 0 {
			size = 1
		}
		if pi >= len(doc.Phrases) {
			continue
		}
		for _, anchor := range doc.Phrases[pi] {
			if int(anchor>>32) != col {
				continue
			}
			off := int(anchor & 0xffffffff)
			if off >= iPos && off < iEnd {
				if seen[pi] {
					score++
				} else {
					score += 1000
					seen[pi] = true
				}
				if iFirst < 0 {
					iFirst = off
				}
				if off+size > iLast {
					iLast = off + size
				}
			}
		}
	}
	iAdj := iPos
	if iFirst >= 0 {
		iAdj = iFirst - (nToken-(iLast-iFirst))/2
	}
	return score, iAdj
}

// sentenceStarts returns the token positions that begin a sentence:
// position 0 plus any token whose preceding non-whitespace character is
// '.' or ':' (mirrors fts5SentenceFinderCb).
func sentenceStarts(text string, tokens []fts5Token) []int {
	var out []int
	for _, tok := range tokens {
		if tok.pos == 0 {
			out = append(out, 0)
			continue
		}
		i := tok.start - 1
		for i >= 0 {
			c := text[i]
			if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
				break
			}
			i--
		}
		if i >= 0 && (text[i] == '.' || text[i] == ':') {
			out = append(out, tok.pos)
		}
	}
	return out
}

// Snippet renders a window of column col (or the best column when col <
// 0) around the matched phrases of rowID, mirroring fts5SnippetFunction
// including the sentence-start bonus and ellipsis handling.
func (s *FTSMatchState) Snippet(ctx context.Context, rowID int64, col int, open, closeText, ellipsis string, nToken int) (string, error) {
	if nToken < 0 {
		nToken = 0
	}
	if nToken > 64 {
		nToken = 64
	}
	nCol := len(s.Cols)
	iBestCol := col
	if iBestCol < 0 || iBestCol >= nCol {
		iBestCol = 0
	}
	// No MATCH query: the reference returns the whole column text.
	if len(s.phrases) == 0 {
		text, ok, err := s.rowText(ctx, rowID, iBestCol)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", nil
		}
		return text, nil
	}
	bestScore := -1
	bestStart := 0
	bestCol := iBestCol
	bestSize := 0
	doc := s.Docs[rowID]
	for c := 0; c < nCol; c++ {
		if col >= 0 && col != c {
			continue
		}
		text, ok, err := s.rowText(ctx, rowID, c)
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		tokens := s.tok.tokenize(text, c)
		nDocsize := len(tokens)
		starts := sentenceStarts(text, tokens)
		// Score a window around every instance in this column, plus each
		// sentence start, exactly like the reference.
		var candidates []int
		if doc != nil {
			for pi := range s.phrases {
				if pi >= len(doc.Phrases) {
					continue
				}
				for _, anchor := range doc.Phrases[pi] {
					if int(anchor>>32) == c {
						candidates = append(candidates, int(anchor&0xffffffff))
					}
				}
			}
		}
		sort.Ints(candidates)
		for _, io := range candidates {
			if io > nDocsize {
				continue
			}
			score, iAdj := s.fts5SnippetScore(rowID, c, io, nToken)
			if score > bestScore {
				bestScore = score
				bestCol = c
				bestStart = iAdj
				bestSize = nDocsize
			}
			if len(starts) > 0 && nDocsize > nToken {
				jj := 0
				for jj < len(starts)-1 && starts[jj+1] <= io {
					jj++
				}
				if starts[jj] < io {
					score2, _ := s.fts5SnippetScore(rowID, c, starts[jj], nToken)
					if starts[jj] == 0 {
						score2 += 120
					} else {
						score2 += 100
					}
					if score2 > bestScore {
						bestScore = score2
						bestCol = c
						bestStart = starts[jj]
						bestSize = nDocsize
					}
				}
			}
		}
	}
	text, ok, err := s.rowText(ctx, rowID, bestCol)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	tokens := s.tok.tokenize(text, bestCol)
	if bestSize == 0 {
		bestSize = len(tokens)
	}
	if bestStart < 0 || bestStart > bestSize {
		bestStart = 0
	}
	rangeEnd := bestStart + nToken - 1
	var sb strings.Builder
	if bestStart > 0 {
		sb.WriteString(ellipsis)
	}
	spans := s.rowSpans(rowID, bestCol)
	si := 0
	prevEnd := 0
	inRange := false
	for _, tok := range tokens {
		if tok.pos < bestStart {
			continue
		}
		if tok.pos > rangeEnd {
			break
		}
		if !inRange {
			inRange = true
			if bestStart > 0 {
				prevEnd = tok.start
			}
		}
		for si < len(spans) && tok.pos > spans[si].end {
			si++
		}
		if si < len(spans) && tok.pos >= spans[si].start && tok.pos <= spans[si].end {
			if tok.pos == spans[si].start {
				sb.WriteString(text[prevEnd:tok.start])
				sb.WriteString(open)
				sb.WriteString(text[tok.start:tok.end])
			} else {
				sb.WriteString(text[prevEnd:tok.end])
			}
			prevEnd = tok.end
			if tok.pos == spans[si].end {
				sb.WriteString(closeText)
				si++
			}
		} else {
			sb.WriteString(text[prevEnd:tok.end])
			prevEnd = tok.end
		}
	}
	if inRange && prevEnd < len(text) && rangeEnd >= bestSize-1 {
		sb.WriteString(text[prevEnd:])
	} else if rangeEnd < bestSize-1 {
		sb.WriteString(ellipsis)
	}
	return sb.String(), nil
}

// ---- query eval helpers ----

// loadAverages fills nRow and avgdl from the _data averages record.
// Callers must hold t.mu.
func (t *FTS5Table) loadAverages(ctx context.Context, s *FTSMatchState) error {
	root, ok := t.store.ShadowRoot(t.name + "_data")
	if !ok {
		return fmt.Errorf("vtab: fts5 %q: %s_data shadow table not found", t.name, t.name)
	}
	blob, found, err := readFTS5ShadowRow(ctx, t.store.ReadHandle(), root, fts5AveragesRowid)
	if err != nil {
		return err
	}
	if found && len(blob) > 0 {
		nDoc, n := fts5GetVarint(blob)
		total := uint64(0)
		for i := n; i < len(blob); {
			v, k := fts5GetVarint(blob[i:])
			i += k
			total += v
		}
		s.nRow = int64(nDoc)
		if nDoc > 0 {
			s.avgdl = float64(total) / float64(nDoc)
		}
	}
	return nil
}

// newFTSMatchStateEmpty builds the per-statement MATCH state of a plain
// (non-MATCH) scan: no phrases and no query. The auxiliary functions
// then behave like the reference without a MATCH predicate (bm25()
// scores 0, highlight()/snippet() return the stored text unchanged)
// while the rank hidden column stays NULL because Query is empty.
// Callers must hold t.mu.
func (t *FTS5Table) newFTSMatchStateEmpty(ctx context.Context) (*FTSMatchState, error) {
	s := &FTSMatchState{
		TableName: t.name,
		Cols:      append([]string(nil), t.cols...),
		Detail:    t.detail,
		tok:       newFTS5Tokenizer(t.tokenizer),
		t:         t,
		Docs:      make(map[int64]*FTSMatchDoc),
	}
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return nil, err
	}
	if err := t.loadAverages(ctx, s); err != nil {
		return nil, err
	}
	return s, nil
}

// evalMatchQuery parses and evaluates a MATCH pattern against the table,
// returning the parsed query, the final rowid set and the per-phrase
// doclists. iCol is the implicit column filter (-1 for none).
func (t *FTS5Table) evalMatchQuery(ctx context.Context, pattern string, iCol int) (*fts5Query, map[int64]struct{}, error) {
	t.mu.Lock()
	tokenizerSpec := t.tokenizer
	cols := append([]string(nil), t.cols...)
	detail := t.detail
	t.mu.Unlock()
	tok := newFTS5Tokenizer(tokenizerSpec)
	q, err := parseFTS5Query(pattern, cols, iCol, tok, detail)
	if err != nil {
		return nil, nil, err
	}
	qe := &fts5QueryEval{t: t, tok: tok}
	set, err := q.root.eval(ctx, qe)
	if err != nil {
		return nil, nil, err
	}
	q.rows = set
	return q, set, nil
}

// newFTSMatchState evaluates pattern (already parsed) and builds the
// shared per-statement match state.
func (t *FTS5Table) newFTSMatchState(ctx context.Context, q *fts5Query) (*FTSMatchState, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tok := newFTS5Tokenizer(t.tokenizer)
	s := &FTSMatchState{
		TableName: t.name,
		Cols:      append([]string(nil), t.cols...),
		Detail:    t.detail,
		Query:     q.raw,
		phrases:   q.phrases,
		legacy:    t.legacy,
		tok:       tok,
		t:         t,
		Docs:      make(map[int64]*FTSMatchDoc),
	}
	s.nHit = make([]int, len(q.phrases))
	for i, ph := range q.phrases {
		s.nHit[i] = len(ph.docs)
	}
	// Averages record: varint nDoc then per-column token totals.
	if err := t.ensureLoadedLocked(ctx); err != nil {
		return nil, err
	}
	if err := t.loadAverages(ctx, s); err != nil {
		return nil, err
	}
	// Per-row doc sizes from the docsize table.
	docRoot := int64(0)
	if t.columnsize {
		if r, ok := t.store.ShadowRoot(t.name + "_docsize"); ok {
			docRoot = r
		}
	}
	for rowID := range q.rows {
		doc := &FTSMatchDoc{RowID: rowID, Phrases: make([][]uint64, len(q.phrases))}
		for i, ph := range q.phrases {
			if pr, ok := ph.docs[rowID]; ok {
				doc.Phrases[i] = pr.instances
			}
		}
		if docRoot != 0 {
			if sz, found, err := readFTS5ShadowRow(ctx, t.store.ReadHandle(), docRoot, rowID); err == nil && found {
				i := 0
				for i < len(sz) {
					v, k := fts5GetVarint(sz[i:])
					i += k
					doc.D += int(v)
				}
			}
		}
		s.Docs[rowID] = doc
	}
	return s, nil
}

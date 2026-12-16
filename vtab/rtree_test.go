package vtab

import (
	"math"
	"testing"
)

// TestRTreeValueRounding verifies the directed float32 rounding that
// SQLite's rtreeValueDown/rtreeValueUp apply to stored coordinates.
func TestRTreeValueRounding(t *testing.T) {
	cases := []struct {
		in       float64
		wantDown float32
		wantUp   float32
	}{
		{0.1, 0.099999986588954926, 0.10000000149011612},
		{0.0, 0.0, 0.0},
		{1.0, 1.0, 1.0},
		{-0.1, -0.10000000149011612, -0.099999986588954926},
		// float32(0.3) lands above 0.3, so the down value is nudged toward
		// zero and the up value stays at float32(0.3).
		{0.3, 0.2999999523162842, 0.30000001192092896},
		// Values too small for float32 collapse to 0 (SQLite's formula
		// multiplies by 1.00000001, which still underflows).
		{1e-50, 0.0, 0.0},
		// Values above float32 range overflow to +Inf in both directions.
		{float64(math.MaxFloat32) * 2, float32(math.Inf(1)), float32(math.Inf(1))},
	}
	for _, c := range cases {
		if got := rtValueDown(c.in); got != c.wantDown {
			t.Errorf("rtValueDown(%v) = %v, want %v", c.in, got, c.wantDown)
		}
		if got := rtValueUp(c.in); got != c.wantUp {
			t.Errorf("rtValueUp(%v) = %v, want %v", c.in, got, c.wantUp)
		}
	}
	// The lower bound must never exceed the input and the upper bound
	// must never fall below it (SQLite's guarantee).
	if got := float64(rtValueDown(0.1)); got > 0.1 {
		t.Errorf("rtValueDown(0.1) = %v exceeds input", got)
	}
	if got := float64(rtValueUp(0.1)); got < 0.1 {
		t.Errorf("rtValueUp(0.1) = %v below input", got)
	}
}

// TestRTreeNodeBlobRoundTrip verifies encode/decode of the node blob
// format: [0:2] depth, [2:4] cell count, then per-cell 8-byte big-endian
// key and 2*dims 4-byte big-endian float32 coordinates, zero-padded.
func TestRTreeNodeBlobRoundTrip(t *testing.T) {
	m := new(RTreeModule)
	tbl, err := m.Create([]string{"boxes", "id", "x1", "x2", "y1", "y2"})
	if err != nil {
		t.Fatal(err)
	}
	rt := tbl.(*RTreeTable)
	rt.setNodeSize(4096)

	n := &rtNode{nodeno: 1, height: 1, cells: []rtCell{
		{key: 2, coord: []float32{0.099999986588954926, 10.10000000149011612, -1.25, 3.75}},
		{key: 7, coord: []float32{5, 6, -0.1, 0.3}},
	}}
	blob := rt.encodeNodeBlob(n)
	if len(blob) != rt.nodeSize {
		t.Fatalf("blob length = %d, want %d", len(blob), rt.nodeSize)
	}
	dec, err := rt.decodeNodeBlob(blob)
	if err != nil {
		t.Fatal(err)
	}
	if dec.height != 1 || len(dec.cells) != 2 {
		t.Fatalf("decoded height/cells = %d/%d, want 1/2", dec.height, len(dec.cells))
	}
	for i, c := range n.cells {
		if dec.cells[i].key != c.key {
			t.Errorf("cell %d key = %d, want %d", i, dec.cells[i].key, c.key)
		}
		for j := range c.coord {
			if dec.cells[i].coord[j] != c.coord[j] {
				t.Errorf("cell %d coord %d = %v, want %v", i, j, dec.cells[i].coord[j], c.coord[j])
			}
		}
	}

	// Empty node (the initial root written by InitShadow).
	empty := rt.encodeNodeBlob(&rtNode{nodeno: 1, height: 0})
	dec2, err := rt.decodeNodeBlob(empty)
	if err != nil {
		t.Fatal(err)
	}
	if dec2.height != 0 || len(dec2.cells) != 0 {
		t.Fatalf("empty node decoded as height=%d cells=%d", dec2.height, len(dec2.cells))
	}

	// Undersized blobs are rejected.
	if _, err := rt.decodeNodeBlob([]byte{0, 1, 2}); err == nil {
		t.Error("undersized blob accepted")
	}
}

// TestRTreeQuadraticSplit verifies that a full node splits into two
// groups covering the same cells.
func TestRTreeQuadraticSplit(t *testing.T) {
	all := []rtCell{
		{key: 1, coord: []float32{0, 1, 0, 1}},
		{key: 2, coord: []float32{2, 3, 2, 3}},
		{key: 3, coord: []float32{10, 11, 10, 11}},
		{key: 4, coord: []float32{12, 13, 12, 13}},
	}
	left, right := quadraticSplit(all, 2, 1)
	if len(left)+len(right) != len(all) {
		t.Fatalf("split lost cells: %d+%d != %d", len(left), len(right), len(all))
	}
	seen := make(map[int64]bool)
	for _, c := range left {
		seen[c.key] = true
	}
	for _, c := range right {
		seen[c.key] = true
	}
	for _, c := range all {
		if !seen[c.key] {
			t.Errorf("cell %d missing after split", c.key)
		}
	}
	// Both halves are non-empty.
	if len(left) == 0 || len(right) == 0 {
		t.Fatalf("degenerate split: left=%d right=%d", len(left), len(right))
	}
}

// TestRTreeColumnValidation verifies the module rejects invalid column
// layouts like SQLite's rtreeInit.
func TestRTreeColumnValidation(t *testing.T) {
	m := new(RTreeModule)
	if _, err := m.Create([]string{"bad", "id", "x1"}); err == nil {
		t.Error("2-coordinate rtree accepted")
	}
	if _, err := m.Create([]string{"bad", "id"}); err == nil {
		t.Error("id-only rtree accepted")
	}
	// Odd number of coordinate columns is rejected.
	if _, err := m.Create([]string{"bad", "id", "x1", "x2", "y1"}); err == nil {
		t.Error("odd coordinate count accepted")
	}
}

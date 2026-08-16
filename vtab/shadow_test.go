package vtab

import (
	"testing"
)

func TestFTSShadowTables(t *testing.T) {
	m := new(FTS5Module)
	tbl, err := m.Create([]string{"docs", "title", "body"})
	if err != nil {
		t.Fatal(err)
	}
	so, ok := tbl.(ShadowOwner)
	if !ok {
		t.Fatalf("FTSTable does not implement ShadowOwner")
	}
	got := so.ShadowTables()
	want := []string{"docs_data", "docs_idx", "docs_content", "docs_docsize", "docs_config"}
	if len(got) != len(want) {
		t.Fatalf("ShadowTables() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ShadowTables()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestRTreeShadowTables(t *testing.T) {
	m := new(RTreeModule)
	tbl, err := m.Create([]string{"boxes", "id", "x1", "x2", "y1", "y2"})
	if err != nil {
		t.Fatal(err)
	}
	so, ok := tbl.(ShadowOwner)
	if !ok {
		t.Fatalf("RTreeTable does not implement ShadowOwner")
	}
	got := so.ShadowTables()
	want := []string{"boxes_node", "boxes_rowid", "boxes_parent"}
	if len(got) != len(want) {
		t.Fatalf("ShadowTables() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ShadowTables()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

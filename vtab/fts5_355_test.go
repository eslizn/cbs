package vtab

import (
	"strings"
	"testing"

	"github.com/eslizn/cbs/engine/format"
)

func TestFTS5_ContentlessDeleteAndSecureDeleteErrors(t *testing.T) {
	mod := &FTS5Module{}

	// Invalid contentless_delete value.
	if _, err := mod.Create([]string{"x", "content=''", "contentless_delete=2"}); err == nil {
		t.Fatalf("expected error for contentless_delete=2")
	}
	// contentless_delete=1 without content=''.
	if _, err := mod.Create([]string{"x", "contentless_delete=1"}); err == nil {
		t.Fatalf("expected error for contentless_delete=1 without content=''")
	}
	// Valid contentless_delete=1 table.
	tblRaw, err := mod.Create([]string{"x", "content=''", "contentless_delete=1"})
	if err != nil {
		t.Fatalf("Create contentless_delete=1: %v", err)
	}
	tbl := tblRaw.(*FTS5Table)
	// ShadowDDL includes origin column in _docsize.
	ddls := strings.Join(tbl.ShadowDDL(), "\n")
	if !strings.Contains(ddls, "origin INTEGER") {
		t.Fatalf("expected origin INTEGER in contentless_delete=1 ShadowDDL, got: %s", ddls)
	}
	// secure-delete rejected on contentless_delete=1.
	if err := tbl.secureDeleteLocked([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("secure-delete")},
		{Kind: format.ValueInt, Int: 1},
	}); err == nil || !strings.Contains(err.Error(), "contentless_delete=1") {
		t.Fatalf("expected contentless_delete=1 secure-delete error, got: %v", err)
	}

	// Normal FTS5 table: cover all secureDeleteLocked validation branches.
	normRaw, err := mod.Create([]string{"x"})
	if err != nil {
		t.Fatalf("Create normal fts5: %v", err)
	}
	norm := normRaw.(*FTS5Table)
	// Missing argument.
	if err := norm.secureDeleteLocked([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("secure-delete")},
	}); err == nil {
		t.Fatalf("expected error for missing secure-delete value")
	}
	// Text "1" and "0" valid.
	if err := norm.secureDeleteLocked([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("secure-delete")},
		{Kind: format.ValueText, Bytes: []byte("1")},
	}); err != nil || !norm.secureDelete {
		t.Fatalf("text '1' failed: err=%v secureDelete=%v", err, norm.secureDelete)
	}
	if err := norm.secureDeleteLocked([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("secure-delete")},
		{Kind: format.ValueText, Bytes: []byte("0")},
	}); err != nil || norm.secureDelete {
		t.Fatalf("text '0' failed: err=%v secureDelete=%v", err, norm.secureDelete)
	}
	// Invalid text.
	if err := norm.secureDeleteLocked([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("secure-delete")},
		{Kind: format.ValueText, Bytes: []byte("abc")},
	}); err == nil {
		t.Fatalf("expected error for non-integer text")
	}
	// Invalid kind (NULL).
	if err := norm.secureDeleteLocked([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("secure-delete")},
		{Kind: format.ValueNull},
	}); err == nil {
		t.Fatalf("expected error for NULL value")
	}
	// Out-of-range integer.
	if err := norm.secureDeleteLocked([]format.Value{
		{Kind: format.ValueText, Bytes: []byte("secure-delete")},
		{Kind: format.ValueInt, Int: 2},
	}); err == nil {
		t.Fatalf("expected error for out-of-range integer")
	}
}

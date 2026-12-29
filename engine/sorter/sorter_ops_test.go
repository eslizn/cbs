package sorter_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/sorter"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/vfs"
	osvfs "github.com/eslizn/cbs/vfs/os"
)

func vInt(i int64) format.Value   { return format.Value{Kind: format.ValueInt, Int: i} }
func vText(s string) format.Value { return format.Value{Kind: format.ValueText, Bytes: []byte(s)} }

// newSorterTx opens a write transaction on a fresh WAL-backed pager.
func newSorterTx(t *testing.T) *pager.Tx {
	t.Helper()
	dir := t.TempDir()
	v := osvfs.New(dir)
	ctx := context.Background()
	dbPath := filepath.Join(dir, "main.db")
	df, err := v.Open(ctx, dbPath, vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { df.Close() })
	// Give the pager a non-empty file so Allocate can grow it.
	page := make([]byte, 4096)
	for i := 0; i < 4; i++ {
		if _, err := df.WriteAt(ctx, page, int64(i)*4096); err != nil {
			t.Fatal(err)
		}
	}
	walPath := filepath.Join(dir, "main.db-wal")
	wf, err := v.Open(ctx, walPath, vfs.OpenReadWrite|vfs.OpenCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { wf.Close() })
	w, err := wal.Open(ctx, wf, 4096)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	p, err := pager.NewWithWAL(df, 4096, 0, pager.WriteOpts{WAL: w})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close(ctx) })
	tx, err := p.Begin(ctx, pager.TxWrite)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	return tx
}

func collectSorter(t *testing.T, s *sorter.Sorter, entries []sorter.Entry) []sorter.Entry {
	t.Helper()
	ctx := context.Background()
	for _, e := range entries {
		if err := s.Insert(ctx, e); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}
	if err := s.Sort(ctx); err != nil {
		t.Fatalf("Sort: %v", err)
	}
	var got []sorter.Entry
	for {
		next, err := s.Next(ctx)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if next == nil {
			break
		}
		got = append(got, *next)
	}
	return got
}

func TestSorter_InMemorySingleRun(t *testing.T) {
	s := sorter.New(newSorterTx(t), 4096, 0, 1<<20)
	entries := []sorter.Entry{
		{Key: []format.Value{vInt(3)}, Payload: []byte("c")},
		{Key: []format.Value{vInt(1)}, Payload: []byte("a")},
		{Key: []format.Value{vInt(2)}, Payload: []byte("b")},
		{Key: []format.Value{vInt(1)}, Payload: []byte("a2")},
	}
	got := collectSorter(t, s, entries)
	if len(got) != len(entries) {
		t.Fatalf("got %d entries, want %d", len(got), len(entries))
	}
	wantKeys := []int64{1, 1, 2, 3}
	for i, g := range got {
		if g.Key[0].Int != wantKeys[i] {
			t.Fatalf("entry %d key = %d, want %d", i, g.Key[0].Int, wantKeys[i])
		}
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestSorter_SpillAndNWayMerge(t *testing.T) {
	// Tiny memory limit forces a spill after every few inserts, producing
	// several temp B-Tree runs plus a final in-memory run.
	s := sorter.New(newSorterTx(t), 4096, 0, 128)
	var entries []sorter.Entry
	for i := int64(0); i < 200; i++ {
		entries = append(entries, sorter.Entry{
			Key:     []format.Value{vInt((i * 37) % 200)},
			Payload: []byte{byte(i), byte(i >> 8)},
		})
	}
	got := collectSorter(t, s, entries)
	if len(got) != len(entries) {
		t.Fatalf("got %d entries, want %d", len(got), len(entries))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Key[0].Int > got[i].Key[0].Int {
			t.Fatalf("not sorted at %d: %d > %d", i, got[i-1].Key[0].Int, got[i].Key[0].Int)
		}
	}
	// Payloads must survive the spill round-trip.
	seen := map[int64]bool{}
	for _, g := range got {
		seen[g.Key[0].Int] = true
		if len(g.Payload) != 2 {
			t.Fatalf("payload corrupted for key %d", g.Key[0].Int)
		}
	}
	if len(seen) != 200 {
		t.Fatalf("missing keys after merge: %d/200", len(seen))
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestSorter_EmptyAndNoRuns(t *testing.T) {
	ctx := context.Background()
	s := sorter.New(newSorterTx(t), 4096, 0, 1<<20)
	if err := s.Sort(ctx); err != nil {
		t.Fatalf("Sort empty: %v", err)
	}
	next, err := s.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if next != nil {
		t.Fatalf("empty sorter returned %+v", next)
	}
}

func TestSorter_KeyOrdersNullsAndDesc(t *testing.T) {
	s := sorter.New(newSorterTx(t), 4096, 0, 1<<20)
	s.SetKeyOrders([]sorter.KeyOrder{{Desc: true, NullsSet: true, NullsFirst: false}})
	entries := []sorter.Entry{
		{Key: []format.Value{vInt(2)}, Payload: []byte("2")},
		{Key: []format.Value{{Kind: format.ValueNull}}, Payload: []byte("n")},
		{Key: []format.Value{vInt(1)}, Payload: []byte("1")},
	}
	got := collectSorter(t, s, entries)
	if len(got) != 3 {
		t.Fatalf("got %d entries", len(got))
	}
	if got[0].Key[0].Int != 2 || got[1].Key[0].Int != 1 {
		t.Fatalf("desc order broken: %+v", got)
	}
	if got[2].Key[0].Kind != format.ValueNull {
		t.Fatalf("NULL must sort last with NullsFirst=false, got %+v", got[2].Key[0])
	}
}

func TestSorter_CollationOrder(t *testing.T) {
	s := sorter.New(newSorterTx(t), 4096, 0, 1<<20)
	s.SetKeyOrders([]sorter.KeyOrder{{Collation: "NOCASE"}})
	entries := []sorter.Entry{
		{Key: []format.Value{vText("b")}, Payload: []byte("b")},
		{Key: []format.Value{vText("A")}, Payload: []byte("A")},
		{Key: []format.Value{vText("a")}, Payload: []byte("a")},
	}
	got := collectSorter(t, s, entries)
	if len(got) != 3 {
		t.Fatalf("got %d entries", len(got))
	}
	for i, g := range got {
		if string(g.Key[0].Bytes) != []string{"A", "a", "b"}[i] {
			t.Fatalf("NOCASE order broken at %d: %s", i, g.Key[0].Bytes)
		}
	}
}

func TestSorter_ErrorPaths(t *testing.T) {
	ctx := context.Background()
	s := sorter.New(newSorterTx(t), 4096, 0, 1<<20)
	if _, err := s.Next(ctx); err == nil {
		t.Fatal("Next before Sort must fail")
	}
	entry := sorter.Entry{Key: []format.Value{vInt(1)}, Payload: []byte("p")}
	if err := s.Insert(ctx, entry); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if err := s.Sort(ctx); err != nil {
		t.Fatalf("Sort: %v", err)
	}
	if err := s.Insert(ctx, entry); err == nil {
		t.Fatal("Insert after Sort must fail")
	}
}

func TestSorter_SpillStabilityAndSubtype(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		new  func(t *testing.T) *sorter.Sorter
	}{
		{"btree", func(t *testing.T) *sorter.Sorter { return sorter.New(newSorterTx(t), 4096, 0, 128) }},
		{"disk", func(t *testing.T) *sorter.Sorter { return sorter.NewDisk(128) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.new(t)
			s.SetKeyOrders([]sorter.KeyOrder{{Collation: "NOCASE"}, {}})
			var entries []sorter.Entry
			keys := []string{"A", "a", "B", "b"}
			for i := 0; i < 60; i++ {
				kText := keys[i%len(keys)]
				sub := byte(0)
				if i%3 == 0 {
					sub = format.JSONSubtype
				}
				entries = append(entries, sorter.Entry{
					Key: []format.Value{
						{Kind: format.ValueText, Bytes: []byte(kText), Subtype: sub},
						{Kind: format.ValueText, Bytes: []byte(`{"k":1}`), Subtype: sub},
					},
					Payload: []byte{byte(i)},
				})
			}
			got := collectSorter(t, s, entries)
			if len(got) != len(entries) {
				t.Fatalf("got %d entries, want %d", len(got), len(entries))
			}
			// Verify equal-key groups keep original insertion order (stable tie-break by runIdx)
			// and Subtype survives spill round-trip.
			var prevGroup int
			var prevIdx = -1
			for _, g := range got {
				idx := int(g.Payload[0])
				var grp int
				switch string(g.Key[0].Bytes) {
				case "A", "a":
					grp = 0
				case "B", "b":
					grp = 1
				}
				if grp < prevGroup || (grp == prevGroup && idx <= prevIdx) {
					t.Fatalf("stability broken: prev=(grp=%d,idx=%d) cur=(grp=%d,idx=%d)", prevGroup, prevIdx, grp, idx)
				}
				prevGroup, prevIdx = grp, idx
				wantSub := byte(0)
				if idx%3 == 0 {
					wantSub = format.JSONSubtype
				}
				if g.Key[0].Subtype != wantSub || g.Key[1].Subtype != wantSub {
					t.Fatalf("idx %d subtypes = (%d,%d), want %d", idx, g.Key[0].Subtype, g.Key[1].Subtype, wantSub)
				}
			}
			if err := s.Close(ctx); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

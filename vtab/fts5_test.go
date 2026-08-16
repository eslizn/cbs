package vtab

import (
	"encoding/hex"
	"reflect"
	"testing"
)

// TestFTS5_PersistRoundtrip covers the on-disk encoders used by the
// persistent index: varints, structure records and doclists (including
// delete markers with retained position lists).
func TestFTS5_PersistRoundtrip(t *testing.T) {
	var buf [9]byte
	for _, v := range []uint64{0, 1, 127, 128, 16383, 16384, 1 << 32, 1<<63 - 1} {
		n := fts5PutVarint(buf[:], v)
		got, m := fts5GetVarint(buf[:n])
		if m != n || got != v {
			t.Fatalf("varint(%d) = %d (%d bytes), want %d", v, got, m, n)
		}
	}
	levels := []fts5Level{
		{nMerge: 0, segs: []fts5Segment{{segid: 1, pgnoFirst: 1, pgnoLast: 1}, {segid: 2, pgnoFirst: 1, pgnoLast: 2}}},
		{nMerge: 0, segs: []fts5Segment{{segid: 3, pgnoFirst: 1, pgnoLast: 5}}},
	}
	enc := fts5EncodeStructure(42, levels, 7)
	dec, err := fts5DecodeStructure(enc)
	if err != nil {
		t.Fatal(err)
	}
	if dec.cookie != 42 || dec.nWriteCnt != 7 {
		t.Fatalf("structure header = %d/%d, want 42/7", dec.cookie, dec.nWriteCnt)
	}
	if len(dec.levels) != 2 || len(dec.levels[0].segs) != 2 || len(dec.levels[1].segs) != 1 {
		t.Fatalf("structure levels = %+v", dec.levels)
	}
	if dec.levels[1].segs[0].segid != 3 || dec.levels[1].segs[0].pgnoLast != 5 {
		t.Fatalf("structure seg = %+v", dec.levels[1].segs[0])
	}
	entries := []fts5DocEntry{
		{rowid: 1, del: false, poslist: []uint64{fts5PackPos(0, 0), fts5PackPos(0, 1)}},
		{rowid: 2, del: true, poslist: []uint64{fts5PackPos(1, 0)}},
		{rowid: 5, del: true, poslist: nil},
	}
	dl := fts5EncodeDoclist(entries, fts5DetailFull)
	got := fts5DecodeDoclist(dl)
	if len(got) != 3 {
		t.Fatalf("decode doclist = %d entries, want 3", len(got))
	}
	if got[0].rowid != 1 || got[0].del || !reflect.DeepEqual(got[0].poslist, entries[0].poslist) {
		t.Fatalf("doclist[0] = %+v", got[0])
	}
	if got[1].rowid != 2 || !got[1].del || len(got[1].poslist) != 1 {
		t.Fatalf("doclist[1] = %+v (delete marker must keep its poslist)", got[1])
	}
	if got[2].rowid != 5 || !got[2].del || len(got[2].poslist) != 0 {
		t.Fatalf("doclist[2] = %+v (empty delete marker)", got[2])
	}
}

// TestFTS5_PersistMerge locks in the reference query-time merge rules:
// the newest segment wins for a duplicate rowid; entries with no
// position bytes are excluded and suppress older entries; delete
// markers with retained position bytes stay live. The blobs below are
// leaves written by the official SQLite build (task-49 reverse
// interoperability case).
func TestFTS5_PersistMerge(t *testing.T) {
	blobs := []string{
		"00000044063062726F776E01060101040103666F780106010105010568656C6C6F0102020105717569636B0106010103010374686501060101020105776F726C64010203040C0A0A0C0A",
		"000000450430646F67020601010601056A756D7073020601010201046C617A79020601010501046F766572020601010301067365636F6E6402020201037468650206010104040A0C0B0B0B",
		"0000005A0530626F647901060101030204726F776E01010103666F780101010568656C6C6F0103020105717569636B0101010474657874010601010402026865010101077570646174656401060101020105776F726C64010303040B08070A090B060E",
		"000000350430646F67020101056A756D7073020101046C617A79020101046F766572020101067365636F6E6402010103746865020104070908080A",
		"000000390630616C706861020601010201046265746102060101030103646F63020203010567616D6D61020601010401057468697264020202040C0B080C",
	}
	merged := make(map[string][]fts5SegDoclist)
	for si, h := range blobs {
		b, err := hex.DecodeString(h)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &fts5Leaf{pgno: 1, szLeaf: int(b[2])<<8 | int(b[3]), data: b}
		terms, doclists, err := leaf.terms()
		if err != nil {
			t.Fatalf("segment %d: %v", si+1, err)
		}
		for ti := range terms {
			key := string(terms[ti])
			if len(key) > 0 && key[0] == FTS5MainPrefix {
				key = key[1:]
			}
			merged[key] = append(merged[key], fts5SegDoclist{level: 0, seg: si, docs: fts5DecodeDoclist(doclists[ti])})
		}
	}
	want := map[string]int{
		"hello": 1, "world": 1, "updated": 1, "body": 1, "text": 1,
		"third": 1, "doc": 1, "alpha": 1, "beta": 1, "gamma": 1,
	}
	if len(merged) != 19 {
		t.Fatalf("parsed %d unique terms, want 19", len(merged))
	}
	for key, docs := range merged {
		out := fts5DoclistMerge(docs)
		wantDocs, ok := want[key]
		switch {
		case ok && len(out) == wantDocs:
		case ok:
			t.Errorf("term %s: %d merged docs, want %d (%+v)", key, len(out), wantDocs, out)
		case ok == false:
			if len(out) > 0 {
				t.Errorf("stale term %s survived the merge: %+v", key, out)
			}
		}
	}
}

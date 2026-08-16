package manifest

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// makeBlockID returns a deterministic, valid BlockID with the given marker
// byte filled across the requested length.
func makeBlockID(t *testing.T, nameBytes int, fill byte) BlockID {
	t.Helper()
	id := make(BlockID, nameBytes)
	for i := range id {
		id[i] = fill
	}
	return id
}

func TestManifest_EncodeDecode_Empty(t *testing.T) {
	m := &Manifest{
		Version:   Version,
		BlockSize: DefaultBlockSize,
		NameBytes: DefaultNameBytes,
		MaxDbID:   0,
	}
	buf, err := m.Encode()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(buf), HeaderSize)

	m2, err := Decode(buf)
	require.NoError(t, err)
	require.Equal(t, m.Version, m2.Version)
	require.Equal(t, m.BlockSize, m2.BlockSize)
	require.Equal(t, m.NameBytes, m2.NameBytes)
	require.Empty(t, m2.DBs)
	require.Empty(t, m2.DelBlocks)
}

func TestManifest_EncodeDecode_OneDBNoBlocks(t *testing.T) {
	m := &Manifest{
		Version:   Version,
		BlockSize: DefaultBlockSize,
		NameBytes: DefaultNameBytes,
		MaxDbID:   1,
		DBs: []DB{
			{DbID: 1, Version: 1, Name: "app.db"},
		},
	}
	buf, err := m.Encode()
	require.NoError(t, err)

	m2, err := Decode(buf)
	require.NoError(t, err)
	require.Len(t, m2.DBs, 1)
	require.Equal(t, "app.db", m2.DBs[0].Name)
	require.Equal(t, uint32(1), m2.DBs[0].DbID)
	require.Empty(t, m2.DBs[0].BlocksOrig)
}

func TestManifest_EncodeDecode_OneDBWithBlocks(t *testing.T) {
	m := &Manifest{
		Version:   Version,
		BlockSize: DefaultBlockSize,
		NameBytes: 24,
		MaxDbID:   1,
		DBs: []DB{
			{
				DbID:    1,
				Version: 7,
				Name:    "app.db",
				BlocksOrig: []BlockID{
					makeBlockID(t, 24, 0xAA),
					makeBlockID(t, 24, 0xBB),
					makeBlockID(t, 24, 0xCC),
				},
			},
		},
	}
	buf, err := m.Encode()
	require.NoError(t, err)

	m2, err := Decode(buf)
	require.NoError(t, err)
	require.Len(t, m2.DBs, 1)
	require.Len(t, m2.DBs[0].BlocksOrig, 3)
	for i, want := range m.DBs[0].BlocksOrig {
		require.True(t, bytes.Equal(m2.DBs[0].BlocksOrig[i], want), "block %d", i)
	}
}

func TestManifest_EncodeDecode_MultipleDBsAndDelete(t *testing.T) {
	m := &Manifest{
		Version:   Version,
		BlockSize: 1 << 20, // 1 MiB
		NameBytes: 16,
		MaxDbID:   3,
		DBs: []DB{
			{DbID: 1, Version: 5, Name: "a.db", BlocksOrig: []BlockID{
				makeBlockID(t, 16, 1),
			}},
			{DbID: 2, Version: 1, Name: "b.db"},
			{DbID: 3, Version: 9, Name: "c.db", BlocksOrig: []BlockID{
				makeBlockID(t, 16, 3), makeBlockID(t, 16, 4),
			}},
		},
		DelBlocks: []GCEntry{
			{BlockID: makeBlockID(t, 16, 0xFE), Time: 1700000000000},
			{BlockID: makeBlockID(t, 16, 0xFF), Time: 0}, // stray
		},
	}
	buf, err := m.Encode()
	require.NoError(t, err)
	m2, err := Decode(buf)
	require.NoError(t, err)
	require.Len(t, m2.DBs, 3)
	require.Len(t, m2.DelBlocks, 2)
	require.Equal(t, uint64(1700000000000), m2.DelBlocks[0].Time)
	require.Equal(t, uint64(0), m2.DelBlocks[1].Time)
	require.Equal(t, "a.db", m2.DBs[0].Name)
	require.Equal(t, "c.db", m2.DBs[2].Name)
}

func TestManifest_EncodeDecode_DeletedDB(t *testing.T) {
	m := &Manifest{
		Version:   Version,
		BlockSize: DefaultBlockSize,
		NameBytes: DefaultNameBytes,
		MaxDbID:   1,
		DBs: []DB{
			{
				DbID: 1, Version: 3, Name: "tomb.db",
				Deleted: true,
				BlocksOrig: []BlockID{
					makeBlockID(t, DefaultNameBytes, 0x55),
				},
			},
		},
	}
	buf, err := m.Encode()
	require.NoError(t, err)
	m2, err := Decode(buf)
	require.NoError(t, err)
	require.True(t, m2.DBs[0].Deleted)
	require.Equal(t, uint32(1), uint32(len(m2.DBs[0].BlocksOrig)))
}

func TestManifest_EncodeDecode_ParentChildDifferential(t *testing.T) {
	parent := DB{
		DbID: 1, Version: 1, Name: "p.db",
		BlocksOrig: []BlockID{
			makeBlockID(t, 16, 1),
			makeBlockID(t, 16, 2),
			makeBlockID(t, 16, 3),
		},
	}
	// Child differs at index 1.
	childBlocks := []BlockID{
		append(BlockID(nil), parent.BlocksOrig[0]...), // same as parent
		makeBlockID(t, 16, 99),                        // changed
		append(BlockID(nil), parent.BlocksOrig[2]...), // same
	}
	child := DB{
		DbID: 2, ParentID: 1, Version: 1, Name: "c.db",
		BlocksOrig: childBlocks,
	}
	m := &Manifest{
		Version: Version, BlockSize: DefaultBlockSize, NameBytes: 16, MaxDbID: 2,
		DBs: []DB{parent, child},
	}
	buf, err := m.Encode()
	require.NoError(t, err)
	m2, err := Decode(buf)
	require.NoError(t, err)

	// Round-trip: child's blocks should be exact, even though only one
	// differential entry was on disk.
	require.Len(t, m2.DBs, 2)
	require.Equal(t, uint32(1), m2.DBs[1].ParentID)
	require.Len(t, m2.DBs[1].BlocksOrig, 3)
	for i := range childBlocks {
		require.True(t, bytes.Equal(m2.DBs[1].BlocksOrig[i], childBlocks[i]),
			"child block %d", i)
	}
}

func TestManifest_Decode_BadVersion(t *testing.T) {
	m := &Manifest{Version: Version, NameBytes: 16, BlockSize: 4096}
	buf, err := m.Encode()
	require.NoError(t, err)
	// Tamper with the version field.
	binary.BigEndian.PutUint32(buf[0:4], 999)
	_, err = Decode(buf)
	require.ErrorIs(t, err, ErrUnsupportedVersion)
}

func TestManifest_Decode_BadNameBytes(t *testing.T) {
	m := &Manifest{Version: Version, NameBytes: 16, BlockSize: 4096}
	buf, err := m.Encode()
	require.NoError(t, err)
	binary.BigEndian.PutUint32(buf[16:20], 8) // below MinNameBytes
	_, err = Decode(buf)
	require.ErrorIs(t, err, ErrInvalidNameBytes)
}

func TestManifest_Decode_ShortBuffer(t *testing.T) {
	m := &Manifest{Version: Version, NameBytes: 16, BlockSize: 4096,
		MaxDbID: 1, DBs: []DB{{DbID: 1, Name: "x", BlocksOrig: []BlockID{
			makeBlockID(t, 16, 1),
		}}}}
	buf, err := m.Encode()
	require.NoError(t, err)
	// Truncate inside the data region.
	_, err = Decode(buf[:len(buf)-5])
	require.Error(t, err)
}

func TestManifest_Decode_DBNameNotTerminated(t *testing.T) {
	m := &Manifest{Version: Version, NameBytes: 16, BlockSize: 4096, MaxDbID: 1,
		DBs: []DB{{DbID: 1, Name: "x"}}}
	buf, err := m.Encode()
	require.NoError(t, err)
	// Overwrite the entire 128-byte name field with non-zero bytes.
	hdrOff := HeaderSize
	for i := 24; i < 24+DBNameSize; i++ {
		buf[hdrOff+i] = 0x41
	}
	_, err = Decode(buf)
	require.ErrorIs(t, err, ErrDBNameNotTerminated)
}

func TestManifest_Decode_InconsistentMaxDbID(t *testing.T) {
	m := &Manifest{Version: Version, NameBytes: 16, BlockSize: 4096,
		MaxDbID: 5, DBs: []DB{{DbID: 5, Name: "ok"}}}
	buf, err := m.Encode()
	require.NoError(t, err)
	// Corrupt: MaxDbID=2, but db.DbID=5.
	binary.BigEndian.PutUint32(buf[20:24], 2)
	_, err = Decode(buf)
	require.ErrorIs(t, err, ErrInconsistentMaxDbID)
}

func TestManifest_Encode_RejectLongDBName(t *testing.T) {
	// 128 bytes exactly is too long (no room for NUL).
	longName := string(make([]byte, 128))
	for i := range longName {
		_ = longName[i]
	}
	m := &Manifest{Version: Version, NameBytes: 16, BlockSize: 4096, MaxDbID: 1,
		DBs: []DB{{DbID: 1, Name: longName}}}
	_, err := m.Encode()
	require.Error(t, err)
}

func TestManifest_FindDB(t *testing.T) {
	m := &Manifest{
		DBs: []DB{
			{DbID: 1, Name: "a.db"},
			{DbID: 7, Name: "b.db"},
		},
	}
	require.NotNil(t, m.FindDBByName("a.db"))
	require.Nil(t, m.FindDBByName("missing"))
	require.Equal(t, uint32(7), m.FindDBByID(7).DbID)
	require.Nil(t, m.FindDBByID(99))
}

func FuzzDecodeManifest(f *testing.F) {
	// Seed with a small valid manifest.
	m := &Manifest{
		Version: Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 1,
		DBs: []DB{{DbID: 1, Name: "x", BlocksOrig: []BlockID{
			makeBlockID(&testing.T{}, 16, 0x42),
		}}},
	}
	buf, _ := m.Encode()
	f.Add(buf)
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = Decode(data) // must not panic
	})
}

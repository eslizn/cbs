package manifest

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManifest_ZeroBlockSizeRejected(t *testing.T) {
	m := &Manifest{
		Version:   Version,
		BlockSize: 0,
		NameBytes: DefaultNameBytes,
	}
	_, err := m.Encode()
	require.ErrorIs(t, err, ErrBlockSizePageSize)

	valid := &Manifest{
		Version:   Version,
		BlockSize: DefaultBlockSize,
		NameBytes: DefaultNameBytes,
	}
	raw, err := valid.Encode()
	require.NoError(t, err)
	binary.BigEndian.PutUint32(raw[4:8], 0)
	_, err = Decode(raw)
	require.ErrorIs(t, err, ErrBlockSizePageSize)
}

func buildRawDiffManifest(t *testing.T, nameBytes uint32, dbHdrs []struct {
	id, parent, ver, iOff, nBlk, nEntry uint32
	name                                string
}, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var hdr [HeaderSize]byte
	binary.BigEndian.PutUint32(hdr[0:4], Version)
	binary.BigEndian.PutUint32(hdr[4:8], DefaultBlockSize)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(dbHdrs)))
	binary.BigEndian.PutUint32(hdr[12:16], 0)
	binary.BigEndian.PutUint32(hdr[16:20], nameBytes)
	var maxID uint32
	for _, d := range dbHdrs {
		if d.id > maxID {
			maxID = d.id
		}
	}
	binary.BigEndian.PutUint32(hdr[20:24], maxID)
	buf.Write(hdr[:])
	for _, d := range dbHdrs {
		var dh [DBHeaderSize]byte
		binary.BigEndian.PutUint32(dh[0:4], d.id)
		binary.BigEndian.PutUint32(dh[4:8], d.parent)
		binary.BigEndian.PutUint32(dh[8:12], d.ver)
		binary.BigEndian.PutUint32(dh[12:16], d.iOff)
		binary.BigEndian.PutUint32(dh[16:20], d.nBlk)
		binary.BigEndian.PutUint32(dh[20:24], d.nEntry)
		copy(dh[24:], d.name)
		buf.Write(dh[:])
	}
	buf.Write(payload)
	return buf.Bytes()
}

func TestManifest_DecodeDiffChainsAndErrors(t *testing.T) {
	const nb = 16
	b0 := makeBlockID(t, nb, 0x10)
	b1 := makeBlockID(t, nb, 0x20)
	b2 := makeBlockID(t, nb, 0x30)
	b3 := makeBlockID(t, nb, 0x40)

	// Out-of-order 3-level chain: grandchild (id=3, parent=2) before child (id=2, parent=1) before parent (id=1, parent=0).
	// Child shrinks parent from 3 blocks to 2 blocks (hits nCopy > nBlkOrig),
	// grandchild overrides block 1.
	baseOff := uint32(HeaderSize + 3*DBHeaderSize)
	var payload bytes.Buffer
	// parent data at baseOff: 3 blocks
	parentOff := baseOff
	payload.Write(b0)
	payload.Write(b1)
	payload.Write(b2)
	// child diff: 0 entries, shrinks to 2 blocks
	childOff := baseOff + uint32(payload.Len())
	// grandchild diff: 1 entry overriding block 1 with b3
	grandOff := childOff
	var idxBuf [4]byte
	binary.BigEndian.PutUint32(idxBuf[:], 1)
	payload.Write(idxBuf[:])
	payload.Write(b3)

	raw := buildRawDiffManifest(t, nb, []struct {
		id, parent, ver, iOff, nBlk, nEntry uint32
		name                                string
	}{
		{id: 3, parent: 2, ver: 1, iOff: grandOff, nBlk: 2, nEntry: 1, name: "grand"},
		{id: 2, parent: 1, ver: 1, iOff: childOff, nBlk: 2, nEntry: 0, name: "child"},
		{id: 1, parent: 0, ver: 1, iOff: parentOff, nBlk: 3, nEntry: 0, name: "root"},
	}, payload.Bytes())

	m, err := Decode(raw)
	require.NoError(t, err)
	require.Len(t, m.DBs, 3)
	require.Equal(t, []BlockID{b0, b3}, m.DBs[0].BlocksOrig)
	require.Equal(t, []BlockID{b0, b1}, m.DBs[1].BlocksOrig)
	require.Equal(t, []BlockID{b0, b1, b2}, m.DBs[2].BlocksOrig)

	// Error 1: diff iOff out of bounds.
	twoHdrBase := uint32(HeaderSize + 2*DBHeaderSize)
	rawOOB := buildRawDiffManifest(t, nb, []struct {
		id, parent, ver, iOff, nBlk, nEntry uint32
		name                                string
	}{
		{id: 1, parent: 0, ver: 1, iOff: twoHdrBase, nBlk: 1, nEntry: 0, name: "p"},
		{id: 2, parent: 1, ver: 1, iOff: 99999, nBlk: 1, nEntry: 0, name: "c"},
	}, b0)
	_, err = Decode(rawOOB)
	require.ErrorIs(t, err, ErrManifestOffsetOOB)

	// Error 2: diff entries extend past buffer.
	rawTrunc := buildRawDiffManifest(t, nb, []struct {
		id, parent, ver, iOff, nBlk, nEntry uint32
		name                                string
	}{
		{id: 1, parent: 0, ver: 1, iOff: twoHdrBase, nBlk: 1, nEntry: 0, name: "p"},
		{id: 2, parent: 1, ver: 1, iOff: twoHdrBase + nb, nBlk: 1, nEntry: 2, name: "c"},
	}, b0)
	_, err = Decode(rawTrunc)
	require.ErrorIs(t, err, ErrManifestSizeMismatch)

	// Error 3: crafted nBlkOrig > len(parent) + nEntry.
	rawHuge := buildRawDiffManifest(t, nb, []struct {
		id, parent, ver, iOff, nBlk, nEntry uint32
		name                                string
	}{
		{id: 1, parent: 0, ver: 1, iOff: twoHdrBase, nBlk: 1, nEntry: 0, name: "p"},
		{id: 2, parent: 1, ver: 1, iOff: twoHdrBase + nb, nBlk: 100, nEntry: 0, name: "c"},
	}, b0)
	_, err = Decode(rawHuge)
	require.ErrorIs(t, err, ErrManifestSizeMismatch)

	// Error 4: extended block left nil (1 diff entry overwrites slot 0 instead of slot 1).
	var nilPay bytes.Buffer
	nilPay.Write(b0)
	binary.BigEndian.PutUint32(idxBuf[:], 0)
	nilPay.Write(idxBuf[:])
	nilPay.Write(b1)
	rawNil := buildRawDiffManifest(t, nb, []struct {
		id, parent, ver, iOff, nBlk, nEntry uint32
		name                                string
	}{
		{id: 1, parent: 0, ver: 1, iOff: twoHdrBase, nBlk: 1, nEntry: 0, name: "p"},
		{id: 2, parent: 1, ver: 1, iOff: twoHdrBase + nb, nBlk: 2, nEntry: 1, name: "c"},
	}, nilPay.Bytes())
	_, err = Decode(rawNil)
	require.ErrorIs(t, err, ErrManifestSizeMismatch)

	// Error 5: missing parent / cycle triggers ErrParentNotFound.
	rawOrphan := buildRawDiffManifest(t, nb, []struct {
		id, parent, ver, iOff, nBlk, nEntry uint32
		name                                string
	}{
		{id: 2, parent: 99, ver: 1, iOff: HeaderSize + DBHeaderSize, nBlk: 1, nEntry: 0, name: "orphan"},
	}, nil)
	_, err = Decode(rawOrphan)
	require.ErrorIs(t, err, ErrParentNotFound)

	// Error 6: diff entry blkIdx >= nBlkOrig triggers ErrManifestSizeMismatch.
	var oobIdxPay bytes.Buffer
	oobIdxPay.Write(b0)
	binary.BigEndian.PutUint32(idxBuf[:], 5) // blkIdx=5 >= nBlkOrig=1
	oobIdxPay.Write(idxBuf[:])
	oobIdxPay.Write(b1)
	rawOOBIdx := buildRawDiffManifest(t, nb, []struct {
		id, parent, ver, iOff, nBlk, nEntry uint32
		name                                string
	}{
		{id: 1, parent: 0, ver: 1, iOff: twoHdrBase, nBlk: 1, nEntry: 0, name: "p"},
		{id: 2, parent: 1, ver: 1, iOff: twoHdrBase + nb, nBlk: 1, nEntry: 1, name: "c"},
	}, oobIdxPay.Bytes())
	_, err = Decode(rawOOBIdx)
	require.ErrorIs(t, err, ErrManifestSizeMismatch)
}

func TestManifest_EncodePurityNULAndFindActive(t *testing.T) {
	// Version 0 encodes as Version without mutating m.Version.
	m0 := &Manifest{
		Version:   0,
		BlockSize: 4096,
		NameBytes: 16,
		MaxDbID:   2,
		DBs: []DB{
			{DbID: 1, Name: "app.db", Deleted: true},
			{DbID: 2, Name: "app.db", Deleted: false},
		},
	}
	raw, err := m0.Encode()
	require.NoError(t, err)
	require.Equal(t, uint32(0), m0.Version)
	dec, err := Decode(raw)
	require.NoError(t, err)
	require.Equal(t, uint32(Version), dec.Version)
	require.Equal(t, uint32(2), m0.FindActiveDBByName("app.db").DbID)
	require.Nil(t, m0.FindActiveDBByName("missing.db"))

	// Unsupported version and embedded NUL in DB.Name are rejected.
	_, err = (&Manifest{Version: 99, BlockSize: 4096, NameBytes: 16}).Encode()
	require.ErrorIs(t, err, ErrUnsupportedVersion)
	_, err = (&Manifest{Version: Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 1, DBs: []DB{{DbID: 1, Name: "bad\x00name"}}}).Encode()
	require.Error(t, err)
}

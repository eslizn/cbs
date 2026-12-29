package clientvfs

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/client"
	"github.com/eslizn/cbs/internal/daemon/protocol"
	"github.com/stretchr/testify/require"
)

func TestProvider_ReadAtErrorPropagates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "empty.bcv")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	f, err := os.Open(p)
	require.NoError(t, err)
	defer f.Close()

	id := manifest.BlockID{1, 2, 3, 4}
	prov := &Provider{
		data:      f,
		blockSize: 4096,
		active:    true,
		blocks:    []manifest.BlockID{id},
		slots:     []uint32{1}, // slot 1 points to offset 0, past empty file EOF
	}
	_, err = prov.GetBlock(context.Background(), id, false)
	require.Error(t, err)
}

func TestProvider_ClearsSlotsOnReadErrorAndMismatch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cachefile.bcv"), make([]byte, 32), 0o600))

	left, right := net.Pipe()
	c, err := client.New(left)
	require.NoError(t, err)
	defer c.Close()

	go func() {
		defer right.Close()
		// 1st Read: reply with mismatched map length (1 instead of 2).
		_, _ = protocol.ReadMessage(right)
		_ = protocol.WriteMessage(right, protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{Blocks: []uint32{1}}})
		// 2nd Read: reply with daemon error code.
		_, _ = protocol.ReadMessage(right)
		_ = protocol.WriteMessage(right, protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{ErrCode: 10, ErrMsg: "io fail"}})
	}()

	id0 := manifest.BlockID("0000000000000001")
	id1 := manifest.BlockID("0000000000000002")
	p, err := Open(dir, c, []manifest.BlockID{id0, id1}, 16, "auth")
	require.NoError(t, err)
	defer p.Close(ctx)

	// Pre-populate slot 0, then miss on slot 1 with map length mismatch -> clears slot 0.
	p.active = true
	p.slots = []uint32{1, 0}
	_, err = p.GetBlock(ctx, id1, false)
	require.Error(t, err)
	require.Equal(t, []uint32{0, 0}, p.slots)

	// Pre-populate slot 0 again, then miss on slot 1 with daemon Read error -> clears slot 0.
	p.slots = []uint32{1, 0}
	_, err = p.GetBlock(ctx, id1, false)
	require.Error(t, err)
	require.Equal(t, []uint32{0, 0}, p.slots)
}

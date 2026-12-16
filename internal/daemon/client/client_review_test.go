package client

import (
	"context"
	"net"
	"testing"

	"github.com/eslizn/cbs/internal/daemon/protocol"
	"github.com/stretchr/testify/require"
)

func TestClient_ClosedOnWriteAndReadError(t *testing.T) {
	ctx := context.Background()

	// 1. Exchange read error (peer closes immediately after reading request) marks client closed.
	c1, s1 := net.Pipe()
	go func() {
		_, _ = protocol.ReadMessage(s1)
		_ = s1.Close()
	}()
	cli1 := &Client{conn: c1}
	_, err := cli1.Exchange(ctx, protocol.Message{Type: protocol.Detach, Body: protocol.DetachBody{Name: "c"}}, protocol.Reply)
	require.Error(t, err)
	require.True(t, cli1.closed)

	// 2. Exchange write error marks client closed.
	c2, s2 := net.Pipe()
	_ = s2.Close()
	cli2 := &Client{conn: c2}
	_, err = cli2.Exchange(ctx, protocol.Message{Type: protocol.Detach, Body: protocol.DetachBody{Name: "c"}}, protocol.Reply)
	require.Error(t, err)
	require.True(t, cli2.closed)

	// 3. sendOnly write error marks client closed.
	c3, s3 := net.Pipe()
	_ = s3.Close()
	cli3 := &Client{conn: c3}
	err = cli3.sendOnly(ctx, protocol.Message{Type: protocol.End, Body: protocol.EndBody{}})
	require.Error(t, err)
	require.True(t, cli3.closed)
}

package server

import (
	"context"
	"net"
	"testing"

	"github.com/eslizn/cbs/internal/daemon/protocol"
	"github.com/stretchr/testify/require"
)

type noopHandler struct{}

func (noopHandler) Handle(context.Context, *Session, protocol.Message) (*protocol.Message, error) {
	return nil, nil
}
func (noopHandler) Close(*Session) {}

func TestServer_ListenerCloseStopsWatcherGoroutine(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &Server{Listener: ln, Handler: noopHandler{}}
	require.NoError(t, ln.Close())
	require.NoError(t, srv.Serve(context.Background()))
}

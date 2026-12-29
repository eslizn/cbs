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

type notifyCloseHandler struct {
	closed chan struct{}
}

func (h *notifyCloseHandler) Handle(context.Context, *Session, protocol.Message) (*protocol.Message, error) {
	return &protocol.Message{Type: protocol.Reply, Body: protocol.ReplyBody{}}, nil
}
func (h *notifyCloseHandler) Close(*Session) { close(h.closed) }

func TestServer_ContextCancelDrainsActiveConns(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	h := &notifyCloseHandler{closed: make(chan struct{})}
	srv := &Server{Listener: ln, Handler: h}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, protocol.WriteMessage(conn, protocol.Message{Type: protocol.Detach, Body: protocol.DetachBody{Name: "x"}}))
	_, err = protocol.ReadMessage(conn)
	require.NoError(t, err)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	<-h.closed
}

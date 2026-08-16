package server

import (
	"context"
	"net"
	"testing"

	"github.com/eslizn/cbs/internal/daemon/protocol"
)

type testHandler struct{ closed chan uint64 }

func (h *testHandler) Handle(_ context.Context, s *Session, request protocol.Message) (*protocol.Message, error) {
	if request.Type == protocol.End {
		return nil, nil
	}
	return &protocol.Message{Type: protocol.HelloReply, Body: protocol.HelloReplyBody{DBID: s.ID, BlockSize: 4096}}, nil
}

func (h *testHandler) Close(s *Session) { h.closed <- s.ID }

func TestServerServesMultipleSessions(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &testHandler{closed: make(chan uint64, 2)}
	s := &Server{Listener: listener, Handler: h}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Serve(ctx) }()

	for i := 0; i < 2; i++ {
		conn, err := net.Dial("tcp4", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if err := protocol.WriteMessage(conn, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "c", Database: "d"}}); err != nil {
			t.Fatal(err)
		}
		reply, err := protocol.ReadMessage(conn)
		if err != nil {
			t.Fatal(err)
		}
		if reply.Type != protocol.HelloReply {
			t.Fatalf("reply type = %x", reply.Type)
		}
		_ = protocol.WriteMessage(conn, protocol.Message{Type: protocol.End, Body: protocol.EndBody{}})
		_ = conn.Close()
	}

	for i := 0; i < 2; i++ {
		select {
		case <-h.closed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
}

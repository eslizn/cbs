// Package server implements the transport/lifecycle shell of the official
// CloudSQLite TCP daemon. Storage and cache behavior are injected through
// Handler so the wire layer cannot accidentally become a SQL RPC server.
package server

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"

	"github.com/eslizn/cbs/internal/daemon/protocol"
)

type Handler interface {
	Handle(ctx context.Context, session *Session, request protocol.Message) (*protocol.Message, error)
	Close(session *Session)
}

type Session struct {
	ID   uint64
	Conn net.Conn
	mu   sync.Mutex
}

type Server struct {
	Listener net.Listener
	Handler  Handler
	nextID   atomic.Uint64
}

func (s *Server) Serve(ctx context.Context) error {
	if s.Listener == nil {
		return errors.New("cloudsqlite daemon: nil listener")
	}
	if s.Handler == nil {
		return errors.New("cloudsqlite daemon: nil handler")
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Listener.Close()
		case <-done:
		}
	}()
	for {
		conn, err := s.Listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		session := &Session{ID: s.nextID.Add(1), Conn: conn}
		go s.serveSession(ctx, session)
	}
}

func (s *Server) serveSession(ctx context.Context, session *Session) {
	defer session.Conn.Close()
	defer s.Handler.Close(session)
	for {
		request, err := protocol.ReadMessage(session.Conn)
		if err != nil {
			return
		}
		response, err := s.Handler.Handle(ctx, session, request)
		if err != nil {
			response = errorResponse(request.Type, err)
		}
		if response == nil {
			continue
		}
		session.mu.Lock()
		writeErr := protocol.WriteMessage(session.Conn, *response)
		session.mu.Unlock()
		if writeErr != nil {
			return
		}
	}
}

func errorResponse(request protocol.Type, err error) *protocol.Message {
	message := err.Error()
	switch request {
	case protocol.Hello:
		return &protocol.Message{Type: protocol.HelloReply, Body: protocol.HelloReplyBody{ErrCode: 1, ErrMsg: message}}
	case protocol.Read:
		return &protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{ErrCode: 1, ErrMsg: message}}
	case protocol.Pass:
		return &protocol.Message{Type: protocol.PassReply, Body: protocol.PassReplyBody{ErrCode: 1, ErrMsg: message}}
	case protocol.Prefetch:
		return &protocol.Message{Type: protocol.PrefetchReply, Body: protocol.PrefetchReplyBody{ErrCode: 1, ErrMsg: message}}
	case protocol.VTab:
		return &protocol.Message{Type: protocol.VTabReply, Body: protocol.VTabReplyBody{}}
	default:
		return &protocol.Message{Type: protocol.Reply, Body: protocol.ReplyBody{ErrCode: 1, ErrMsg: message}}
	}
}

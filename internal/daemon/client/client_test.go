package client

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/daemon/protocol"
)

func TestHelloUsesOfficialExchange(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	c, err := New(left)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		msg, err := protocol.ReadMessage(right)
		if err != nil {
			done <- err
			return
		}
		if msg.Type != protocol.Hello {
			done <- errUnexpectedMessage
			return
		}
		done <- protocol.WriteMessage(right, protocol.Message{Type: protocol.HelloReply, Body: protocol.HelloReplyBody{BlockSize: 4096, DBID: 7}})
	}()
	reply, err := c.Hello(context.Background(), "c", "db", false)
	if err != nil {
		t.Fatal(err)
	}
	if reply.BlockSize != 4096 || reply.DBID != 7 {
		t.Fatalf("reply = %#v", reply)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestEndDoesNotWaitForReply(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	c, err := New(left)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		msg, err := protocol.ReadMessage(right)
		if err != nil {
			done <- err
			return
		}
		if msg.Type != protocol.End {
			done <- errUnexpectedMessage
			return
		}
		done <- nil
	}()
	if err := c.End(context.Background(), []uint32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestExchangeHonorsCancellationWithoutDeadline(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	c, err := New(left)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := c.Exchange(ctx, protocol.Message{
			Type: protocol.Hello,
			Body: protocol.HelloBody{Container: "c", Database: "db"},
		}, protocol.HelloReply)
		result <- err
	}()
	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("Exchange succeeded after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("Exchange did not honor cancellation")
	}
}

var errUnexpectedMessage = &unexpectedMessageError{}

type unexpectedMessageError struct{}

func (*unexpectedMessageError) Error() string { return "unexpected protocol message" }

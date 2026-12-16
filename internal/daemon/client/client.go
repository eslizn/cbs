// Package client implements the official CloudSQLite TCP proxy client.
package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/eslizn/cbs/internal/daemon/protocol"
)

type Client struct {
	conn   net.Conn
	mu     sync.Mutex
	closed bool
}

func Dial(ctx context.Context, address string) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp4", address)
	if err != nil {
		return nil, err
	}
	return &Client{conn: conn}, nil
}

// DialDirectory follows the official CloudSQLite discovery convention: the
// daemon writes its IPv4 address and port to portnumber.bcv in the shared
// cache directory.
func DialDirectory(ctx context.Context, dir string) (*Client, error) {
	data, err := os.ReadFile(filepath.Join(dir, "portnumber.bcv"))
	if err != nil {
		return nil, err
	}
	address := strings.TrimSpace(string(data))
	if address == "" {
		return nil, errors.New("cloudsqlite daemon client: empty portnumber.bcv")
	}
	return Dial(ctx, address)
}

func New(conn net.Conn) (*Client, error) {
	if conn == nil {
		return nil, errors.New("cloudsqlite daemon client: nil connection")
	}
	return &Client{conn: conn}, nil
}

func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.conn.Close()
}

func (c *Client) Exchange(ctx context.Context, request protocol.Message, expected protocol.Type) (protocol.Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return protocol.Message{}, errors.New("cloudsqlite daemon client: closed")
	}
	reset, err := c.armContext(ctx)
	if err != nil {
		return protocol.Message{}, err
	}
	defer reset()
	if err := protocol.WriteMessage(c.conn, request); err != nil {
		c.closed = true
		_ = c.conn.Close()
		return protocol.Message{}, err
	}
	response, err := protocol.ReadMessage(c.conn)
	if err != nil {
		c.closed = true
		_ = c.conn.Close()
		return protocol.Message{}, err
	}
	if expected != 0 && response.Type != expected {
		return protocol.Message{}, fmt.Errorf("cloudsqlite daemon client: response type 0x%08x, want 0x%08x", response.Type, expected)
	}
	if response.Type == protocol.Reply {
		if body, ok := response.Body.(protocol.ReplyBody); ok && body.ErrCode != 0 {
			return response, fmt.Errorf("cloudsqlite daemon: sqlite error %d: %s", body.ErrCode, body.ErrMsg)
		}
	}
	return response, nil
}

func (c *Client) sendOnly(ctx context.Context, request protocol.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("cloudsqlite daemon client: closed")
	}
	reset, err := c.armContext(ctx)
	if err != nil {
		return err
	}
	defer reset()
	if err := protocol.WriteMessage(c.conn, request); err != nil {
		c.closed = true
		_ = c.conn.Close()
		return err
	}
	return nil
}

// armContext makes cancellation interrupt both a blocked socket read and a
// blocked write. A context without a deadline must not turn a daemon outage
// into an unbounded goroutine or request wait.
func (c *Client) armContext(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := c.conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
		return func() { _ = c.conn.SetDeadline(timeZero) }, nil
	}
	if ctx.Done() == nil {
		return func() {}, nil
	}
	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			_ = c.conn.SetDeadline(time.Now())
		case <-done:
		}
	}()
	return func() {
		close(done)
		<-watcherDone
		_ = c.conn.SetDeadline(timeZero)
	}, nil
}

func (c *Client) Hello(ctx context.Context, container, database string, prefetch bool) (protocol.HelloReplyBody, error) {
	v := uint32(0)
	if prefetch {
		v = 1
	}
	r, err := c.Exchange(ctx, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: container, Database: database, Prefetch: v}}, protocol.HelloReply)
	if err != nil {
		return protocol.HelloReplyBody{}, err
	}
	body := r.Body.(protocol.HelloReplyBody)
	if body.ErrCode != 0 {
		return body, fmt.Errorf("cloudsqlite daemon: hello error %d: %s", body.ErrCode, body.ErrMsg)
	}
	return body, nil
}

func (c *Client) Attach(ctx context.Context, body protocol.AttachBody) error {
	_, err := c.Exchange(ctx, protocol.Message{Type: protocol.Attach, Body: body}, protocol.Reply)
	return err
}

func (c *Client) Detach(ctx context.Context, name string) error {
	_, err := c.Exchange(ctx, protocol.Message{Type: protocol.Detach, Body: protocol.DetachBody{Name: name}}, protocol.Reply)
	return err
}

func (c *Client) Read(ctx context.Context, block uint32, mru []uint32, auth string) (protocol.ReadReplyBody, error) {
	r, err := c.Exchange(ctx, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: block, MRU: mru, Auth: auth}}, protocol.ReadReply)
	if err != nil {
		return protocol.ReadReplyBody{}, err
	}
	body := r.Body.(protocol.ReadReplyBody)
	if body.ErrCode != 0 {
		return body, fmt.Errorf("cloudsqlite daemon: read error %d: %s", body.ErrCode, body.ErrMsg)
	}
	return body, nil
}

func (c *Client) End(ctx context.Context, mru []uint32) error {
	return c.sendOnly(ctx, protocol.Message{Type: protocol.End, Body: protocol.EndBody{MRU: mru}})
}

func (c *Client) Pass(ctx context.Context, auth string) (protocol.PassReplyBody, error) {
	r, err := c.Exchange(ctx, protocol.Message{Type: protocol.Pass, Body: protocol.PassBody{Auth: auth}}, protocol.PassReply)
	if err != nil {
		return protocol.PassReplyBody{}, err
	}
	body := r.Body.(protocol.PassReplyBody)
	if body.ErrCode != 0 {
		return body, fmt.Errorf("cloudsqlite daemon: pass error %d: %s", body.ErrCode, body.ErrMsg)
	}
	return body, nil
}

func (c *Client) Prefetch(ctx context.Context, auth string, requests, millis uint32) (protocol.PrefetchReplyBody, error) {
	r, err := c.Exchange(ctx, protocol.Message{Type: protocol.Prefetch, Body: protocol.PrefetchBody{Auth: auth, Requests: requests, Millis: millis}}, protocol.PrefetchReply)
	if err != nil {
		return protocol.PrefetchReplyBody{}, err
	}
	body := r.Body.(protocol.PrefetchReplyBody)
	if body.ErrCode != 0 && body.ErrCode != protocol.SQLiteDone {
		return body, fmt.Errorf("cloudsqlite daemon: prefetch error %d: %s", body.ErrCode, body.ErrMsg)
	}
	return body, nil
}

func (c *Client) Command(ctx context.Context, auth string, command uint32) error {
	_, err := c.Exchange(ctx, protocol.Message{Type: protocol.Command, Body: protocol.CommandBody{Auth: auth, Cmd: command}}, protocol.Reply)
	return err
}

func (c *Client) VTab(ctx context.Context, name, container, database string, columns, version uint32) (protocol.VTabReplyBody, error) {
	r, err := c.Exchange(ctx, protocol.Message{Type: protocol.VTab, Body: protocol.VTabBody{Name: name, Container: container, Database: database, ColUsed: columns, Version: version}}, protocol.VTabReply)
	if err != nil {
		return protocol.VTabReplyBody{}, err
	}
	return r.Body.(protocol.VTabReplyBody), nil
}

var timeZero = time.Time{}

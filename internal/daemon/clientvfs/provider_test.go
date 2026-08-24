package clientvfs

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/client"
	"github.com/eslizn/cbs/internal/daemon/encrypt"
	"github.com/eslizn/cbs/internal/daemon/protocol"
)

func TestProviderReadsSharedSlotAndSendsEnd(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 16)
	copy(data, []byte("cached"))
	if err := os.WriteFile(filepath.Join(dir, "cachefile.bcv"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	c, err := client.New(left)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		msg, err := protocol.ReadMessage(right)
		if err == nil && msg.Type == protocol.Read {
			err = protocol.WriteMessage(right, protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{Blocks: []uint32{1}}})
		}
		if err == nil {
			msg, err = protocol.ReadMessage(right)
			if err == nil && msg.Type != protocol.End {
				err = errUnexpected
			}
		}
		done <- err
	}()
	id := manifest.BlockID(strings.Repeat("a", 16))
	p, err := Open(dir, c, []manifest.BlockID{id}, 16, "auth")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close(context.Background())
	ref, err := p.GetBlock(context.Background(), id, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(ref.Data()[:6]) != "cached" {
		t.Fatalf("data = %q", ref.Data()[:6])
	}
	ref.Release()
	if err := p.EndRead(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestProviderDecryptsOfficialSecureSlot(t *testing.T) {
	dir := t.TempDir()
	key := []byte("0123456789abcdef")
	plain := make([]byte, 16)
	copy(plain, []byte("secure"))
	wire := append([]byte(nil), plain...)
	if err := encrypt.Transform(key, 0, wire); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cachefile.bcv"), wire, 0o600); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	c, err := client.New(left)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		msg, err := protocol.ReadMessage(right)
		if err == nil && msg.Type == protocol.Read {
			err = protocol.WriteMessage(right, protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{Blocks: []uint32{1}}})
		}
		if err == nil {
			msg, err = protocol.ReadMessage(right)
			if err == nil && msg.Type != protocol.End {
				err = errUnexpected
			}
		}
		done <- err
	}()
	id := manifest.BlockID(strings.Repeat("b", 16))
	p, err := Open(dir, c, []manifest.BlockID{id}, 16, "auth")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetKey(key); err != nil {
		t.Fatal(err)
	}
	ref, err := p.GetBlock(context.Background(), id, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(ref.Data()[:6]) != "secure" {
		t.Fatalf("data = %q", ref.Data()[:6])
	}
	ref.Release()
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

var errUnexpected = &unexpected{}

type unexpected struct{}

func (*unexpected) Error() string { return "unexpected protocol message" }

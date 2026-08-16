package provider

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"strings"
	"testing"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/cachefile"
	"github.com/eslizn/cbs/internal/daemon/client"
	"github.com/eslizn/cbs/internal/daemon/protocol"
)

func openProviderDB(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?mode=rwc")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func TestProviderReadsOfficialSlotMapAndSendsMRUEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file, err := cachefile.Open(ctx, dir, 16, openProviderDB)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.PutBlock(ctx, cachefile.BlockMeta{Position: 0, BlockID: []byte{1}}, []byte("cached")); err != nil {
		t.Fatal(err)
	}

	left, right := net.Pipe()
	remote, err := client.New(left)
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	serverDone := make(chan error, 1)
	go func() {
		msg, err := protocol.ReadMessage(right)
		if err != nil {
			serverDone <- err
			return
		}
		if msg.Type != protocol.Read {
			serverDone <- errUnexpected
			return
		}
		if err := protocol.WriteMessage(right, protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{Blocks: []uint32{1}}}); err != nil {
			serverDone <- err
			return
		}
		msg, err = protocol.ReadMessage(right)
		if err != nil {
			serverDone <- err
			return
		}
		if msg.Type != protocol.End {
			serverDone <- errUnexpected
			return
		}
		serverDone <- nil
	}()
	id := manifest.BlockID(strings.Repeat("a", 16))
	p, err := New(remote, file, []manifest.BlockID{id}, 16, "auth")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.BeginRead(ctx); err != nil {
		t.Fatal(err)
	}
	ref, err := p.GetBlock(ctx, id, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(ref.Data()[:6]) != "cached" {
		t.Fatalf("data = %q", ref.Data()[:6])
	}
	ref.Release()
	if err := p.EndRead(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
}

func TestProviderDecryptsSecureCacheSlot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file, err := cachefile.Open(ctx, dir, 16, openProviderDB)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	key := []byte("0123456789abcdef")
	id := manifest.BlockID(strings.Repeat("b", 16))
	if err := file.PutBlockWithKey(ctx, cachefile.BlockMeta{Position: 0, BlockID: id}, []byte("secure"), key, false); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	remote, err := client.New(left)
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	done := make(chan error, 1)
	go func() {
		msg, err := protocol.ReadMessage(right)
		if err == nil && msg.Type == protocol.Read {
			err = protocol.WriteMessage(right, protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{Blocks: []uint32{1}}})
		}
		done <- err
	}()
	p, err := New(remote, file, []manifest.BlockID{id}, 16, "auth")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetKey(key); err != nil {
		t.Fatal(err)
	}
	ref, err := p.GetBlock(ctx, id, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(ref.Data()[:6]) != "secure" {
		t.Fatalf("decrypted data = %q", ref.Data()[:6])
	}
	ref.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

var errUnexpected = errors.New("unexpected message")

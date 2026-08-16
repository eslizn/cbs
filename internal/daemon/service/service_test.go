package service

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	_ "github.com/eslizn/cbs"
	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/protocol"
	"github.com/eslizn/cbs/internal/daemon/server"
)

func openServiceDB(ctx context.Context, path string) (*sql.DB, error) {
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

func TestServiceAttachHelloReadAndEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	b, err := fsbk.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	blockID := manifest.BlockID(strings.Repeat("a", 16))
	block := make([]byte, 4096)
	copy(block, []byte("official block"))
	if _, err := b.Put(ctx, blockID.Filename(), strings.NewReader(string(block)), backend.PutOptions{ContentLength: int64(len(block))}); err != nil {
		t.Fatal(err)
	}
	man := &manifest.Manifest{Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 1, DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "db", BlocksOrig: []manifest.BlockID{blockID}}}}
	encoded, err := man.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Put(ctx, manifest.ManifestFile, strings.NewReader(string(encoded)), backend.PutOptions{ContentLength: int64(len(encoded))}); err != nil {
		t.Fatal(err)
	}

	cacheDir := t.TempDir()
	svc, err := New(ctx, cacheDir, 4096, 4096, openServiceDB, func(context.Context, string, string, string, string) (backend.Backend, error) { return b, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Shutdown()
	if _, err := New(ctx, cacheDir, 4096, 4096, openServiceDB, func(context.Context, string, string, string, string) (backend.Backend, error) { return b, nil }); err == nil {
		t.Fatal("second daemon opened the same cache directory")
	}
	session := &server.Session{ID: 1}
	attach, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Account: "", Container: "container", Alias: "c", Flags: protocol.AttachSecure}})
	if err != nil {
		t.Fatal(err)
	}
	if attach == nil || attach.Type != protocol.Reply {
		t.Fatalf("attach response = %#v", attach)
	}
	hello, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "c", Database: "db"}})
	if err != nil {
		t.Fatal(err)
	}
	if hello.Body.(protocol.HelloReplyBody).Encrypted != 1 {
		t.Fatal("secure HELLO did not advertise encryption")
	}
	pass, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.Pass, Body: protocol.PassBody{Auth: "valid"}})
	if err != nil {
		t.Fatal(err)
	}
	if pass.Body.(protocol.PassReplyBody).Key == [protocol.LocalKeySize]byte{} {
		t.Fatal("secure PASS returned an empty key")
	}
	vtab, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.VTab, Body: protocol.VTabBody{Name: "bcv_database", Container: "c", Database: "db", Version: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if len(vtab.Body.(protocol.VTabReplyBody).Data) == 0 {
		t.Fatal("bcv_database VTAB returned no encoded row")
	}
	read, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 0}})
	if err != nil {
		t.Fatal(err)
	}
	body := read.Body.(protocol.ReadReplyBody)
	if len(body.Blocks) != 1 || body.Blocks[0] != 1 {
		t.Fatalf("READ map = %#v", body.Blocks)
	}
	if response, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.End, Body: protocol.EndBody{}}); err != nil || response != nil {
		t.Fatalf("END = %#v, %v", response, err)
	}
	if _, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 0}}); err != nil {
		t.Fatalf("read after END: %v", err)
	}
	prefetch, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.Prefetch, Body: protocol.PrefetchBody{Requests: 1}})
	if err != nil || prefetch == nil || prefetch.Type != protocol.PrefetchReply {
		t.Fatalf("PREFETCH = %#v, %v", prefetch, err)
	}
	logReply, err := svc.Handle(ctx, session, protocol.Message{Type: protocol.VTab, Body: protocol.VTabBody{Name: "bcv_http_log"}})
	if err != nil || logReply == nil || logReply.Type != protocol.VTabReply {
		t.Fatalf("bcv_http_log = %#v, %v", logReply, err)
	}
	if len(logReply.Body.(protocol.VTabReplyBody).Data) == 0 {
		t.Fatal("bcv_http_log did not record manifest/block GETs")
	}
	if err := svc.Shutdown(); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, cacheDir, 4096, 4096, openServiceDB, func(context.Context, string, string, string, string) (backend.Backend, error) { return b, nil })
	if err != nil {
		t.Fatal("restart: ", err)
	}
	defer restarted.Shutdown()
	session2 := &server.Session{ID: 2}
	if _, err := restarted.Handle(ctx, session2, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "container", Alias: "c", Flags: protocol.AttachIfNot | protocol.AttachSecure}}); err != nil {
		t.Fatal("restart attach: ", err)
	}
	hello2, err := restarted.Handle(ctx, session2, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "c", Database: "db"}})
	if err != nil || hello2.Body.(protocol.HelloReplyBody).Encrypted != 1 {
		t.Fatalf("restart hello = %#v, %v", hello2, err)
	}
	if _, err := restarted.Handle(ctx, session2, protocol.Message{Type: protocol.Pass, Body: protocol.PassBody{Auth: "valid"}}); err != nil {
		t.Fatal("restart pass: ", err)
	}
	if _, err := restarted.Handle(ctx, session2, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 0}}); err != nil {
		t.Fatal("restart read: ", err)
	}
}

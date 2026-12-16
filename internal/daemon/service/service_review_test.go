package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	fsbk "github.com/eslizn/cbs/cloud/backend/fs"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/protocol"
	"github.com/eslizn/cbs/internal/daemon/server"
	"github.com/stretchr/testify/require"
)

type hookBackend struct {
	backend.Backend
	onGet func(key string) (*backend.Object, error)
}

func (h *hookBackend) Get(ctx context.Context, key string) (*backend.Object, error) {
	if h.onGet != nil {
		return h.onGet(key)
	}
	return h.Backend.Get(ctx, key)
}

func TestService_ReviewEdgePaths(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	b, err := fsbk.New(storeDir)
	require.NoError(t, err)

	blk0 := manifest.BlockID(strings.Repeat("a", 16))
	blk1 := manifest.BlockID(strings.Repeat("b", 16))
	for _, id := range []manifest.BlockID{blk0, blk1} {
		data := make([]byte, 4096)
		copy(data, []byte(id))
		_, err := b.Put(ctx, id.Filename(), bytes.NewReader(data), backend.PutOptions{ContentLength: 4096})
		require.NoError(t, err)
	}
	man := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 2,
		DBs: []manifest.DB{
			{DbID: 1, Version: 1, Name: "db1", BlocksOrig: []manifest.BlockID{blk0, blk1}},
			{DbID: 2, Version: 1, Name: "db2", BlocksOrig: []manifest.BlockID{blk0}},
		},
	}
	manRaw, err := man.Encode()
	require.NoError(t, err)
	_, err = b.Put(ctx, manifest.ManifestFile, bytes.NewReader(manRaw), backend.PutOptions{ContentLength: int64(len(manRaw))})
	require.NoError(t, err)

	boom := errors.New("backend boom")
	var currentBackend backend.Backend = b
	var factoryErr error
	factory := func(context.Context, string, string, string, string) (backend.Backend, error) {
		if factoryErr != nil {
			return nil, factoryErr
		}
		return currentBackend, nil
	}

	svc, err := New(ctx, t.TempDir(), 4096, 8192, openServiceDB, factory)
	require.NoError(t, err)
	defer svc.Shutdown()

	s1 := &server.Session{ID: 1}
	s2 := &server.Session{ID: 2}

	// 1. Attach plaintext container, then AttachIfNot with AttachSecure fails, then backend factory error fails.
	rep, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c", Alias: "plain"}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), rep.Body.(protocol.ReplyBody).ErrCode)

	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c", Alias: "plain", Flags: protocol.AttachIfNot | protocol.AttachSecure}})
	require.NoError(t, err)
	require.Equal(t, uint32(5), rep.Body.(protocol.ReplyBody).ErrCode)

	factoryErr = boom
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c", Alias: "plain", Flags: protocol.AttachIfNot}})
	require.NoError(t, err)
	require.Equal(t, uint32(23), rep.Body.(protocol.ReplyBody).ErrCode)
	factoryErr = nil

	// 2. Attach with mismatched manifest block size -> error 11.
	badMan := &manifest.Manifest{Version: manifest.Version, BlockSize: 8192, NameBytes: 16}
	badRaw, err := badMan.Encode()
	require.NoError(t, err)
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(key string) (*backend.Object, error) {
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(badRaw))}, nil
		},
	}
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c", Alias: "badbs"}})
	require.NoError(t, err)
	require.Equal(t, uint32(11), rep.Body.(protocol.ReplyBody).ErrCode)

	// 3. Attach race: alias inserted while backendGet runs (mu is released during backendGet).
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(key string) (*backend.Object, error) {
			svc.mu.Lock()
			svc.containers["raced"] = &containerState{alias: "raced", manifest: man}
			svc.mu.Unlock()
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(manRaw))}, nil
		},
	}
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c", Alias: "raced"}})
	require.NoError(t, err)
	require.Equal(t, uint32(5), rep.Body.(protocol.ReplyBody).ErrCode)
	delete(svc.containers, "raced")
	currentBackend = b

	// 4. Hello on db1 and db2, Prefetch > len(blocks) clamps end, Read block 0 then block 1 picks up sibling lease.
	_, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "plain", Database: "db1"}})
	require.NoError(t, err)
	_, err = svc.Handle(ctx, s2, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "plain", Database: "db2"}})
	require.NoError(t, err)

	pf, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Prefetch, Body: protocol.PrefetchBody{Requests: 10}})
	require.NoError(t, err)
	require.Equal(t, uint32(protocol.SQLiteDone), pf.Body.(protocol.PrefetchReplyBody).ErrCode)

	rr, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 0}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), rr.Body.(protocol.ReadReplyBody).ErrCode)
	require.Equal(t, 2, len(rr.Body.(protocol.ReadReplyBody).Blocks))
	require.NotEqual(t, uint32(0), rr.Body.(protocol.ReadReplyBody).Blocks[1])

	// 5. Read with nil backend and with backend error (use uncached block).
	blk2 := manifest.BlockID(strings.Repeat("c", 16))
	svc.containers["plain"].manifest.DBs[0].BlocksOrig = append(svc.containers["plain"].manifest.DBs[0].BlocksOrig, blk2)
	svc.sessions[s1.ID].db = &svc.containers["plain"].manifest.DBs[0]
	savedB := svc.containers["plain"].backend
	svc.containers["plain"].backend = nil
	rr, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 2}})
	require.NoError(t, err)
	require.Equal(t, uint32(10), rr.Body.(protocol.ReadReplyBody).ErrCode)

	svc.containers["plain"].backend = &hookBackend{
		Backend: b,
		onGet:   func(string) (*backend.Object, error) { return nil, boom },
	}
	rr, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 2}})
	require.NoError(t, err)
	require.Equal(t, uint32(10), rr.Body.(protocol.ReadReplyBody).ErrCode)
	svc.containers["plain"].backend = savedB

	// 6. CommandPoll: blockSize mismatch, then normal update where db2 is tombstoned (Deleted=true).
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(badRaw))}, nil
		},
	}
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Command, Body: protocol.CommandBody{Cmd: protocol.CommandPoll}})
	require.NoError(t, err)
	require.Equal(t, uint32(11), rep.Body.(protocol.ReplyBody).ErrCode)

	updatedMan := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 2,
		DBs: []manifest.DB{
			{DbID: 1, Version: 2, Name: "db1", BlocksOrig: []manifest.BlockID{blk0}},
			{DbID: 2, Version: 2, Name: "db2", Deleted: true, BlocksOrig: []manifest.BlockID{blk0}},
		},
	}
	updatedRaw, err := updatedMan.Encode()
	require.NoError(t, err)
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(updatedRaw))}, nil
		},
	}
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Command, Body: protocol.CommandBody{Cmd: protocol.CommandPoll}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), rep.Body.(protocol.ReplyBody).ErrCode)
	require.Nil(t, svc.sessions[s2.ID].db)

	// 7. Session closed mid-flight during Read, Prefetch, Pass, and CommandPoll.
	blk3 := manifest.BlockID(strings.Repeat("d", 16))
	svc.containers["plain"].manifest.DBs[0].BlocksOrig = append(svc.containers["plain"].manifest.DBs[0].BlocksOrig, blk3)
	svc.containers["plain"].backend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			svc.mu.Lock()
			delete(svc.sessions, s1.ID)
			svc.mu.Unlock()
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(make([]byte, 4096)))}, nil
		},
	}
	rr, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 1}})
	require.NoError(t, err)
	require.Equal(t, uint32(14), rr.Body.(protocol.ReadReplyBody).ErrCode)

	// Re-open s1 and close mid-flight during Prefetch.
	_, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "plain", Database: "db1"}})
	require.NoError(t, err)
	blk4 := manifest.BlockID(strings.Repeat("e", 16))
	svc.containers["plain"].manifest.DBs[0].BlocksOrig = []manifest.BlockID{blk4}
	svc.sessions[s1.ID].db = &svc.containers["plain"].manifest.DBs[0]
	pf, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Prefetch, Body: protocol.PrefetchBody{Requests: 1}})
	require.NoError(t, err)
	require.Equal(t, uint32(14), pf.Body.(protocol.PrefetchReplyBody).ErrCode)

	// Re-open s1 and close mid-flight during CommandPoll.
	_, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "plain", Database: "db1"}})
	require.NoError(t, err)
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			svc.mu.Lock()
			delete(svc.sessions, s1.ID)
			svc.mu.Unlock()
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(updatedRaw))}, nil
		},
	}
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Command, Body: protocol.CommandBody{Cmd: protocol.CommandPoll}})
	require.NoError(t, err)
	require.Equal(t, uint32(14), rep.Body.(protocol.ReplyBody).ErrCode)

	// Secure container + Pass closed mid-flight.
	currentBackend = b
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c", Alias: "sec", Flags: protocol.AttachSecure}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), rep.Body.(protocol.ReplyBody).ErrCode)
	_, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "sec", Database: "db1"}})
	require.NoError(t, err)
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			svc.mu.Lock()
			delete(svc.sessions, s1.ID)
			svc.mu.Unlock()
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(manRaw))}, nil
		},
	}
	pr, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Pass, Body: protocol.PassBody{Auth: "ok"}})
	require.NoError(t, err)
	require.Equal(t, uint32(14), pr.Body.(protocol.PassReplyBody).ErrCode)

	// 8. CommandPoll PutContainer error after closing underlying cache file,
	//    and attach mid-flight shutdown + Handle after Shutdown.
	_, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "plain", Database: "db1"}})
	require.NoError(t, err)
	require.NoError(t, svc.cache.Close())
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(updatedRaw))}, nil
		},
	}
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Command, Body: protocol.CommandBody{Cmd: protocol.CommandPoll}})
	require.NoError(t, err)
	require.Equal(t, uint32(10), rep.Body.(protocol.ReplyBody).ErrCode)

	// Shutdown mid-flight during attach.
	svc2, err := New(ctx, t.TempDir(), 4096, 8192, openServiceDB, factory)
	require.NoError(t, err)
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			_ = svc2.Shutdown()
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(manRaw))}, nil
		},
	}
	rep, err = svc2.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c", Alias: "shut"}})
	require.NoError(t, err)
	require.Equal(t, uint32(1), rep.Body.(protocol.ReplyBody).ErrCode)

	// Handle after Shutdown returns error.
	_, err = svc2.Handle(ctx, s1, protocol.Message{Type: protocol.Detach, Body: protocol.DetachBody{Name: "shut"}})
	require.Error(t, err)
}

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
	"github.com/eslizn/cbs/internal/daemon/cachefile"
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

func TestService_Batch2Regressions(t *testing.T) {
	ctx := context.Background()
	bdir := t.TempDir()
	b, err := fsbk.New(bdir)
	require.NoError(t, err)

	blk := manifest.BlockID(bytes.Repeat([]byte{0x11}, 16))
	_, err = b.Put(ctx, blk.Filename(), bytes.NewReader(make([]byte, 4096)), backend.PutOptions{})
	require.NoError(t, err)
	man := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 2,
		DBs: []manifest.DB{
			{DbID: 1, Version: 1, Name: "db1", Deleted: true},
			{DbID: 2, Version: 1, Name: "db1", BlocksOrig: []manifest.BlockID{blk}},
		},
	}
	manRaw, err := man.Encode()
	require.NoError(t, err)
	_, err = b.Put(ctx, manifest.ManifestFile, bytes.NewReader(manRaw), backend.PutOptions{})
	require.NoError(t, err)

	var currentBackend backend.Backend = b
	factory := func(context.Context, string, string, string, string) (backend.Backend, error) {
		return currentBackend, nil
	}
	svc, err := New(ctx, t.TempDir(), 4096, 8192, openServiceDB, factory)
	require.NoError(t, err)
	defer svc.Shutdown()

	s1 := &server.Session{ID: 1}
	rep, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c1", Alias: "a1", Auth: "auth1"}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), rep.Body.(protocol.ReplyBody).ErrCode)

	// 1. AttachIfNot with mismatched target container/storage -> error 5.
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "other", Alias: "a1", Flags: protocol.AttachIfNot}})
	require.NoError(t, err)
	require.Equal(t, uint32(5), rep.Body.(protocol.ReplyBody).ErrCode)

	// 2. AttachIfNot with changed Auth probes manifest: probe failure -> error 23 (live backend preserved);
	//    container detached mid-probe -> error 14.
	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			return nil, errors.New("bad auth")
		},
	}
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c1", Alias: "a1", Auth: "bad", Flags: protocol.AttachIfNot}})
	require.NoError(t, err)
	require.Equal(t, uint32(23), rep.Body.(protocol.ReplyBody).ErrCode)

	currentBackend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			svc.mu.Lock()
			delete(svc.containers, "a1")
			svc.mu.Unlock()
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(manRaw))}, nil
		},
	}
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c1", Alias: "a1", Auth: "auth2", Flags: protocol.AttachIfNot}})
	require.NoError(t, err)
	require.Equal(t, uint32(14), rep.Body.(protocol.ReplyBody).ErrCode)

	// 3. Re-attach as Secure, test hello with missing DB (error 14), active DB after deleted tombstone,
	//    secure Read + bcv_block vtab, and prefetch concurrent DB swap.
	currentBackend = b
	rep, err = svc.Handle(ctx, s1, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c1", Alias: "sec1", Auth: "auth1", Flags: protocol.AttachSecure}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), rep.Body.(protocol.ReplyBody).ErrCode)

	hMissing, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "sec1", Database: "nope"}})
	require.NoError(t, err)
	require.Equal(t, uint32(14), hMissing.Body.(protocol.HelloReplyBody).ErrCode)

	hOK, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "sec1", Database: "db1"}})
	require.NoError(t, err)
	require.Equal(t, uint64(2), hOK.Body.(protocol.HelloReplyBody).DBID)

	rr, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 0}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), rr.Body.(protocol.ReadReplyBody).ErrCode)

	vt, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.VTab, Body: protocol.VTabBody{Name: "bcv_block", Container: "sec1", Database: "db1"}})
	require.NoError(t, err)
	require.NotEmpty(t, vt.Body.(protocol.VTabReplyBody).Data)

	// Prefetch when concurrent CommandPoll swaps st.db to a new *manifest.DB pointer mid-fetch.
	blk2 := manifest.BlockID(bytes.Repeat([]byte{0x22}, 16))
	svc.mu.Lock()
	svc.sessions[s1.ID].db = &manifest.DB{DbID: 2, Version: 1, Name: "db1", BlocksOrig: []manifest.BlockID{blk2}}
	svc.sessions[s1.ID].container.backend = &hookBackend{
		Backend: b,
		onGet: func(string) (*backend.Object, error) {
			svc.mu.Lock()
			svc.sessions[s1.ID].db = &manifest.DB{DbID: 2, Version: 2, Name: "db1", BlocksOrig: []manifest.BlockID{blk}}
			svc.mu.Unlock()
			return &backend.Object{Body: io.NopCloser(bytes.NewReader(make([]byte, 4096)))}, nil
		},
	}
	svc.mu.Unlock()
	pf, err := svc.Handle(ctx, s1, protocol.Message{Type: protocol.Prefetch, Body: protocol.PrefetchBody{Requests: 1}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), pf.Body.(protocol.PrefetchReplyBody).ErrCode)
}

func TestService_BlockSizeAutoAdoptAndPersistence(t *testing.T) {
	ctx := context.Background()

	// Negative block size rejected.
	_, err := New(ctx, t.TempDir(), -1, 4096, openServiceDB, nil)
	require.Error(t, err)

	// Build two FS containers: 8192-byte and 4096-byte block sizes.
	dir8k := t.TempDir()
	b8k, err := fsbk.New(dir8k)
	require.NoError(t, err)
	blk8k := manifest.BlockID(bytes.Repeat([]byte{0x88}, 16))
	_, err = b8k.Put(ctx, blk8k.Filename(), bytes.NewReader(make([]byte, 8192)), backend.PutOptions{ContentLength: 8192})
	require.NoError(t, err)
	man8k := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 8192, NameBytes: 16, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "db8k", BlocksOrig: []manifest.BlockID{blk8k}}},
	}
	enc8k, err := man8k.Encode()
	require.NoError(t, err)
	_, err = b8k.Put(ctx, manifest.ManifestFile, bytes.NewReader(enc8k), backend.PutOptions{ContentLength: int64(len(enc8k))})
	require.NoError(t, err)

	dir4k := t.TempDir()
	b4k, err := fsbk.New(dir4k)
	require.NoError(t, err)
	man4k := &manifest.Manifest{
		Version: manifest.Version, BlockSize: 4096, NameBytes: 16, MaxDbID: 1,
		DBs: []manifest.DB{{DbID: 1, Version: 1, Name: "db4k"}},
	}
	enc4k, err := man4k.Encode()
	require.NoError(t, err)
	_, err = b4k.Put(ctx, manifest.ManifestFile, bytes.NewReader(enc4k), backend.PutOptions{ContentLength: int64(len(enc4k))})
	require.NoError(t, err)

	factory := func(_ context.Context, _, _, container, _ string) (backend.Backend, error) {
		if container == "c8k" {
			return b8k, nil
		}
		return b4k, nil
	}

	// Auto-adopt starts at DefaultBlockSize and switches to 8192 on first attach.
	cacheDir := t.TempDir()
	svc, err := New(ctx, cacheDir, 0, 32768, openServiceDB, factory)
	require.NoError(t, err)
	require.Equal(t, int64(manifest.DefaultBlockSize), svc.BlockSize())

	s := &server.Session{ID: 1}
	resp, err := svc.Handle(ctx, s, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c8k", Alias: "c8k"}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), resp.Body.(protocol.ReplyBody).ErrCode)
	require.Equal(t, int64(8192), svc.BlockSize())

	// Second container with 4096 block size is rejected.
	resp, err = svc.Handle(ctx, s, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c4k", Alias: "c4k"}})
	require.NoError(t, err)
	require.NotEqual(t, uint32(0), resp.Body.(protocol.ReplyBody).ErrCode)

	// Read from adopted 8192-byte container works.
	hr, err := svc.Handle(ctx, s, protocol.Message{Type: protocol.Hello, Body: protocol.HelloBody{Container: "c8k", Database: "db8k"}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), hr.Body.(protocol.HelloReplyBody).ErrCode)
	rr, err := svc.Handle(ctx, s, protocol.Message{Type: protocol.Read, Body: protocol.ReadBody{Block: 0}})
	require.NoError(t, err)
	require.Equal(t, uint32(0), rr.Body.(protocol.ReadReplyBody).ErrCode)
	require.NoError(t, svc.Shutdown())

	// Restart with explicit mismatched blockSize fails.
	_, err = New(ctx, cacheDir, 4096, 32768, openServiceDB, factory)
	require.ErrorContains(t, err, "does not match existing cache block size")

	// Restart with auto (0) restores persisted 8192.
	svc2, err := New(ctx, cacheDir, 0, 32768, openServiceDB, factory)
	require.NoError(t, err)
	require.Equal(t, int64(8192), svc2.BlockSize())
	require.NoError(t, svc2.Shutdown())

	// Legacy cache dir: remove config['blocksize'] while container row remains -> recovers 8192 and re-persists.
	db, err := openServiceDB(ctx, cacheDir+"/"+cachefile.DatabaseName)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM config WHERE k='blocksize'`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	svc3, err := New(ctx, cacheDir, 0, 32768, openServiceDB, factory)
	require.NoError(t, err)
	require.Equal(t, int64(8192), svc3.BlockSize())
	require.NoError(t, svc3.Shutdown())

	// Corrupt config['blocksize'] fails New.
	badDir := t.TempDir()
	dbBad, err := openServiceDB(ctx, badDir+"/"+cachefile.DatabaseName)
	require.NoError(t, err)
	_, err = dbBad.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS config(k TEXT PRIMARY KEY, v)`)
	require.NoError(t, err)
	_, err = dbBad.ExecContext(ctx, `INSERT INTO config(k,v) VALUES('blocksize','oops')`)
	require.NoError(t, err)
	require.NoError(t, dbBad.Close())
	_, err = New(ctx, badDir, 0, 32768, openServiceDB, factory)
	require.Error(t, err)

	// Config write failure fails New (explicit block size) and attach (auto-adopt).
	trigDir := t.TempDir()
	dbTrig, err := openServiceDB(ctx, trigDir+"/"+cachefile.DatabaseName)
	require.NoError(t, err)
	_, err = dbTrig.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS config(k TEXT PRIMARY KEY, v)`)
	require.NoError(t, err)
	_, err = dbTrig.ExecContext(ctx, `CREATE TRIGGER block_cfg BEFORE INSERT ON config WHEN NEW.k = 'blocksize' BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
	require.NoError(t, err)
	require.NoError(t, dbTrig.Close())

	_, err = New(ctx, trigDir, 4096, 32768, openServiceDB, factory)
	require.ErrorContains(t, err, "blocked")

	svcTrig, err := New(ctx, trigDir, 0, 32768, openServiceDB, factory)
	require.NoError(t, err)
	resp, err = svcTrig.Handle(ctx, s, protocol.Message{Type: protocol.Attach, Body: protocol.AttachBody{Storage: "fs", Container: "c8k", Alias: "c8k"}})
	require.NoError(t, err)
	require.Equal(t, uint32(10), resp.Body.(protocol.ReplyBody).ErrCode)
	require.NoError(t, svcTrig.Shutdown())
}

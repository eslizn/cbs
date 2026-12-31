// Package service connects the official daemon protocol to CBS manifests,
// cloud backends and the persistent cache manager.
package service

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/cachefile"
	"github.com/eslizn/cbs/internal/daemon/protocol"
	"github.com/eslizn/cbs/internal/daemon/server"
)

type BackendFactory func(context.Context, string, string, string, string) (backend.Backend, error)

type Service struct {
	mu               sync.Mutex
	blockSize        int64
	blockSizePending bool
	backends         BackendFactory
	cache            *cachefile.CacheFile
	manager          *cachefile.Manager
	containers       map[string]*containerState
	sessions         map[uint64]*sessionState
	httpLog          []httpLogEntry
	nextLogID        int64
	httpLogMax       int
	httpLogTimeout   time.Duration
	httpLogDisabled  bool
}

// Options configures optional daemon runtime parameters.
type Options struct {
	HTTPLogTimeout  time.Duration // default 3600s; < 0 disables expiration
	HTTPLogMax      int           // default 1000
	HTTPLogDisabled bool          // true disables HTTP logging
}

const (
	defaultHTTPLogTimeout = 3600 * time.Second
	defaultHTTPLogMax     = 1000
)

func (s *Service) BlockSize() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blockSize
}

type httpLogEntry struct {
	id       int64
	start    time.Time
	end      time.Time
	method   string
	client   string
	logmsg   string
	uri      string
	httpcode int64
}

type containerState struct {
	alias    string
	storage  string
	account  string
	remote   string
	auth     string
	backend  backend.Backend
	manifest *manifest.Manifest
	secure   bool
	key      []byte
}

type sessionState struct {
	container    *containerState
	db           *manifest.DB
	leases       []*cachefile.Lease
	clientName   string
	prefetchNext int
}

func New(ctx context.Context, dir string, blockSize, maxCacheBytes int64, openDB cachefile.DBOpener, factory BackendFactory) (*Service, error) {
	return NewWithOptions(ctx, dir, blockSize, maxCacheBytes, openDB, factory, Options{})
}

func NewWithOptions(ctx context.Context, dir string, blockSize, maxCacheBytes int64, openDB cachefile.DBOpener, factory BackendFactory, opts Options) (*Service, error) {
	if blockSize < 0 {
		return nil, errors.New("cloudsqlite daemon: block size must not be negative")
	}
	autoBlockSize := blockSize == 0
	openBlockSize := blockSize
	if autoBlockSize {
		openBlockSize = int64(manifest.DefaultBlockSize)
	}
	cf, err := cachefile.Open(ctx, dir, openBlockSize, openDB)
	if err != nil {
		return nil, err
	}
	persistedBS, hasPersisted, err := cf.ConfigInt(ctx, "blocksize")
	if err != nil {
		cf.Close()
		return nil, err
	}
	if hasPersisted && persistedBS > 0 {
		if autoBlockSize {
			openBlockSize = persistedBS
			cf.SetBlockSize(openBlockSize)
			autoBlockSize = false
		} else if openBlockSize != persistedBS {
			cf.Close()
			return nil, fmt.Errorf("cloudsqlite daemon: block size %d does not match existing cache block size %d", openBlockSize, persistedBS)
		}
	}
	m, err := cachefile.NewManager(cf, maxCacheBytes)
	if err != nil {
		cf.Close()
		return nil, err
	}
	m.SetSoftLimit(true)
	logTimeout := opts.HTTPLogTimeout
	if logTimeout == 0 {
		logTimeout = defaultHTTPLogTimeout
	}
	logMax := opts.HTTPLogMax
	if logMax <= 0 && !opts.HTTPLogDisabled {
		logMax = defaultHTTPLogMax
	}
	s := &Service{
		blockSize:       openBlockSize,
		backends:        factory,
		cache:           cf,
		manager:         m,
		containers:      make(map[string]*containerState),
		sessions:        make(map[uint64]*sessionState),
		httpLogMax:      logMax,
		httpLogTimeout:  logTimeout,
		httpLogDisabled: opts.HTTPLogDisabled,
	}
	metas, err := cf.ListContainers(ctx)
	if err != nil {
		cf.Close()
		return nil, err
	}
	for _, meta := range metas {
		man, err := manifest.Decode(meta.Manifest)
		if err != nil {
			cf.Close()
			return nil, fmt.Errorf("cloudsqlite daemon: restore container %q: %w", meta.Name, err)
		}
		if autoBlockSize {
			s.blockSize = int64(man.BlockSize)
			m.ResizeBlockSize(s.blockSize)
			autoBlockSize = false
		}
		st := &containerState{alias: meta.Name, storage: meta.Storage, account: meta.User, remote: meta.Container, manifest: man, secure: meta.Secure}
		if meta.Secure {
			st.key = make([]byte, protocol.LocalKeySize)
			_, _ = rand.Read(st.key)
		}
		s.containers[meta.Name] = st
	}
	if !autoBlockSize && !hasPersisted {
		if err := cf.SetConfigInt(ctx, "blocksize", s.blockSize); err != nil {
			cf.Close()
			return nil, err
		}
	}
	s.blockSizePending = autoBlockSize && m.Empty()
	return s, nil
}

func (s *Service) Shutdown() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.sessions {
		release(st)
	}
	s.sessions = nil
	s.containers = nil
	return s.cache.Close()
}

func (s *Service) Handle(ctx context.Context, session *server.Session, request protocol.Message) (*protocol.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.containers == nil || s.sessions == nil {
		return nil, errors.New("cloudsqlite daemon: service shut down")
	}
	switch request.Type {
	case protocol.Attach:
		return s.attach(ctx, request.Body.(protocol.AttachBody))
	case protocol.Detach:
		return s.detach(request.Body.(protocol.DetachBody))
	case protocol.Hello:
		return s.hello(session.ID, request.Body.(protocol.HelloBody))
	case protocol.Read:
		return s.read(ctx, session.ID, request.Body.(protocol.ReadBody))
	case protocol.Pass:
		return s.pass(ctx, session.ID, request.Body.(protocol.PassBody))
	case protocol.Prefetch:
		return s.prefetch(ctx, session.ID, request.Body.(protocol.PrefetchBody))
	case protocol.Command:
		return s.command(ctx, session.ID, request.Body.(protocol.CommandBody))
	case protocol.End:
		release(s.sessions[session.ID])
		if st := s.sessions[session.ID]; st != nil {
			st.prefetchNext = 0
		}
		return nil, nil
	case protocol.VTab:
		return s.vtab(request.Body.(protocol.VTabBody))
	default:
		return nil, fmt.Errorf("cloudsqlite daemon: unsupported message type 0x%08x", request.Type)
	}
}

func (s *Service) Close(session *server.Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.sessions[session.ID]; st != nil {
		release(st)
		delete(s.sessions, session.ID)
	}
}

func (s *Service) attach(ctx context.Context, req protocol.AttachBody) (*protocol.Message, error) {
	if s.backends == nil {
		return reply(1, "backend factory is not configured"), nil
	}
	if req.Alias == "" {
		req.Alias = req.Container
	}
	if existing, ok := s.containers[req.Alias]; ok {
		if req.Flags&protocol.AttachIfNot != 0 {
			if existing.storage != req.Storage || existing.remote != req.Container {
				return reply(5, "container alias already attached to a different target"), nil
			}
			wantSecure := req.Flags&protocol.AttachSecure != 0
			if wantSecure != existing.secure {
				return reply(5, "container encryption mode mismatch"), nil
			}
			// ATTACH_IFNOT is also the reconnect path after daemon restart.
			// Refresh the backend handle with the caller's current
			// credentials; probe before overwriting a live backend with new auth.
			b, backendErr := s.backends(ctx, req.Storage, req.Account, req.Container, req.Auth)
			if backendErr != nil {
				return reply(23, backendErr.Error()), nil
			}
			if existing.backend != nil && req.Auth != existing.auth {
				if _, _, probeErr := s.backendReadAll(ctx, b, manifest.ManifestFile, "attach"); probeErr != nil {
					return reply(23, probeErr.Error()), nil
				}
				if s.containers == nil || s.containers[req.Alias] != existing {
					return reply(14, "container detached"), nil
				}
			}
			existing.backend = b
			existing.auth = req.Auth
			return &protocol.Message{Type: protocol.Reply, Body: protocol.ReplyBody{BlockSize: uint32(existing.manifest.BlockSize)}}, nil
		}
		return reply(5, "container already attached"), nil
	}
	b, err := s.backends(ctx, req.Storage, req.Account, req.Container, req.Auth)
	if err != nil {
		return reply(1, err.Error()), nil
	}
	data, etag, err := s.backendReadAll(ctx, b, manifest.ManifestFile, "attach")
	if err != nil {
		return reply(1, err.Error()), nil
	}
	if s.containers == nil {
		return reply(1, "service shut down"), nil
	}
	if _, ok := s.containers[req.Alias]; ok {
		return reply(5, "container already attached"), nil
	}
	man, err := manifest.Decode(data)
	if err != nil {
		return reply(11, err.Error()), nil
	}
	if s.blockSizePending {
		if err := s.cache.SetConfigInt(ctx, "blocksize", int64(man.BlockSize)); err != nil {
			return reply(10, err.Error()), nil
		}
		s.blockSize = int64(man.BlockSize)
		s.manager.ResizeBlockSize(s.blockSize)
		s.blockSizePending = false
	}
	if int64(man.BlockSize) != s.blockSize {
		return reply(11, fmt.Sprintf("manifest block size %d does not match cache block size %d", man.BlockSize, s.blockSize)), nil
	}
	state := &containerState{alias: req.Alias, storage: req.Storage, account: req.Account, remote: req.Container, auth: req.Auth, backend: b, manifest: man}
	if req.Flags&protocol.AttachSecure != 0 {
		state.secure = true
		state.key = make([]byte, protocol.LocalKeySize)
		if _, err := rand.Read(state.key); err != nil {
			return reply(7, err.Error()), nil
		}
	}
	if err := s.cache.PutContainer(ctx, cachefile.ContainerMeta{Name: req.Alias, Storage: req.Storage, User: req.Account, Container: req.Container, Manifest: data, ETag: string(etag), Secure: state.secure}); err != nil {
		return reply(10, err.Error()), nil
	}
	s.containers[req.Alias] = state
	return &protocol.Message{Type: protocol.Reply, Body: protocol.ReplyBody{BlockSize: uint32(man.BlockSize)}}, nil
}

func (s *Service) detach(req protocol.DetachBody) (*protocol.Message, error) {
	for _, st := range s.sessions {
		if st.container != nil && st.container.alias == req.Name {
			return reply(5, "container is busy"), nil
		}
	}
	if _, ok := s.containers[req.Name]; !ok {
		return reply(1, "container not attached"), nil
	}
	delete(s.containers, req.Name)
	if err := s.cache.DeleteContainer(context.Background(), req.Name); err != nil {
		return reply(10, err.Error()), nil
	}
	return reply(0, ""), nil
}

func (s *Service) hello(id uint64, req protocol.HelloBody) (*protocol.Message, error) {
	c := s.containers[req.Container]
	if c == nil {
		return &protocol.Message{Type: protocol.HelloReply, Body: protocol.HelloReplyBody{ErrCode: 14, ErrMsg: "container not attached"}}, nil
	}
	var db *manifest.DB
	if req.Database != "" {
		db = c.manifest.FindActiveDBByName(req.Database)
		if db == nil {
			return &protocol.Message{Type: protocol.HelloReply, Body: protocol.HelloReplyBody{ErrCode: 14, ErrMsg: "database not found"}}, nil
		}
	}
	release(s.sessions[id])
	s.sessions[id] = &sessionState{container: c, db: db}
	reply := protocol.HelloReplyBody{Storage: c.storage, Account: c.account, Container: c.remote, BlockSize: c.manifest.BlockSize}
	if c.secure {
		reply.Encrypted = 1
	}
	if db != nil {
		reply.DBID = uint64(db.DbID)
	}
	return &protocol.Message{Type: protocol.HelloReply, Body: reply}, nil
}

func (s *Service) read(ctx context.Context, id uint64, req protocol.ReadBody) (*protocol.Message, error) {
	st := s.sessions[id]
	if st == nil || st.db == nil || st.container == nil {
		return readReply(14, "database session not open", nil), nil
	}
	if int(req.Block) >= len(st.db.BlocksOrig) {
		return readReply(11, "block out of range", nil), nil
	}
	release(st)
	reqIdx := int(req.Block)
	reqBlockID := st.db.BlocksOrig[reqIdx]
	meta := cachefile.BlockMeta{Position: -1, BlockID: append([]byte(nil), reqBlockID...), Database: int64(st.db.DbID), DBPos: int64(reqIdx), DBVersion: int64(st.db.Version)}
	fetch := func(ctx context.Context) ([]byte, error) {
		if st.container.backend == nil {
			return nil, errors.New("cloudsqlite daemon: backend authentication required")
		}
		data, _, err := s.backendReadAll(ctx, st.container.backend, reqBlockID.Filename(), st.clientName)
		return data, err
	}
	var lease *cachefile.Lease
	var err error
	var sessKey []byte
	if st.container.secure {
		sessKey = st.container.key
		lease, err = s.manager.EnsureSecure(ctx, meta, sessKey, fetch)
	} else {
		lease, err = s.manager.Ensure(ctx, meta, fetch)
	}
	if err != nil {
		return readReply(10, err.Error(), nil), nil
	}
	if s.sessions == nil || s.sessions[id] != st || st.db == nil {
		lease.Release()
		return readReply(14, "database session closed", nil), nil
	}
	st.leases = append(st.leases, lease)
	for i, blockID := range st.db.BlocksOrig {
		if i == reqIdx {
			continue
		}
		if _, ok := s.manager.PositionWithKey(blockID, sessKey); ok {
			if sibLease, err := s.manager.AcquireWithKey(ctx, blockID, sessKey); err == nil {
				st.leases = append(st.leases, sibLease)
			}
		}
	}
	mapSlots := make([]uint32, len(st.db.BlocksOrig))
	for i, blockID := range st.db.BlocksOrig {
		if pos, ok := s.manager.PositionWithKey(blockID, sessKey); ok {
			mapSlots[i] = uint32(pos + 1)
		}
	}
	return &protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{Blocks: mapSlots}}, nil
}

func (s *Service) pass(ctx context.Context, id uint64, req protocol.PassBody) (*protocol.Message, error) {
	st := s.sessions[id]
	if st == nil || st.container == nil || !st.container.secure {
		return &protocol.Message{Type: protocol.PassReply, Body: protocol.PassReplyBody{ErrCode: 8, ErrMsg: "secure container is not open"}}, nil
	}
	if s.backends == nil {
		return &protocol.Message{Type: protocol.PassReply, Body: protocol.PassReplyBody{ErrCode: 1, ErrMsg: "backend factory is not configured"}}, nil
	}
	b, err := s.backends(ctx, st.container.storage, st.container.account, st.container.remote, req.Auth)
	if err != nil {
		return &protocol.Message{Type: protocol.PassReply, Body: protocol.PassReplyBody{ErrCode: 23, ErrMsg: err.Error()}}, nil
	}
	if _, _, err := s.backendReadAll(ctx, b, manifest.ManifestFile, st.clientName); err != nil {
		return &protocol.Message{Type: protocol.PassReply, Body: protocol.PassReplyBody{ErrCode: 23, ErrMsg: err.Error()}}, nil
	}
	if s.sessions == nil || s.sessions[id] != st {
		return &protocol.Message{Type: protocol.PassReply, Body: protocol.PassReplyBody{ErrCode: 14, ErrMsg: "database session closed"}}, nil
	}
	st.container.backend = b
	st.container.auth = req.Auth
	var key [protocol.LocalKeySize]byte
	copy(key[:], st.container.key)
	return &protocol.Message{Type: protocol.PassReply, Body: protocol.PassReplyBody{Key: key}}, nil
}

func (s *Service) command(ctx context.Context, id uint64, req protocol.CommandBody) (*protocol.Message, error) {
	st := s.sessions[id]
	if st == nil || st.container == nil {
		return reply(14, "database session not open"), nil
	}
	switch req.Cmd {
	case protocol.CommandClient:
		st.clientName = req.Auth
		return reply(0, ""), nil
	case protocol.CommandPoll:
		if s.backends == nil {
			return reply(1, "backend factory is not configured"), nil
		}
		b, err := s.backends(ctx, st.container.storage, st.container.account, st.container.remote, req.Auth)
		if err != nil {
			return reply(23, err.Error()), nil
		}
		data, etag, err := s.backendReadAll(ctx, b, manifest.ManifestFile, st.clientName)
		if err != nil {
			return reply(10, err.Error()), nil
		}
		if s.sessions == nil || s.sessions[id] != st || s.containers == nil {
			return reply(14, "database session closed"), nil
		}
		man, err := manifest.Decode(data)
		if err != nil {
			return reply(11, err.Error()), nil
		}
		if int64(man.BlockSize) != s.blockSize {
			return reply(11, fmt.Sprintf("manifest block size %d does not match cache block size %d", man.BlockSize, s.blockSize)), nil
		}
		if err := s.cache.PutContainer(ctx, cachefile.ContainerMeta{Name: st.container.alias, Storage: st.container.storage, User: st.container.account, Container: st.container.remote, Manifest: data, ETag: string(etag), Secure: st.container.secure}); err != nil {
			return reply(10, err.Error()), nil
		}
		st.container.backend = b
		st.container.auth = req.Auth
		st.container.manifest = man
		for _, sess := range s.sessions {
			if sess.container == st.container && sess.db != nil {
				sess.db = man.FindActiveDBByName(sess.db.Name)
				sess.prefetchNext = 0
			}
		}
		return reply(0, ""), nil
	default:
		return reply(1, "unsupported daemon command"), nil
	}
}

// prefetch follows the official daemon's sequential, best-effort behavior.
// It does not pin blocks for the client transaction: only READ does that.
// Requests already resident in the shared cache are counted as no-ops.
func (s *Service) prefetch(ctx context.Context, id uint64, req protocol.PrefetchBody) (*protocol.Message, error) {
	st := s.sessions[id]
	if st == nil || st.container == nil || st.db == nil {
		return &protocol.Message{Type: protocol.PrefetchReply, Body: protocol.PrefetchReplyBody{ErrCode: 14, ErrMsg: "database session not open"}}, nil
	}
	limit := int(req.Requests)
	if limit <= 0 {
		return &protocol.Message{Type: protocol.PrefetchReply, Body: protocol.PrefetchReplyBody{}}, nil
	}
	origDB := st.db
	blocks := origDB.BlocksOrig
	if st.prefetchNext >= len(blocks) {
		return &protocol.Message{Type: protocol.PrefetchReply, Body: protocol.PrefetchReplyBody{ErrCode: protocol.SQLiteDone}}, nil
	}
	end := st.prefetchNext + limit
	if end > len(blocks) {
		end = len(blocks)
	}
	for i := st.prefetchNext; i < end; i++ {
		blockID := blocks[i]
		meta := cachefile.BlockMeta{Position: -1, BlockID: append([]byte(nil), blockID...), Database: int64(origDB.DbID), DBPos: int64(i), DBVersion: int64(origDB.Version)}
		fetch := func(ctx context.Context) ([]byte, error) {
			if st.container.backend == nil {
				return nil, errors.New("cloudsqlite daemon: backend authentication required")
			}
			data, _, err := s.backendReadAll(ctx, st.container.backend, blockID.Filename(), st.clientName)
			return data, err
		}
		var lease *cachefile.Lease
		var err error
		if st.container.secure {
			lease, err = s.manager.EnsureSecure(ctx, meta, st.container.key, fetch)
		} else {
			lease, err = s.manager.Ensure(ctx, meta, fetch)
		}
		if err != nil {
			return &protocol.Message{Type: protocol.PrefetchReply, Body: protocol.PrefetchReplyBody{ErrCode: 10, ErrMsg: err.Error()}}, nil
		}
		lease.Release()
		if s.sessions == nil || s.sessions[id] != st || st.db == nil {
			return &protocol.Message{Type: protocol.PrefetchReply, Body: protocol.PrefetchReplyBody{ErrCode: 14, ErrMsg: "database session closed"}}, nil
		}
		if st.db != origDB {
			return &protocol.Message{Type: protocol.PrefetchReply, Body: protocol.PrefetchReplyBody{}}, nil
		}
	}
	st.prefetchNext = end
	code := uint32(0)
	if st.prefetchNext >= len(blocks) {
		code = protocol.SQLiteDone
	}
	return &protocol.Message{Type: protocol.PrefetchReply, Body: protocol.PrefetchReplyBody{ErrCode: code, OnDemand: 0, Outstanding: 0}}, nil
}

func (s *Service) vtab(req protocol.VTabBody) (*protocol.Message, error) {
	data, err := s.vtabData(req)
	if err != nil {
		return nil, err
	}
	return &protocol.Message{Type: protocol.VTabReply, Body: protocol.VTabReplyBody{Data: data, Version: 2}}, nil
}

func (s *Service) vtabData(req protocol.VTabBody) ([]byte, error) {
	var b vtabBuilder
	switch req.Name {
	case "bcv_container":
		for _, c := range s.containers {
			if req.Container != "" && req.Container != c.alias {
				continue
			}
			b.str(c.alias)
			b.str(c.storage)
			b.str(c.account)
			b.str(c.remote)
			b.u32(0)
		}
	case "bcv_database":
		for _, c := range s.containers {
			if req.Container != "" && req.Container != c.alias {
				continue
			}
			var ckey []byte
			if c.secure {
				ckey = c.key
			}
			for i := range c.manifest.DBs {
				db := &c.manifest.DBs[i]
				if req.Database != "" && req.Database != db.Name {
					continue
				}
				nCache := uint32(0)
				for _, id := range db.BlocksOrig {
					if _, ok := s.manager.PositionWithKey(id, ckey); ok {
						nCache++
					}
				}
				state := ""
				if db.Deleted {
					state = "deleted"
				}
				clients, readers := s.dbClientCounts(c.alias, db.Name)
				b.str(c.alias)
				b.str(db.Name)
				b.u32(uint32(len(db.BlocksOrig)))
				b.u32(nCache)
				b.u32(0)
				b.u32(0)
				b.str(state)
				b.u32(uint32(clients))
				b.u32(0)
				b.u32(uint32(readers))
			}
		}
	case "bcv_block":
		for _, c := range s.containers {
			if req.Container != "" && req.Container != c.alias {
				continue
			}
			var ckey []byte
			if c.secure {
				ckey = c.key
			}
			for i := range c.manifest.DBs {
				db := &c.manifest.DBs[i]
				if req.Database != "" && req.Database != db.Name {
					continue
				}
				for blockNo, id := range db.BlocksOrig {
					cached := uint32(0)
					if _, ok := s.manager.PositionWithKey(id, ckey); ok {
						cached = 1
					}
					b.str(c.alias)
					b.str(db.Name)
					b.u32(uint32(blockNo))
					b.blob(id)
					b.u32(cached)
					b.u32(0)
				}
			}
		}
	case "bcv_http_log":
		s.pruneHTTPLogLocked(time.Now())
		for _, entry := range s.httpLog {
			b.u64(uint64(entry.id))
			b.u64(uint64(sqliteTimestamp(entry.start)))
			b.u64(uint64(sqliteTimestamp(entry.end)))
			b.str(entry.method)
			b.str(entry.client)
			b.str(entry.logmsg)
			b.str(entry.uri)
			b.u32(uint32(entry.httpcode))
		}
	case "bcv_stat":
		slots, resident, pinned := s.manager.Stats()
		b.str("nlock")
		b.u64(uint64(pinned))
		b.str("ncache")
		b.u64(uint64(slots))
		b.str("cachesize")
		b.u64(uint64(slots))
		b.str("memory_used")
		b.u64(0)
		b.str("memory_highwater")
		b.u64(0)
		b.str("memory_manifest")
		b.u64(uint64(len(s.containers)))
		b.str("memory_client_manifest")
		b.u64(0)
		b.str("memory_client_array")
		b.u64(uint64(resident))
	default:
		return nil, fmt.Errorf("cloudsqlite daemon: unsupported virtual table %q", req.Name)
	}
	return b.data, nil
}

func (s *Service) pruneHTTPLogLocked(now time.Time) {
	if s.httpLogDisabled {
		s.httpLog = nil
		return
	}
	if s.httpLogTimeout > 0 && len(s.httpLog) > 0 {
		cutoff := now.Add(-s.httpLogTimeout)
		drop := 0
		for drop < len(s.httpLog) && s.httpLog[drop].end.Before(cutoff) {
			drop++
		}
		if drop > 0 {
			s.httpLog = s.httpLog[drop:]
		}
	}
	maxEntries := s.httpLogMax
	if maxEntries <= 0 {
		maxEntries = defaultHTTPLogMax
	}
	if len(s.httpLog) > maxEntries {
		s.httpLog = s.httpLog[len(s.httpLog)-maxEntries:]
	}
}

func sqliteTimestamp(t time.Time) int64 {
	const julianUnixEpochMs = int64(24405875) * 86400000 / 10
	return julianUnixEpochMs + t.UnixMilli()
}

func (s *Service) backendReadAll(ctx context.Context, b backend.Backend, key, clientName string) ([]byte, backend.ETag, error) {
	// Handle holds s.mu when calling this helper. Release it while the
	// backend performs network I/O and body streaming so other sessions
	// can make progress concurrently.
	s.mu.Unlock()
	start := time.Now()
	obj, err := b.Get(ctx, key)
	var data []byte
	var etag backend.ETag
	if err == nil {
		etag = obj.ETag
		data, err = io.ReadAll(obj.Body)
		_ = obj.Body.Close()
	}
	end := time.Now()
	s.mu.Lock()
	if !s.httpLogDisabled {
		s.nextLogID++
		entry := httpLogEntry{id: s.nextLogID, start: start, end: end, method: "GET", client: clientName, uri: key}
		if err == nil {
			entry.httpcode = 200
		} else if errors.Is(err, backend.ErrNotFound) {
			entry.httpcode = 404
		} else {
			entry.httpcode = 500
		}
		s.httpLog = append(s.httpLog, entry)
		s.pruneHTTPLogLocked(end)
	}
	return data, etag, err
}

func (s *Service) dbClientCounts(alias, database string) (clients, readers int) {
	for _, st := range s.sessions {
		if st.container != nil && st.container.alias == alias && st.db != nil && st.db.Name == database {
			clients++
			if len(st.leases) > 0 {
				readers++
			}
		}
	}
	return
}

type vtabBuilder struct{ data []byte }

func (b *vtabBuilder) u32(v uint32) {
	var x [4]byte
	binary.BigEndian.PutUint32(x[:], v)
	b.data = append(b.data, x[:]...)
}
func (b *vtabBuilder) u64(v uint64) {
	var x [8]byte
	binary.BigEndian.PutUint64(x[:], v)
	b.data = append(b.data, x[:]...)
}
func (b *vtabBuilder) str(v string)  { b.blob(append([]byte(v), 0)) }
func (b *vtabBuilder) blob(v []byte) { b.u32(uint32(len(v))); b.data = append(b.data, v...) }

func release(st *sessionState) {
	if st == nil {
		return
	}
	for _, lease := range st.leases {
		lease.Release()
	}
	st.leases = nil
}
func reply(code uint32, message string) *protocol.Message {
	return &protocol.Message{Type: protocol.Reply, Body: protocol.ReplyBody{ErrCode: code, ErrMsg: message}}
}
func readReply(code uint32, message string, blocks []uint32) *protocol.Message {
	return &protocol.Message{Type: protocol.ReadReply, Body: protocol.ReadReplyBody{ErrCode: code, ErrMsg: message, Blocks: blocks}}
}

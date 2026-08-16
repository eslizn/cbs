// Package provider adapts the official CloudSQLite daemon client to the
// cloud/cache.Provider and vfs/cbs read lifecycle contracts.
package provider

import (
	"context"
	"errors"
	"sync"

	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/cachefile"
	"github.com/eslizn/cbs/internal/daemon/client"
)

type Provider struct {
	mu        sync.Mutex
	client    *client.Client
	cache     *cachefile.CacheFile
	blocks    []manifest.BlockID
	blockSize int64
	auth      string
	key       []byte
	active    bool
	slots     []uint32
	mru       []uint32
}

func New(c *client.Client, file *cachefile.CacheFile, blocks []manifest.BlockID, blockSize int64, auth string) (*Provider, error) {
	if c == nil || file == nil || blockSize <= 0 {
		return nil, errors.New("cloudsqlite provider: invalid arguments")
	}
	return &Provider{client: c, cache: file, blocks: append([]manifest.BlockID(nil), blocks...), blockSize: blockSize, auth: auth}, nil
}

// SetKey installs the per-container local encryption key returned by PASS.
// The key remains process-local and is used only while reading cachefile
// slots; it is never sent back to the daemon or persisted by cachefile.
func (p *Provider) SetKey(key []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(key) != 0 && len(key) != 16 {
		return errors.New("cloudsqlite provider: secure key must be 16 bytes")
	}
	p.key = append(p.key[:0], key...)
	return nil
}

var _ cache.Provider = (*Provider)(nil)
var _ cache.ReadLifecycle = (*Provider)(nil)

func (p *Provider) BeginRead(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active {
		return nil
	}
	p.active = true
	p.slots = make([]uint32, len(p.blocks))
	p.mru = nil
	return nil
}

func (p *Provider) EndRead(ctx context.Context) error {
	p.mu.Lock()
	if !p.active {
		p.mu.Unlock()
		return nil
	}
	mru := append([]uint32(nil), p.mru...)
	p.active = false
	p.slots = nil
	p.mru = nil
	p.mu.Unlock()
	return p.client.End(ctx, mru)
}

func (p *Provider) GetBlock(ctx context.Context, id manifest.BlockID, _ bool) (cache.BlockRef, error) {
	p.mu.Lock()
	if !p.active {
		p.active = true
		p.slots = make([]uint32, len(p.blocks))
	}
	index := -1
	for i, candidate := range p.blocks {
		if string(candidate) == string(id) {
			index = i
			break
		}
	}
	if index < 0 {
		p.mu.Unlock()
		return nil, errors.New("cloudsqlite provider: block is not in database manifest")
	}
	if p.slots[index] == 0 {
		reply, err := p.client.Read(ctx, uint32(index), append([]uint32(nil), p.mru...), p.auth)
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if len(reply.Blocks) != len(p.blocks) {
			p.mu.Unlock()
			return nil, errors.New("cloudsqlite provider: READ_REPLY map length mismatch")
		}
		p.slots = append(p.slots[:0], reply.Blocks...)
	}
	slot := p.slots[index]
	if slot == 0 {
		p.mu.Unlock()
		return nil, errors.New("cloudsqlite provider: daemon returned no cache slot")
	}
	p.touchMRULocked(uint32(index))
	key := append([]byte(nil), p.key...)
	p.mu.Unlock()
	data := make([]byte, p.blockSize)
	if err := p.cache.GetBlockWithKey(cachefile.BlockMeta{Position: int64(slot - 1)}, data, key); err != nil {
		return nil, err
	}
	return &remoteRef{data: data}, nil
}

func (p *Provider) touchMRULocked(index uint32) {
	for i, v := range p.mru {
		if v == index {
			copy(p.mru[i:], p.mru[i+1:])
			p.mru = p.mru[:len(p.mru)-1]
			break
		}
	}
	p.mru = append([]uint32{index}, p.mru...)
}

func (p *Provider) Close(ctx context.Context) error {
	err := p.EndRead(ctx)
	closeErr := p.client.Close()
	if err != nil {
		return err
	}
	return closeErr
}

type remoteRef struct{ data []byte }

func (r *remoteRef) Data() []byte { return r.data }
func (r *remoteRef) Release()     { r.data = nil }

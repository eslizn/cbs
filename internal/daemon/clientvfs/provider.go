// Package clientvfs provides the read-only VFS block provider used by a CBS
// SQL client attached to the official CloudSQLite daemon. It intentionally
// opens only cachefile.bcv; blocksdb metadata and slot allocation remain
// exclusively owned by the daemon process.
package clientvfs

import (
	"context"
	"errors"
	"os"
	"sync"

	"github.com/eslizn/cbs/cloud/cache"
	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/eslizn/cbs/internal/daemon/client"
	"github.com/eslizn/cbs/internal/daemon/encrypt"
	"github.com/eslizn/cbs/internal/daemon/protocol"
)

type Provider struct {
	mu        sync.Mutex
	client    *client.Client
	data      *os.File
	blocks    []manifest.BlockID
	blockSize int64
	auth      string
	key       []byte
	active    bool
	slots     []uint32
	mru       []uint32
}

func Open(dir string, c *client.Client, blocks []manifest.BlockID, blockSize int64, auth string) (*Provider, error) {
	if c == nil || dir == "" || blockSize <= 0 || len(blocks) == 0 {
		return nil, errors.New("cloudsqlite clientvfs: invalid arguments")
	}
	f, err := os.Open(dir + string(os.PathSeparator) + "cachefile.bcv")
	if err != nil {
		return nil, err
	}
	return &Provider{client: c, data: f, blocks: append([]manifest.BlockID(nil), blocks...), blockSize: blockSize, auth: auth}, nil
}

var _ cache.Provider = (*Provider)(nil)
var _ cache.ReadLifecycle = (*Provider)(nil)

func (p *Provider) SetKey(key []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(key) != 0 && len(key) != encrypt.KeySize {
		return errors.New("cloudsqlite clientvfs: secure key must be 16 bytes")
	}
	p.key = append(p.key[:0], key...)
	return nil
}

// SetClient forwards PRAGMA bcv_client to the daemon so subsequent HTTP log
// entries carry the same client identity as the official proxy VFS.
func (p *Provider) SetClient(ctx context.Context, name string) error {
	return p.client.Command(ctx, name, protocol.CommandClient)
}

func (p *Provider) BeginRead(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active {
		p.active = true
		p.slots = make([]uint32, len(p.blocks))
		p.mru = nil
	}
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
		return nil, errors.New("cloudsqlite clientvfs: block is not in database manifest")
	}
	if p.slots[index] == 0 {
		reply, err := p.client.Read(ctx, uint32(index), append([]uint32(nil), p.mru...), p.auth)
		if err != nil {
			clear(p.slots)
			p.mu.Unlock()
			return nil, err
		}
		if len(reply.Blocks) != len(p.blocks) {
			clear(p.slots)
			p.mu.Unlock()
			return nil, errors.New("cloudsqlite clientvfs: READ_REPLY map length mismatch")
		}
		p.slots = append(p.slots[:0], reply.Blocks...)
	}
	slot := p.slots[index]
	if slot == 0 {
		p.mu.Unlock()
		return nil, errors.New("cloudsqlite clientvfs: daemon returned no cache slot")
	}
	p.touchMRULocked(uint32(index))
	key := append([]byte(nil), p.key...)
	data := make([]byte, p.blockSize)
	_, readErr := p.data.ReadAt(data, int64(slot-1)*p.blockSize)
	p.mu.Unlock()
	if readErr != nil {
		return nil, readErr
	}
	if len(key) != 0 {
		if err := encrypt.Transform(key, int64(slot-1)*p.blockSize, data); err != nil {
			return nil, err
		}
	}
	return &ref{data: data}, nil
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
	endErr := p.EndRead(ctx)
	closeErr := p.data.Close()
	clientErr := p.client.Close()
	if endErr != nil {
		return endErr
	}
	if closeErr != nil {
		return closeErr
	}
	return clientErr
}

type ref struct{ data []byte }

func (r *ref) Data() []byte { return r.data }
func (r *ref) Release()     { r.data = nil }

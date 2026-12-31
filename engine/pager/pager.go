// Package pager bridges vfs.File to engine-level page reads.
//
// Slices the underlying file into PageSize chunks. The read-only Pager
// interface is defined here; write-capable operations (Begin/Tx/Commit)
// are in the tx sub-types.
//
// Reference: docs/design/02-btree-pager.md
package pager

import (
	"context"
	"errors"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/vfs"
)

// PageNo is a 1-based page number (page 0 is reserved as "null").
type PageNo uint32

// Pager is the read-side facade.
type Pager interface {
	PageSize() int
	UsableSize() int
	PageCount(ctx context.Context) (PageNo, error)
	ReadPage(ctx context.Context, pgno PageNo) ([]byte, error)
	DataVersion(ctx context.Context) (int64, error)
	Close(ctx context.Context) error
}

// Sentinel errors.
var (
	ErrInvalidPageNo  = errors.New("pager: invalid page number")
	ErrPageOutOfRange = errors.New("pager: page out of range")
)

// CacheInvalidator is implemented by pagers that buffer clean pages and need
// external invalidation after a backing-file snapshot swap (e.g. CBS reload).
type CacheInvalidator interface {
	InvalidateCache()
}

// New returns a read-only Pager backed by file. Page size and reserved-per-
// page bytes are taken from the supplied DBHeader (already decoded by the
// caller from the first 100 bytes of the file).
func New(file vfs.File, hdr *format.DBHeader) (Pager, error) {
	if hdr == nil {
		return nil, errors.New("pager: nil header")
	}
	if hdr.PageSize < format.MinPageSize || hdr.PageSize > format.MaxPageSize {
		return nil, format.ErrInvalidPageSize
	}
	return &filePager{
		file:            file,
		pageSize:        int(hdr.PageSize),
		reservedPerPage: int(hdr.ReservedPerPage),
		cache:           newPageCache(CacheConfig{}),
	}, nil
}

type filePager struct {
	file            vfs.File
	pageSize        int
	reservedPerPage int
	cache           pageCache
}

var (
	_ Pager            = (*filePager)(nil)
	_ BTreePageCacher  = (*filePager)(nil)
	_ CacheInvalidator = (*filePager)(nil)
)

func (p *filePager) PageSize() int    { return p.pageSize }
func (p *filePager) UsableSize() int  { return p.pageSize - p.reservedPerPage }
func (p *filePager) InvalidateCache() { p.cache.clear() }

func (p *filePager) PageCount(ctx context.Context) (PageNo, error) {
	size, err := p.file.FileSize(ctx)
	if err != nil {
		return 0, err
	}
	return PageNo(size / int64(p.pageSize)), nil
}

func (p *filePager) ReadPage(ctx context.Context, pgno PageNo) ([]byte, error) {
	if pgno == 0 {
		return nil, ErrInvalidPageNo
	}
	buf, err := readPageCached(ctx, p.file, pgno, p.pageSize, &p.cache)
	if errors.Is(err, ErrInvalidPageNo) {
		return nil, ErrPageOutOfRange
	}
	return buf, err
}

func (p *filePager) ReadBTreePage(ctx context.Context, pgno PageNo) (*format.BTreePage, error) {
	if pgno == 0 {
		return nil, ErrInvalidPageNo
	}
	bp, err := readBTreePageCached(ctx, p.file, pgno, p.pageSize, &p.cache)
	if errors.Is(err, ErrInvalidPageNo) {
		return nil, ErrPageOutOfRange
	}
	return bp, err
}

func (p *filePager) DataVersion(ctx context.Context) (int64, error) {
	page, err := p.ReadPage(ctx, 1)
	if err != nil {
		return 0, err
	}
	header, err := format.DecodeDBHeader(page[:format.HeaderSize])
	if err != nil {
		return 0, err
	}
	return int64(header.FileChangeCounter), nil
}

func (p *filePager) Close(ctx context.Context) error {
	_ = ctx
	p.cache.clear()
	return p.file.Close()
}

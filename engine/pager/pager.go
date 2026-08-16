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
	}, nil
}

type filePager struct {
	file            vfs.File
	pageSize        int
	reservedPerPage int
}

func (p *filePager) PageSize() int   { return p.pageSize }
func (p *filePager) UsableSize() int { return p.pageSize - p.reservedPerPage }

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
	off := int64(pgno-1) * int64(p.pageSize)
	buf := make([]byte, p.pageSize)
	n, err := p.file.ReadAt(ctx, buf, off)
	if err != nil {
		return nil, err
	}
	if n != p.pageSize {
		return nil, ErrPageOutOfRange
	}
	return buf, nil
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
	return p.file.Close()
}

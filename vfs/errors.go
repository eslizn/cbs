package vfs

import "errors"

var (
	ErrBusySnapshot     = errors.New("vfs: busy snapshot (occ conflict)")
	ErrInvalidLockTrans = errors.New("vfs: invalid lock transition")
	ErrFileClosed       = errors.New("vfs: file closed")
	ErrNotFound         = errors.New("vfs: not found")
)

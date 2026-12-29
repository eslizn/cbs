package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"

	"github.com/eslizn/cbs/cloud/kv"
	"github.com/eslizn/cbs/cloud/upload"
	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/engine/wal"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/vfs"
	cbsfs "github.com/eslizn/cbs/vfs/cbs"
	"github.com/eslizn/cbs/vfs/membuf"
)

// resultError is the single public-driver boundary from internal failures to
// stable SQLite-compatible result codes. Internal sentinels remain available
// through Error.Unwrap so existing errors.Is callers keep working.
func resultError(op string, err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, driver.ErrBadConn) {
		return err
	}
	var structured *errs.Error
	if errors.As(err, &structured) {
		return err
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return errs.Wrap(errs.Interrupt, op, err)
	case errors.Is(err, ErrConnClosed):
		return errs.Wrap(errs.Misuse, op, err)
	case errors.Is(err, ErrInvalidDSN):
		return errs.Wrap(errs.CantOpen, op, err)
	case errors.Is(err, ErrUnsupported):
		return errs.Wrap(errs.Generic, op, err)
	case errors.Is(err, vfs.ErrNotFound):
		return errs.Wrap(errs.CantOpen, op, err)
	case errors.Is(err, pager.ErrWriterBusy):
		return errs.WithRetryable(errs.Wrap(errs.Busy, op, err))
	case errors.Is(err, vfs.ErrBusySnapshot), errors.Is(err, upload.ErrSnapshotConflict), errors.Is(err, kv.ErrBusySnapshot):
		return errs.WithRetryable(errs.Wrap(errs.BusySnapshot, op, err))
	case errors.Is(err, pager.ErrTxReadOnly), errors.Is(err, cbsfs.ErrReadOnly), errors.Is(err, membuf.ErrReadOnly):
		return errs.Wrap(errs.ReadOnly, op, err)
	case errors.Is(err, format.ErrNotASQLiteDB):
		return errs.Wrap(errs.NotADB, op, err)
	case errors.Is(err, wal.ErrInvalidMagic), errors.Is(err, wal.ErrChecksumMismatch),
		errors.Is(err, wal.ErrSaltMismatch), errors.Is(err, format.ErrUnknownPageType),
		errors.Is(err, format.ErrInvalidSerialType), errors.Is(err, format.ErrCellOverflow),
		errors.Is(err, format.ErrCorruptCellPointer), errors.Is(err, format.ErrShortBuffer):
		return errs.Wrap(errs.Corrupt, op, err)
	default:
		return errs.As(op, err)
	}
}

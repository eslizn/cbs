// Package errs exposes SQLite-compatible result codes for CBS errors.
//
// Error text remains diagnostic. Callers should use errors.Is/errors.As and
// inspect Code, ExtendedCode, Retryable, and TxEffect for stable behavior.
package errs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"syscall"
)

// Code is a SQLite primary or extended result code.
type Code int

const (
	OK         Code = 0
	Generic    Code = 1
	Internal   Code = 2
	Perm       Code = 3
	Abort      Code = 4
	Busy       Code = 5
	Locked     Code = 6
	NoMem      Code = 7
	ReadOnly   Code = 8
	Interrupt  Code = 9
	IOErr      Code = 10
	Corrupt    Code = 11
	NotFound   Code = 12
	Full       Code = 13
	CantOpen   Code = 14
	Protocol   Code = 15
	Empty      Code = 16
	Schema     Code = 17
	TooBig     Code = 18
	Constraint Code = 19
	Mismatch   Code = 20
	Misuse     Code = 21
	NoLFS      Code = 22
	Auth       Code = 23
	Format     Code = 24
	Range      Code = 25
	NotADB     Code = 26
	Notice     Code = 27
	Warning    Code = 28
	Row        Code = 100
	Done       Code = 101
)

// Selected extended codes used by the CBS execution and storage layers.
const (
	AbortRollback        Code = Abort | (2 << 8)
	BusyRecovery         Code = Busy | (1 << 8)
	BusySnapshot         Code = Busy | (2 << 8)
	BusyTimeout          Code = Busy | (3 << 8)
	LockedSharedCache    Code = Locked | (1 << 8)
	ReadOnlyRecovery     Code = ReadOnly | (1 << 8)
	ReadOnlyCantLock     Code = ReadOnly | (2 << 8)
	ReadOnlyRollback     Code = ReadOnly | (3 << 8)
	ReadOnlyDBMoved      Code = ReadOnly | (4 << 8)
	ReadOnlyCantInit     Code = ReadOnly | (5 << 8)
	ReadOnlyDirectory    Code = ReadOnly | (6 << 8)
	IOErrRead            Code = IOErr | (1 << 8)
	IOErrShortRead       Code = IOErr | (2 << 8)
	IOErrWrite           Code = IOErr | (3 << 8)
	IOErrFsync           Code = IOErr | (4 << 8)
	IOErrTruncate        Code = IOErr | (6 << 8)
	IOErrFstat           Code = IOErr | (7 << 8)
	IOErrUnlock          Code = IOErr | (8 << 8)
	IOErrDelete          Code = IOErr | (10 << 8)
	IOErrBlocked         Code = IOErr | (11 << 8)
	IOErrNoMem           Code = IOErr | (12 << 8)
	IOErrAccess          Code = IOErr | (13 << 8)
	IOErrCheckReserved   Code = IOErr | (14 << 8)
	IOErrLock            Code = IOErr | (15 << 8)
	IOErrClose           Code = IOErr | (16 << 8)
	IOErrDirClose        Code = IOErr | (17 << 8)
	IOErrSHMOpen         Code = IOErr | (18 << 8)
	IOErrSHMSize         Code = IOErr | (19 << 8)
	IOErrSHMLock         Code = IOErr | (20 << 8)
	IOErrSHMMap          Code = IOErr | (21 << 8)
	IOErrSeek            Code = IOErr | (22 << 8)
	IOErrDeleteNoEnt     Code = IOErr | (23 << 8)
	IOErrMMap            Code = IOErr | (24 << 8)
	IOErrGetTempPath     Code = IOErr | (25 << 8)
	IOErrConvPath        Code = IOErr | (26 << 8)
	IOErrVNode           Code = IOErr | (27 << 8)
	IOErrAuth            Code = IOErr | (28 << 8)
	IOErrBeginAtomic     Code = IOErr | (29 << 8)
	IOErrCommitAtomic    Code = IOErr | (30 << 8)
	IOErrRollbackAtomic  Code = IOErr | (31 << 8)
	IOErrData            Code = IOErr | (32 << 8)
	IOErrCorruptFS       Code = IOErr | (33 << 8)
	ConstraintCheck      Code = Constraint | (1 << 8)
	ConstraintCommit     Code = Constraint | (2 << 8)
	ConstraintForeignKey Code = Constraint | (3 << 8)
	ConstraintFunction   Code = Constraint | (4 << 8)
	ConstraintNotNull    Code = Constraint | (5 << 8)
	ConstraintPrimaryKey Code = Constraint | (6 << 8)
	ConstraintTrigger    Code = Constraint | (7 << 8)
	ConstraintUnique     Code = Constraint | (8 << 8)
	ConstraintVTab       Code = Constraint | (9 << 8)
	ConstraintRowID      Code = Constraint | (10 << 8)
	ConstraintPinned     Code = Constraint | (11 << 8)
	ConstraintDataType   Code = Constraint | (12 << 8)
)

// Primary returns the low-byte SQLite primary result code.
func Primary(code Code) Code { return code & 0xff }

// TransactionEffect describes the transaction state after an error.
type TransactionEffect uint8

const (
	TxUnchanged TransactionEffect = iota
	TxStatementRolledBack
	TxTransactionRolledBack
	TxUnknown
)

func (e TransactionEffect) String() string {
	switch e {
	case TxUnchanged:
		return "unchanged"
	case TxStatementRolledBack:
		return "statement_rolled_back"
	case TxTransactionRolledBack:
		return "transaction_rolled_back"
	default:
		return "unknown"
	}
}

// Error is a structured SQLite-compatible error.
type Error struct {
	Code         Code
	ExtendedCode Code
	Op           string
	Message      string
	Cause        error
	Retryable    bool
	TxEffect     TransactionEffect
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	message := e.Message
	if message == "" && e.Cause != nil {
		message = e.Cause.Error()
	}
	if e.Op == "" {
		return message
	}
	if message == "" {
		return e.Op
	}
	return e.Op + ": " + message
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is matches another Error by extended code when specified, otherwise by
// primary code. It also preserves matching against the wrapped cause.
func (e *Error) Is(target error) bool {
	var t *Error
	if !errors.As(target, &t) || e == nil || t == nil {
		return false
	}
	if t.ExtendedCode > 0xff {
		return e.ExtendedCode == t.ExtendedCode
	}
	return t.Code != 0 && e.Code == t.Code
}

// New constructs an error. Passing an extended code derives the primary code.
func New(code Code, message string) *Error {
	return &Error{Code: Primary(code), ExtendedCode: code, Message: message, TxEffect: TxUnchanged}
}

// Wrap constructs an error with an underlying cause.
func Wrap(code Code, op string, cause error) *Error {
	if cause == nil {
		return nil
	}
	return &Error{Code: Primary(code), ExtendedCode: code, Op: op, Cause: cause, TxEffect: TxUnchanged}
}

// WithEffect returns a shallow copy of err annotated with its transaction effect.
func WithEffect(err *Error, effect TransactionEffect) *Error {
	if err == nil {
		return nil
	}
	cp := *err
	cp.TxEffect = effect
	return &cp
}

// WithRetryable returns a shallow copy of err annotated as safe for caller-directed retry.
func WithRetryable(err *Error) *Error {
	if err == nil {
		return nil
	}
	cp := *err
	cp.Retryable = true
	return &cp
}

// As returns structured fields, normalizing common context and OS errors.
// Domain packages should emit a more specific ErrorValue where one is known.
func As(op string, err error) *Error {
	if err == nil {
		return nil
	}
	var existing *Error
	if errors.As(err, &existing) {
		return existing
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Wrap(Interrupt, op, err)
	case errors.Is(err, syscall.ENOSPC):
		return Wrap(Full, op, err)
	case errors.Is(err, syscall.EROFS):
		return Wrap(ReadOnly, op, err)
	case errors.Is(err, syscall.EIO):
		return Wrap(IOErr, op, err)
	case errors.Is(err, fs.ErrPermission):
		return Wrap(Perm, op, err)
	case errors.Is(err, fs.ErrNotExist):
		return Wrap(CantOpen, op, err)
	default:
		return Wrap(Generic, op, err)
	}
}

// ResultCodes extracts SQLite primary and extended codes.
func ResultCodes(err error) (primary, extended Code) {
	if err == nil {
		return OK, OK
	}
	structured := As("", err)
	return structured.Code, structured.ExtendedCode
}

func (c Code) String() string { return fmt.Sprintf("%d", int(c)) }

// Stable primary-code sentinels for errors.Is.
var (
	ErrError      = &Error{Code: Generic}
	ErrBusy       = &Error{Code: Busy}
	ErrLocked     = &Error{Code: Locked}
	ErrReadOnly   = &Error{Code: ReadOnly}
	ErrInterrupt  = &Error{Code: Interrupt}
	ErrIO         = &Error{Code: IOErr}
	ErrCorrupt    = &Error{Code: Corrupt}
	ErrFull       = &Error{Code: Full}
	ErrCantOpen   = &Error{Code: CantOpen}
	ErrConstraint = &Error{Code: Constraint}
	ErrMismatch   = &Error{Code: Mismatch}
	ErrMisuse     = &Error{Code: Misuse}
)

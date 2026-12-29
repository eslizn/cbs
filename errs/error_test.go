package errs_test

import (
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/eslizn/cbs/errs"
)

func TestResultCodeAndErrorsIsAs(t *testing.T) {
	cause := errors.New("duplicate")
	err := errs.WithEffect(errs.Wrap(errs.ConstraintUnique, "insert", cause), errs.TxStatementRolledBack)
	if !errors.Is(err, errs.ErrConstraint) || !errors.Is(err, cause) {
		t.Fatalf("errors.Is did not preserve class/cause: %v", err)
	}
	var got *errs.Error
	if !errors.As(err, &got) {
		t.Fatal("errors.As failed")
	}
	if got.Code != errs.Constraint || got.ExtendedCode != errs.ConstraintUnique || got.TxEffect != errs.TxStatementRolledBack {
		t.Fatalf("unexpected fields: %#v", got)
	}
}

func TestNormalizeResultCodes(t *testing.T) {
	tests := []struct {
		err  error
		code errs.Code
	}{
		{context.Canceled, errs.Interrupt},
		{context.DeadlineExceeded, errs.Interrupt},
		{syscall.ENOSPC, errs.Full},
		{syscall.EROFS, errs.ReadOnly},
		{syscall.EIO, errs.IOErr},
	}
	for _, test := range tests {
		primary, _ := errs.ResultCodes(errs.As("test", test.err))
		if primary != test.code {
			t.Errorf("%v: got %d, want %d", test.err, primary, test.code)
		}
	}
}

func TestPrimaryCodeIsAndSentinelImmutability(t *testing.T) {
	extErr := errs.New(errs.ConstraintUnique, "unique failed")
	primTarget := errs.New(errs.Constraint, "")
	if !errors.Is(extErr, primTarget) {
		t.Fatalf("expected extended ConstraintUnique to match primary New(Constraint)")
	}
	if errors.Is(extErr, errs.New(errs.ConstraintCheck, "")) {
		t.Fatalf("ConstraintUnique must not match ConstraintCheck")
	}

	if errs.WithEffect(nil, errs.TxTransactionRolledBack) != nil {
		t.Fatal("WithEffect(nil) must return nil")
	}
	if errs.WithRetryable(nil) != nil {
		t.Fatal("WithRetryable(nil) must return nil")
	}

	e1 := errs.WithEffect(errs.ErrBusy, errs.TxTransactionRolledBack)
	e2 := errs.WithRetryable(errs.ErrBusy)
	if errs.ErrBusy.TxEffect != errs.TxUnchanged || errs.ErrBusy.Retryable {
		t.Fatalf("package sentinel ErrBusy was mutated: %+v", errs.ErrBusy)
	}
	if e1.TxEffect != errs.TxTransactionRolledBack || !e2.Retryable {
		t.Fatalf("copied errors missing annotations: e1=%+v e2=%+v", e1, e2)
	}
}

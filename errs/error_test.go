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

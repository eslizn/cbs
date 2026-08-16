package driver

import (
	"context"
	"errors"
	"testing"

	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/vfs"
)

func TestResultCodeClassification(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		code      errs.Code
		extended  errs.Code
		retryable bool
	}{
		{"parser", errors.New("syntax error"), errs.Generic, errs.Generic, false},
		{"cancel", context.Canceled, errs.Interrupt, errs.Interrupt, false},
		{"busy", pager.ErrWriterBusy, errs.Busy, errs.Busy, true},
		{"snapshot", vfs.ErrBusySnapshot, errs.Busy, errs.BusySnapshot, true},
		{"readonly", pager.ErrTxReadOnly, errs.ReadOnly, errs.ReadOnly, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := resultError("test", test.err)
			var structured *errs.Error
			if !errors.As(got, &structured) {
				t.Fatalf("not structured: %T %v", got, got)
			}
			if structured.Code != test.code || structured.ExtendedCode != test.extended || structured.Retryable != test.retryable {
				t.Fatalf("got %#v", structured)
			}
			if !errors.Is(got, test.err) {
				t.Fatalf("cause was not preserved: %v", got)
			}
		})
	}
}

package protocol_test

import (
	"errors"
	"testing"

	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/internal/conformance/protocol"
)

func TestRemoteErrorResultCode(t *testing.T) {
	err := &protocol.RemoteError{Code: int(errs.Constraint), ExtendedCode: int(errs.ConstraintUnique), Message: "unique"}
	if !errors.Is(err, errs.ErrConstraint) {
		t.Fatalf("remote error does not expose result class: %v", err)
	}
	var structured *errs.Error
	if !errors.As(err, &structured) || structured.ExtendedCode != errs.ConstraintUnique {
		t.Fatalf("remote error does not expose extended code: %#v", structured)
	}
}

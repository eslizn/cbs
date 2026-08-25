package protocol

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestStartReturnsNonBusyStartError(t *testing.T) {
	_, err := Start(context.Background(), filepath.Join(t.TempDir(), "missing-runner"))
	if err == nil {
		t.Fatal("Start succeeded for a missing executable")
	}
	if isTextFileBusy(err) {
		t.Fatalf("missing executable was classified as text file busy: %v", err)
	}
}

func TestIsTextFileBusy(t *testing.T) {
	if !isTextFileBusy(errors.New("fork/exec runner: text file busy")) {
		t.Fatal("text file busy was not recognized")
	}
	if isTextFileBusy(errors.New("permission denied")) {
		t.Fatal("unrelated error was recognized as text file busy")
	}
}

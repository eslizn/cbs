package protocol

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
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

func TestStartPipeSetupErrors(t *testing.T) {
	original := commandContext
	originalRetry := retryTextFileBusyFunc
	defer func() {
		commandContext = original
		retryTextFileBusyFunc = originalRetry
	}()

	commandContext = func(ctx context.Context, executable string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, executable, args...)
		cmd.Stdin = strings.NewReader("")
		return cmd
	}
	if _, err := Start(context.Background(), "missing"); err == nil {
		t.Fatal("StdinPipe setup unexpectedly succeeded")
	}

	commandContext = func(ctx context.Context, executable string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, executable, args...)
		cmd.Stdout = io.Discard
		return cmd
	}
	if _, err := Start(context.Background(), "missing"); err == nil {
		t.Fatal("StdoutPipe setup unexpectedly succeeded")
	}

	commandContext = func(ctx context.Context, executable string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "missing")
	}
	retryTextFileBusyFunc = func(context.Context, int, error) (bool, error) {
		return false, errors.New("retry failure")
	}
	if _, err := Start(context.Background(), "missing"); err == nil || err.Error() != "retry failure" {
		t.Fatalf("retry error = %v", err)
	}
}

func TestRetryTextFileBusy(t *testing.T) {
	retry, err := retryTextFileBusy(context.Background(), 0, errors.New("text file busy"))
	if err != nil || !retry {
		t.Fatalf("retry result = %v, %v", retry, err)
	}
	retry, err = retryTextFileBusy(context.Background(), 2, errors.New("text file busy"))
	if err != nil || retry {
		t.Fatalf("final retry result = %v, %v", retry, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if retry, err := retryTextFileBusy(ctx, 0, errors.New("text file busy")); err == nil || retry {
		t.Fatalf("cancelled retry result = %v, %v", retry, err)
	}
}

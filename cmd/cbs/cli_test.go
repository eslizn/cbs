package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestCommandHelpDescribesRootAndDaemon(t *testing.T) {
	var output bytes.Buffer
	cmd := newCommand()
	cmd.Writer = &output
	cmd.ErrWriter = &output
	if err := cmd.Run(context.Background(), []string{"cbs", "--help"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Cloud Backed SQLite", "daemon", "--source", ":memory:"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("help output missing %q:\n%s", want, output.String())
		}
	}
}

func TestCommandDefaultsToMemoryDatabase(t *testing.T) {
	cmd := newCommand()
	cmd.Writer = &bytes.Buffer{}
	cmd.ErrWriter = &bytes.Buffer{}
	if err := cmd.Run(context.Background(), []string{"cbs"}); err != nil {
		t.Fatalf("default memory database: %v", err)
	}
}

func TestCommandAcceptsExplicitSource(t *testing.T) {
	cmd := newCommand()
	cmd.Writer = &bytes.Buffer{}
	cmd.ErrWriter = &bytes.Buffer{}
	if err := cmd.Run(context.Background(), []string{"cbs", "--source", ":memory:"}); err != nil {
		t.Fatalf("explicit source: %v", err)
	}
}

func TestDaemonCommandValidatesFlagsBeforeStarting(t *testing.T) {
	cmd := newCommand()
	cmd.Writer = &bytes.Buffer{}
	cmd.ErrWriter = &bytes.Buffer{}
	err := cmd.Run(context.Background(), []string{
		"cbs", "daemon", "--addr", "127.0.0.1", "--port", "1234",
		"--cachesize", "invalid", "--cache-dir", t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "invalid cache size") {
		t.Fatalf("daemon validation error = %v", err)
	}
}

func TestDaemonCommandAllowsDefaultDirectory(t *testing.T) {
	cmd := newCommand()
	cmd.Writer = &bytes.Buffer{}
	cmd.ErrWriter = &bytes.Buffer{}
	err := cmd.Run(context.Background(), []string{"cbs", "daemon", "--cachesize", "invalid"})
	if err == nil || !strings.Contains(err.Error(), "invalid cache size") {
		t.Fatalf("daemon default directory validation = %v", err)
	}
}

func TestDaemonCommandRejectsInvalidLogLevel(t *testing.T) {
	cmd := newCommand()
	cmd.Writer = &bytes.Buffer{}
	cmd.ErrWriter = &bytes.Buffer{}
	err := cmd.Run(context.Background(), []string{"cbs", "--log-level", "verbose", "daemon"})
	if err == nil || !strings.Contains(err.Error(), "invalid log level") {
		t.Fatalf("invalid log level error = %v", err)
	}
}

func TestDaemonCommandRejectsInvalidBlockSize(t *testing.T) {
	cmd := newCommand()
	cmd.Writer = &bytes.Buffer{}
	cmd.ErrWriter = &bytes.Buffer{}
	err := cmd.Run(context.Background(), []string{"cbs", "daemon", "--block-size", "invalid", "--cache-dir", t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "invalid block size") {
		t.Fatalf("invalid block size error = %v", err)
	}
}

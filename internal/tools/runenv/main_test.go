package main

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	env, command, err := parse([]string{"CGO_ENABLED=1", "go", "test", "-race"})
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 1 || env[0] != "CGO_ENABLED=1" {
		t.Fatalf("env = %v, want [CGO_ENABLED=1]", env)
	}
	if len(command) != 3 || command[0] != "go" {
		t.Fatalf("command = %v, want [go test -race]", command)
	}
}

func TestParseNoCommand(t *testing.T) {
	if _, _, err := parse([]string{"A=B"}); err == nil {
		t.Fatal("parse with only env overrides: want error")
	}
}

func TestParseNoEnv(t *testing.T) {
	env, command, err := parse([]string{"go", "version"})
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 0 {
		t.Fatalf("env = %v, want empty", env)
	}
	if len(command) != 2 || command[0] != "go" {
		t.Fatalf("command = %v, want [go version]", command)
	}
}

func TestRunSetsEnv(t *testing.T) {
	var stdout, stderr strings.Builder
	err := run([]string{"CGO_ENABLED=1"}, []string{"go", "env", "CGO_ENABLED"}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "1" {
		t.Fatalf("go env CGO_ENABLED = %q, want 1", got)
	}
}

func TestRunPropagatesExitError(t *testing.T) {
	var stdout, stderr strings.Builder
	err := run(nil, []string{"go", "test", "./package-that-does-not-exist"}, strings.NewReader(""), &stdout, &stderr)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("want *exec.ExitError, got %T: %v", err, err)
	}
}

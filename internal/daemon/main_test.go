package daemon

import (
	"bytes"
	"strings"
	"testing"
)

func TestDaemonLogger(t *testing.T) {
	var output bytes.Buffer
	logger, err := newDaemonLogger(&output, "debug")
	if err != nil {
		t.Fatal(err)
	}
	logDaemonStarted(logger, "127.0.0.1:1", "/tmp/cbs")
	if !strings.Contains(output.String(), "level=INFO") || !strings.Contains(output.String(), "component=daemon") {
		t.Fatalf("daemon log = %q", output.String())
	}
}

func TestRunRejectsInvalidLogLevel(t *testing.T) {
	var stderr bytes.Buffer
	if err := Run([]string{"-log-level", "verbose"}, &stderr); err == nil {
		t.Fatal("invalid log level was accepted")
	}
}

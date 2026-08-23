package logging

import (
	"bytes"
	"strings"
	"testing"
)

func TestParseLevel(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
	}{
		{"debug", "DEBUG"},
		{"info", "INFO"},
		{"warn", "WARN"},
		{"warning", "WARN"},
		{"error", "ERROR"},
		{"", "INFO"},
	} {
		level, err := ParseLevel(test.input)
		if err != nil || level.String() != test.want {
			t.Errorf("ParseLevel(%q) = %v, %v; want %s", test.input, level, err, test.want)
		}
	}
	if _, err := ParseLevel("verbose"); err == nil {
		t.Fatal("ParseLevel accepted an unknown level")
	}
}

func TestNewUsesConfiguredComponent(t *testing.T) {
	var output bytes.Buffer
	New(&output, 0, "test").Info("hello")
	if !strings.Contains(output.String(), "component=test") || !strings.Contains(output.String(), "msg=hello") {
		t.Fatalf("log = %q", output.String())
	}
}

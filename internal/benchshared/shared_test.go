package benchshared

import (
	"strings"
	"testing"
)

func TestCBSFSDSNUsesRWModeCreate(t *testing.T) {
	var dsn string
	testing.Benchmark(func(b *testing.B) {
		dsn = CBSFSDSN(b)
	})
	if !strings.HasPrefix(dsn, "s3:///") || !strings.Contains(dsn, "mode=rwc") || !strings.Contains(dsn, "db=app.db") {
		t.Fatalf("unexpected CBSFSDSN: %q", dsn)
	}
}

package vtab

import (
	"testing"
	"time"
)

func TestFormatHTTPMetadataPrefersRawHeader(t *testing.T) {
	fallback := time.Date(2020, time.January, 2, 3, 4, 5, 0, time.UTC)
	got := string(formatHTTPMetadata("Sun, 06 Nov 1994 08:49:37 GMT", fallback))
	if got != "1994-11-06 08:49:37" {
		t.Fatalf("formatHTTPMetadata = %q", got)
	}
}

func TestFormatHTTPMetadataFallsBackToParsedTime(t *testing.T) {
	fallback := time.Date(2020, time.January, 2, 3, 4, 5, 0, time.FixedZone("offset", 8*60*60))
	got := string(formatHTTPMetadata("not-a-date", fallback))
	if got != "2020-01-01 19:04:05" {
		t.Fatalf("formatHTTPMetadata = %q", got)
	}
}

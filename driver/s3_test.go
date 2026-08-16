package driver_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

// TestDriver_S3_EndToEnd is the smoke test for the s3 backend at the
// driver level: open container, CREATE / INSERT / SELECT, reopen, verify
// data persists. Skipped when S3_TEST_ENDPOINT / S3_TEST_BUCKET are not
// set; CI / dev shells point them at a MinIO/R2/S3 instance.
func TestDriver_S3_EndToEnd(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	bucket := os.Getenv("S3_TEST_BUCKET")
	if endpoint == "" || bucket == "" {
		t.Skipf("S3_TEST_ENDPOINT / S3_TEST_BUCKET not set; skipping S3 driver test")
	}

	prefix := s3UniquePrefix(t) // ensures a fresh container per test

	q := url.Values{}
	if r := os.Getenv("S3_TEST_REGION"); r != "" {
		q.Set("region", r)
	}
	if os.Getenv("S3_TEST_PATH_STYLE") == "1" {
		q.Set("path_style", "1")
	}
	q.Set("db", "app.db")
	q.Set("mode", "rw")

	user := url.UserPassword(
		os.Getenv("S3_TEST_ACCESS_KEY_ID"),
		os.Getenv("S3_TEST_SECRET_KEY"))
	dsn := (&url.URL{
		Scheme:   "s3",
		User:     user,
		Host:     endpoint,
		Path:     "/" + bucket + "/" + prefix,
		RawQuery: q.Encode(),
	}).String()

	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	require.NoError(t, db.PingContext(context.Background()))
	require.NoError(t, exec0(db, context.Background(), "CREATE TABLE t(a INTEGER, b TEXT)"))
	require.NoError(t, exec0(db, context.Background(), "INSERT INTO t VALUES (1,'a'),(2,'b')"))
	require.Equal(t, int64(2), countRows(t, db, "SELECT a FROM t"))
	require.NoError(t, db.Close())

	// Reopen: data must persist.
	db2, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db2.Close()
	require.Equal(t, int64(2), countRows(t, db2, "SELECT a FROM t"))
}

func s3UniquePrefix(t *testing.T) string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	return "cbs-driver-" + hex.EncodeToString(rnd[:]) + "/"
}

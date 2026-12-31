package daemon

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDaemon_WritePortFileRunContextAndParseSize(t *testing.T) {
	// parseSize overflow protection.
	_, err := parseSize("9999999999G")
	require.Error(t, err)

	// writePortFile write error (missing dir).
	_, err = writePortFile(filepath.Join(t.TempDir(), "nonexistent"), "127.0.0.1:1")
	require.Error(t, err)

	// writePortFile rename error (portnumber.bcv is a directory) cleans up .tmp.
	badDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(badDir, "portnumber.bcv"), 0o700))
	_, err = writePortFile(badDir, "127.0.0.1:1")
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Join(badDir, "portnumber.bcv.tmp"))
	require.True(t, os.IsNotExist(statErr))

	// RunContext error when portfile fails.
	var stderr bytes.Buffer
	err = RunContext(context.Background(), []string{"-cache-dir", badDir, "-cachesize", "4M", "-port", "0"}, &stderr)
	require.Error(t, err)

	// RunContext normal lifecycle: writes portnumber.bcv and removes it on cancel.
	okDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		done <- RunContext(ctx, []string{"-cache-dir", okDir, "-cachesize", "4M", "-port", "0"}, &out)
	}()
	portPath := filepath.Join(okDir, "portnumber.bcv")
	require.Eventually(t, func() bool {
		_, e := os.Stat(portPath)
		return e == nil
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	_, statErr = os.Stat(portPath)
	require.True(t, os.IsNotExist(statErr))
}

func TestDaemon_ResolveFSContainer(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	outside := t.TempDir()

	// Disabled when fs-root is empty.
	_, err := resolveFSContainer("", sub)
	require.Error(t, err)
	// Empty container name rejected.
	_, err = resolveFSContainer(root, "")
	require.Error(t, err)
	// Missing root rejected.
	_, err = resolveFSContainer(filepath.Join(root, "nope"), "app")
	require.Error(t, err)
	// Relative and absolute paths inside root succeed.
	gotRel, err := resolveFSContainer(root, "app")
	require.NoError(t, err)
	gotAbs, err := resolveFSContainer(root, sub)
	require.NoError(t, err)
	require.Equal(t, gotRel, gotAbs)
	// Missing container rejected.
	_, err = resolveFSContainer(root, "missing")
	require.Error(t, err)
	// Parent traversal and outside absolute path rejected.
	_, err = resolveFSContainer(root, filepath.Join("..", filepath.Base(outside)))
	require.Error(t, err)
	_, err = resolveFSContainer(root, outside)
	require.Error(t, err)
	// Symlink inside root pointing outside root rejected.
	link := filepath.Join(root, "escape")
	require.NoError(t, os.Symlink(outside, link))
	_, err = resolveFSContainer(root, "escape")
	require.Error(t, err)

	// Exercise newBackendFactory for all storage branches.
	ctx := context.Background()
	fDisabled := newBackendFactory("")
	_, err = fDisabled(ctx, "fs", "", "app", "")
	require.Error(t, err)
	_, err = fDisabled(ctx, "unknown", "", "c", "")
	require.Error(t, err)
	_, err = fDisabled(ctx, "s3", "{bad", "b", "{}")
	require.Error(t, err)
	_, err = fDisabled(ctx, "s3", `{"region":"us-east-1","access_key_id":"k"}`, "b", "{bad")
	require.Error(t, err)
	bkS3, err := fDisabled(ctx, "s3", `{"region":"us-east-1","access_key_id":"k"}`, "b", `{"secret_key":"s"}`)
	require.NoError(t, err)
	require.NotNil(t, bkS3)
	bkAz, err := fDisabled(ctx, "azure", "acct", "cont", "a2V5")
	require.NoError(t, err)
	require.NotNil(t, bkAz)
	bkGCS, err := fDisabled(ctx, "google", "", "bucket", "tok")
	require.NoError(t, err)
	require.NotNil(t, bkGCS)

	fEnabled := newBackendFactory(root)
	bkFS, err := fEnabled(ctx, "fs", "", "app", "")
	require.NoError(t, err)
	require.NotNil(t, bkFS)

	_, _, err = listen("127.0.0.1", -1)
	require.Error(t, err)
	_, _, err = listen("127.0.0.1", 70000)
	require.Error(t, err)
}

func TestDaemon_ParseBlockSizeAndFlag(t *testing.T) {
	bs, err := parseBlockSize("64K")
	require.NoError(t, err)
	require.Equal(t, int64(65536), bs)

	bs, err = parseBlockSize("4M")
	require.NoError(t, err)
	require.Equal(t, int64(4*1024*1024), bs)

	for _, bad := range []string{"", "bad", "100", "8G"} {
		_, err := parseBlockSize(bad)
		require.Error(t, err, bad)
	}

	var stderr bytes.Buffer
	err = RunContext(context.Background(), []string{"-cache-dir", t.TempDir(), "-block-size", "bad", "-port", "0"}, &stderr)
	require.ErrorContains(t, err, "invalid block size")

	err = RunContext(context.Background(), []string{"-cache-dir", t.TempDir(), "-httptimeout", "-1", "-port", "0"}, &stderr)
	require.ErrorContains(t, err, "must not be negative")

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		done <- RunContext(ctx, []string{"-cache-dir", dir, "-cachesize", "1M", "-block-size", "64K", "-httplogtimeout", "0", "-port", "0"}, &out)
	}()
	portPath := filepath.Join(dir, "portnumber.bcv")
	require.Eventually(t, func() bool {
		_, e := os.Stat(portPath)
		return e == nil
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

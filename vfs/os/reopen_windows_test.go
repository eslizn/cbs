//go:build windows

package osvfs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/vfs"
)

// TestOS_ReopenWindows verifies Reopen re-arms the writer fd and drops the
// reader pool so later reads observe the file as it exists on disk.
func TestOS_ReopenWindows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reopen.bin")
	v := New(dir)
	f, err := v.Open(context.Background(), path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	defer f.Close()

	ctx := context.Background()
	_, err = f.WriteAt(ctx, []byte("first"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Sync(ctx, vfs.SyncFull))
	require.False(t, f.(*File).Replaced())

	// Pre-populate the reader pool so Reopen's pool-drain is exercised.
	out := make([]byte, 5)
	_, err = f.ReadAt(ctx, out, 0)
	require.NoError(t, err)
	require.Equal(t, "first", string(out))

	require.NoError(t, f.(*File).Reopen())
	_, err = f.ReadAt(ctx, out, 0)
	require.NoError(t, err)
	require.Equal(t, "first", string(out))
}

// TestOS_ReopenWindowsMissing covers the Reopen error path after the file
// disappears.
func TestOS_ReopenWindowsMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gone.bin")
	v := New(dir)
	f, err := v.Open(context.Background(), path, vfs.OpenReadWrite|vfs.OpenCreate)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Remove(path))
	// Re-create the name as a directory so the RW reopen fails.
	require.NoError(t, os.Mkdir(path, 0o755))
	require.Error(t, f.(*File).Reopen())
}

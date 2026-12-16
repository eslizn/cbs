package fs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/eslizn/cbs/cloud/backend"
	"github.com/stretchr/testify/require"
)

func TestFSGet_NonNotExistOpenError(t *testing.T) {
	dir := t.TempDir()
	b, err := New(dir)
	require.NoError(t, err)
	// Create an unreadable file so os.Open returns EACCES (non-NotExist).
	p := filepath.Join(dir, "locked.bcv")
	require.NoError(t, os.WriteFile(p, []byte("secret"), 0o600))
	require.NoError(t, os.Chmod(p, 0o000))
	t.Cleanup(func() { _ = os.Chmod(p, 0o600) })

	_, err = b.Get(context.Background(), "locked.bcv")
	require.Error(t, err)
	require.NotErrorIs(t, err, backend.ErrNotFound)
}

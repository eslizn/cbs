package fs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/eslizn/cbs/cloud/backend/backendtest"
)

func TestFsBackend_Contract(t *testing.T) {
	dir := t.TempDir()
	b, err := New(dir)
	require.NoError(t, err)
	backendtest.RunContract(t, b)
}

func TestFsBackend_NewRequiresExistingDir(t *testing.T) {
	_, err := New("/tmp/this/path/should/not/exist/cbs")
	require.Error(t, err)
}

func TestFsBackend_Capabilities(t *testing.T) {
	dir := t.TempDir()
	b, err := New(dir)
	require.NoError(t, err)
	caps := b.Capabilities()
	require.True(t, caps.ConditionalPut)
	require.True(t, caps.ConditionalDelete)
}

package clientvfs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/eslizn/cbs/cloud/manifest"
	"github.com/stretchr/testify/require"
)

func TestProvider_ReadAtErrorPropagates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "empty.bcv")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	f, err := os.Open(p)
	require.NoError(t, err)
	defer f.Close()

	id := manifest.BlockID{1, 2, 3, 4}
	prov := &Provider{
		data:      f,
		blockSize: 4096,
		active:    true,
		blocks:    []manifest.BlockID{id},
		slots:     []uint32{1}, // slot 1 points to offset 0, past empty file EOF
	}
	_, err = prov.GetBlock(context.Background(), id, false)
	require.Error(t, err)
}

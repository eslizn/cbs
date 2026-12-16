package kv

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCloneBytesPreserveEmpty(t *testing.T) {
	require.Nil(t, cloneBytesPreserveEmpty(nil))
	empty := cloneBytesPreserveEmpty([]byte{})
	require.NotNil(t, empty)
	require.Empty(t, empty)
	src := []byte("abc")
	cp := cloneBytesPreserveEmpty(src)
	require.Equal(t, src, cp)
	cp[0] = 'z'
	require.Equal(t, byte('a'), src[0])
}

package lexer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLexer_UnknownCharAdvances(t *testing.T) {
	l := New("\\ 1")
	tk := l.Next()
	require.Equal(t, TokError, tk.Kind)
	// Lexer must advance past the unexpected char instead of looping forever.
	tk2 := l.Next()
	require.Equal(t, TokInteger, tk2.Kind)
	require.Equal(t, "1", tk2.Value)
}

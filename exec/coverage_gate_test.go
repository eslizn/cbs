package exec

import (
	"fmt"
	"testing"
	"time"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/sql/analyzer"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/stretchr/testify/require"
)

func TestCoverageGateDateTimeHelpers(t *testing.T) {
	if daysInMonth(2024, 2) != 29 || daysInMonth(2023, 2) != 28 || daysInMonth(2023, 4) != 30 || daysInMonth(2023, 1) != 31 {
		t.Fatal("daysInMonth returned an unexpected calendar length")
	}
	got, err := sqliteTimeDiff(nil, time.Now())
	require.NoError(t, err)
	require.Equal(t, format.ValueNull, got.Kind)
	for _, pair := range [][2]string{{"2023-03-01", "2023-01-31"}, {"2023-01-31", "2023-03-01"}, {"2024-02-29", "2023-02-28"}, {"2024-01-01", "2023-12-01"}, {"2024-01-30", "2023-12-31"}, {"2023-12-01", "2024-01-01"}, {"2023-12-31", "2024-01-30"}, {"bad", "2023-01-01"}} {
		got, err = sqliteTimeDiff([]format.Value{{Kind: format.ValueText, Bytes: []byte(pair[0])}, {Kind: format.ValueText, Bytes: []byte(pair[1])}}, time.Now())
		require.NoError(t, err)
		if pair[0] == "bad" {
			require.Equal(t, format.ValueNull, got.Kind)
		} else {
			require.Equal(t, format.ValueText, got.Kind)
		}
	}
	for _, pair := range [][2]string{{"2024-01-01", "2023-01-31"}, {"2023-01-31", "2024-01-01"}, {"2024-01-01", "2023-12-31"}, {"2023-12-31", "2024-01-01"}, {"2024-02-01", "2023-01-31"}, {"2023-01-31", "2024-02-01"}, {"2024-03-01", "2023-02-29"}, {"2023-02-28", "2024-03-01"}} {
		_, err := sqliteTimeDiff([]format.Value{{Kind: format.ValueText, Bytes: []byte(pair[0])}, {Kind: format.ValueText, Bytes: []byte(pair[1])}}, time.Now())
		require.NoError(t, err)
	}
	for _, year := range []int{2023, 2024} {
		for month := 1; month <= 12; month++ {
			for _, day := range []int{1, 28, 30, 31} {
				from := fmt.Sprintf("%04d-%02d-%02d", year, month, day)
				to := fmt.Sprintf("%04d-%02d-%02d", year, (month%12)+1, day)
				_, err := sqliteTimeDiff([]format.Value{{Kind: format.ValueText, Bytes: []byte(from)}, {Kind: format.ValueText, Bytes: []byte(to)}}, time.Now())
				require.NoError(t, err)
			}
		}
	}
}

func TestJSONBPlusLeadingDotIsCanonical(t *testing.T) {
	blob, err := jsonbFromText("+.0")
	require.NoError(t, err)
	text, err := jsonbRenderText(blob)
	require.NoError(t, err)
	t.Logf("blob=%x text=%q", blob, text)
	require.Equal(t, "0.0", text)
}

func TestCoverageGateApplyDefaults(t *testing.T) {
	table := &analyzer.Table{Columns: []analyzer.Column{
		{Name: "a", Affinity: analyzer.AffinityInteger, Default: &ast.Literal{Kind: ast.LitString, Str: "7"}},
		{Name: "b", Default: &ast.Literal{Kind: ast.LitString, Str: "fallback"}},
	}}
	values := []format.Value{{Kind: format.ValueNull}, {Kind: format.ValueNull}}
	require.NoError(t, applyMissingDefaults(table, values, []bool{false, true}, nil))
	require.Equal(t, int64(7), values[0].Int)
	require.Equal(t, format.ValueNull, values[1].Kind)
}

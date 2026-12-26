package driver_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	_ "github.com/eslizn/cbs"
)

func TestDriver_UpsertGrowingInlineRowsAndIntegrity(t *testing.T) {
	for _, autoVacuum := range []string{"NONE", "FULL"} {
		t.Run("auto_vacuum="+autoVacuum, func(t *testing.T) {
			dsn, path := rwDSN(t)
			db, err := sql.Open("sqlite", dsn)
			require.NoError(t, err)
			db.SetMaxOpenConns(1)
			ctx := context.Background()

			require.NoError(t, exec0(db, ctx, "PRAGMA auto_vacuum = "+autoVacuum))
			require.NoError(t, exec0(db, ctx, `
				CREATE TABLE coverage_watermarks (
					dataset_id TEXT NOT NULL,
					instrument_key TEXT NOT NULL,
					interval_code TEXT NOT NULL DEFAULT '',
					covered_from TEXT NOT NULL,
					covered_through TEXT NOT NULL,
					resume_cursor TEXT NOT NULL DEFAULT '',
					freshness_at TEXT NOT NULL DEFAULT '',
					status TEXT NOT NULL CHECK (status IN ('complete', 'confirmed_empty', 'partial', 'unknown')),
					primary_gap_reason TEXT NOT NULL DEFAULT 'GapReasonUnspecified',
					gaps_jsonb BLOB NOT NULL,
					evidence_grade TEXT NOT NULL CHECK (evidence_grade IN ('VERIFIED', 'OBSERVED', 'LEGACY_DATED', 'INFERRED', 'UNKNOWN')),
					commit_epoch INTEGER NOT NULL,
					commit_seq INTEGER NOT NULL,
					updated_at TEXT NOT NULL,
					PRIMARY KEY (dataset_id, instrument_key, interval_code)
				) STRICT`))

			const totalRows = 150
			upsertSQL := `
				INSERT INTO coverage_watermarks (
					dataset_id, instrument_key, interval_code, covered_from, covered_through,
					resume_cursor, freshness_at, status, primary_gap_reason, gaps_jsonb,
					evidence_grade, commit_epoch, commit_seq, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, jsonb(?), ?, ?, ?, ?)
				ON CONFLICT(dataset_id, instrument_key, interval_code) DO UPDATE SET
					covered_from = excluded.covered_from,
					covered_through = excluded.covered_through,
					resume_cursor = excluded.resume_cursor,
					freshness_at = excluded.freshness_at,
					status = excluded.status,
					primary_gap_reason = excluded.primary_gap_reason,
					gaps_jsonb = excluded.gaps_jsonb,
					evidence_grade = excluded.evidence_grade,
					commit_epoch = excluded.commit_epoch,
					commit_seq = excluded.commit_seq,
					updated_at = excluded.updated_at`

			expected := make(map[string]string, totalRows)
			keyFor := func(i int) string {
				return fmt.Sprintf("SSE.%06d", 600000+i)
			}
			makeJSON := func(size int, tag string) string {
				b, marshalErr := json.Marshal([]map[string]string{{
					"reason": "GapReasonNoEvidence",
					"tag":    tag,
					"detail": strings.Repeat("x", size),
				}})
				require.NoError(t, marshalErr)
				return string(b)
			}

			// Seed 150 rows with small payloads.
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			for i := 0; i < totalRows; i++ {
				k := keyFor(i)
				_, err = tx.ExecContext(ctx, upsertSQL,
					"bars", k, "1d", "2025-01-01", "2025-01-02", "", "2026-12-26T00:00:00Z",
					"complete", "GapReasonUnspecified", "[]", "OBSERVED", 1, 1, "2026-12-26T00:00:00Z")
				require.NoError(t, err)
				expected[k] = "[]"
			}
			require.NoError(t, tx.Commit())

			// Grow middle rows across inline boundaries (1.8KB, 2.5KB, 3.2KB, 3.9KB)
			// and overflow boundary (6KB) in separate transactions to force 3-way splits
			// and overflow-chain migrations via ON CONFLICT DO UPDATE.
			sizes := []int{1800, 2500, 3200, 3900, 6000}
			for round, sz := range sizes {
				tx, err := db.BeginTx(ctx, nil)
				require.NoError(t, err)
				for i := 10; i < totalRows-10; i += 3 {
					idx := i + (round % 3)
					if idx >= totalRows {
						continue
					}
					k := keyFor(idx)
					payload := makeJSON(sz, fmt.Sprintf("r%d-i%d", round, idx))
					_, err = tx.ExecContext(ctx, upsertSQL,
						"bars", k, "1d", "2025-01-01", "2025-06-01", "cur", "2026-12-26T01:00:00Z",
						"partial", "GapReasonNoEvidence", payload, "OBSERVED", 1, int64(2+round), "2026-12-26T01:00:00Z")
					require.NoError(t, err, "round=%d size=%d key=%s", round, sz, k)
					expected[k] = payload
				}
				require.NoError(t, tx.Commit())
			}

			verify := func(checkDB *sql.DB) {
				var ic string
				require.NoError(t, checkDB.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&ic))
				require.Equal(t, "ok", ic)

				rows, qErr := checkDB.QueryContext(ctx,
					"SELECT instrument_key, json(gaps_jsonb) FROM coverage_watermarks ORDER BY instrument_key")
				require.NoError(t, qErr)
				defer rows.Close()
				seen := 0
				for rows.Next() {
					var k, got string
					require.NoError(t, rows.Scan(&k, &got))
					want, ok := expected[k]
					require.True(t, ok, "unexpected key %s", k)
					require.Equal(t, want, got, "mismatch for key %s", k)
					seen++
				}
				require.NoError(t, rows.Err())
				require.Equal(t, totalRows, seen)
			}

			verify(db)
			require.NoError(t, db.Close())

			reopened, err := sql.Open("sqlite", path+"?mode=rw")
			require.NoError(t, err)
			defer reopened.Close()
			reopened.SetMaxOpenConns(1)
			verify(reopened)
		})
	}
}

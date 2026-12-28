//go:build unit

package repository

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/stretchr/testify/require"
)

func TestGetPeakWeightedTokenStats(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := &usageLogRepository{sql: db}
	start := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)
	end := time.Date(2026, 8, 8, 9, 0, 0, 0, time.UTC)

	mock.ExpectQuery(regexp.QuoteMeta("CASE WHEN s.in_peak THEN 1.0 ELSE 0.5 END")).
		WithArgs(start, end).
		WillReturnRows(sqlmock.NewRows([]string{
			"user_id", "user_label", "weighted_tokens", "total_tokens", "cache_read_tokens", "input_tokens", "output_tokens", "requests",
		}).
			AddRow(int64(1), "zhangsan", "258590000.5000", int64(416170000), int64(160000000), int64(140000000), int64(116170000), int64(2831)).
			AddRow(int64(2), "user#2", "0", int64(0), int64(0), int64(0), int64(0), int64(0)))

	rows, err := repo.GetPeakWeightedTokenStats(context.Background(), start, end, usagestats.UserBreakdownDimension{})

	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, usagestats.PeakWeightedTokenItem{
		UserID:          1,
		UserLabel:       "zhangsan",
		WeightedTokens:  258590000.5,
		TotalTokens:     416170000,
		CacheReadTokens: 160000000,
		InputTokens:     140000000,
		OutputTokens:    116170000,
		Requests:        2831,
	}, rows[0])
	require.Equal(t, "user#2", rows[1].UserLabel)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetPeakWeightedModelBreakdown(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := &usageLogRepository{sql: db}
	start := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)
	end := time.Date(2026, 8, 8, 9, 0, 0, 0, time.UTC)

	mock.ExpectQuery(regexp.QuoteMeta("GROUP BY s.user_id, s.model, s.in_peak, s.in_promo")).
		WithArgs(start, end).
		WillReturnRows(sqlmock.NewRows([]string{
			"user_id", "model", "in_peak", "in_promo",
			"cache_read_tokens", "input_tokens", "output_tokens",
		}).
			AddRow(int64(1), "glm-5.3-flash", true, true, int64(16000000), int64(14000000), int64(11617000)).
			AddRow(int64(1), "glm-5.4", false, false, int64(8000000), int64(10000000), int64(6000000)).
			AddRow(int64(1), "glm-5.3", false, false, int64(136000000), int64(116000000), int64(98553000)))

	details, err := repo.GetPeakWeightedModelBreakdown(context.Background(), start, end, usagestats.UserBreakdownDimension{})

	require.NoError(t, err)
	require.Len(t, details, 3)
	require.Equal(t, usagestats.PeakWeightedModelDetail{
		UserID:          1,
		Model:           "glm-5.3-flash",
		InPeak:          true,
		InPromo:         true,
		CacheReadTokens: 16000000,
		InputTokens:     14000000,
		OutputTokens:    11617000,
	}, details[0])
	require.Equal(t, usagestats.PeakWeightedModelDetail{
		UserID:          1,
		Model:           "glm-5.4",
		InPeak:          false,
		InPromo:         false,
		CacheReadTokens: 8000000,
		InputTokens:     10000000,
		OutputTokens:    6000000,
	}, details[1])
	require.Equal(t, "glm-5.3", details[2].Model)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetPeakWeightedModelBreakdownFlashPromoHasNoEndDate(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := &usageLogRepository{sql: db}
	start := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 26, 0, 0, 0, 0, time.UTC)

	wantPromo := "= 'glm-5.3-flash' AND ul.created_at >= TIMESTAMPTZ '2026-11-24 00:00:00+08:00'"

	mock.ExpectQuery(regexp.QuoteMeta(wantPromo)).
		WithArgs(start, end).
		WillReturnRows(sqlmock.NewRows([]string{
			"user_id", "model", "in_peak", "in_promo",
			"cache_read_tokens", "input_tokens", "output_tokens",
		}))

	details, err := repo.GetPeakWeightedModelBreakdown(context.Background(), start, end, usagestats.UserBreakdownDimension{})

	require.NoError(t, err)
	require.Empty(t, details)
	require.NoError(t, mock.ExpectationsWereMet())
	require.NotContains(t, flashPromoCondition, "2026-12-25")
}

func TestGetPeakWeightedTokenStatsUsesOfficialPeakWindowWithoutGroupJoin(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := &usageLogRepository{sql: db}
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(7 * 24 * time.Hour)

	wantPeak := "EXTRACT(ISODOW FROM ul.created_at AT TIME ZONE 'Asia/Shanghai') < 6 AND to_char(ul.created_at AT TIME ZONE 'Asia/Shanghai', 'HH24:MI') >= '14:00' AND to_char(ul.created_at AT TIME ZONE 'Asia/Shanghai', 'HH24:MI') < '18:00'"

	mock.ExpectQuery(regexp.QuoteMeta(wantPeak)).
		WithArgs(start, end).
		WillReturnRows(sqlmock.NewRows([]string{
			"user_id", "user_label", "weighted_tokens", "total_tokens", "cache_read_tokens", "input_tokens", "output_tokens", "requests",
		}))

	rows, err := repo.GetPeakWeightedTokenStats(context.Background(), start, end, usagestats.UserBreakdownDimension{})

	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetPeakWeightedTokenStatsWithGroupFilter(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := &usageLogRepository{sql: db}
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)

	mock.ExpectQuery(regexp.QuoteMeta("AND ul.group_id = $3")).
		WithArgs(start, end, int64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"user_id", "user_label", "weighted_tokens", "total_tokens", "cache_read_tokens", "input_tokens", "output_tokens", "requests",
		}))

	rows, err := repo.GetPeakWeightedTokenStats(context.Background(), start, end, usagestats.UserBreakdownDimension{GroupID: 7})

	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetPeakWeightedQueriesRestrictToAllowedModels(t *testing.T) {
	db, mock := newSQLMock(t)
	repo := &usageLogRepository{sql: db}
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)

	wantClause := "LOWER(COALESCE(NULLIF(TRIM(ul.upstream_model), ''), ul.model)) IN ('glm-5.4', 'glm-5.3', 'glm-5.3-flash')"

	mock.ExpectQuery(regexp.QuoteMeta(wantClause)).
		WithArgs(start, end).
		WillReturnRows(sqlmock.NewRows([]string{
			"user_id", "user_label", "weighted_tokens", "total_tokens", "cache_read_tokens", "input_tokens", "output_tokens", "requests",
		}))
	rows, err := repo.GetPeakWeightedTokenStats(context.Background(), start, end, usagestats.UserBreakdownDimension{})
	require.NoError(t, err)
	require.Empty(t, rows)

	mock.ExpectQuery(regexp.QuoteMeta(wantClause)).
		WithArgs(start, end).
		WillReturnRows(sqlmock.NewRows([]string{
			"user_id", "model", "in_peak", "in_promo",
			"cache_read_tokens", "input_tokens", "output_tokens",
		}))
	details, err := repo.GetPeakWeightedModelBreakdown(context.Background(), start, end, usagestats.UserBreakdownDimension{})
	require.NoError(t, err)
	require.Empty(t, details)
	require.NoError(t, mock.ExpectationsWereMet())
}

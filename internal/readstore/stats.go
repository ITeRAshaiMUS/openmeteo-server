package readstore

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// FieldStat is one stored grid's coverage (GET /field/stats).
type FieldStat struct {
	Type     string  `json:"type"`
	Points   int32   `json:"points"`
	WithData int32   `json:"with_data"`
	Oldest   *string `json:"oldest"`
	Newest   *string `json:"newest"`
}

// TideStats is the tide cache's coverage (GET /tides/stats).
type TideStats struct {
	LookedUp int32   `json:"looked_up_points"`
	NoSea    int32   `json:"no_sea_points"`
	Stored   int32   `json:"stored_series"`
	Oldest   *string `json:"oldest"`
	Newest   *string `json:"newest"`
}

// StatsReader: the field grid and tide cache stats.
type StatsReader interface {
	// FieldStats is one entry per field_points type, ordered by type; never nil.
	FieldStats(ctx context.Context) ([]FieldStat, error)
	TideStats(ctx context.Context) (TideStats, error)
}

// statsISO is the ISO string of a nullable time.
func statsISO(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := JSISO(t.Truncate(time.Millisecond))
	return &s
}

func (s *Store) FieldStats(ctx context.Context) ([]FieldStat, error) {
	rows, err := s.DB.Query(ctx, `SELECT type, COUNT(*)::int AS points, COUNT(*) FILTER (WHERE has_data)::int AS with_data,
            MIN(fetched_at) AS oldest, MAX(fetched_at) AS newest
     FROM field_points GROUP BY type ORDER BY type`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (FieldStat, error) {
		var s FieldStat
		var oldest, newest *time.Time
		err := row.Scan(&s.Type, &s.Points, &s.WithData, &oldest, &newest)
		s.Oldest, s.Newest = statsISO(oldest), statsISO(newest)
		return s, err
	})
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []FieldStat{}
	}
	return list, nil
}

func (s *Store) TideStats(ctx context.Context) (TideStats, error) {
	var st TideStats
	var oldest, newest *time.Time
	err := s.DB.QueryRow(ctx, `SELECT (SELECT COUNT(*)::int FROM tide_sea_points) AS looked_up_points,
            (SELECT COUNT(*)::int FROM tide_sea_points WHERE sea_lat IS NULL) AS no_sea_points,
            (SELECT COUNT(*)::int FROM tide_series) AS stored_series,
            (SELECT MIN(fetched_at) FROM tide_series) AS oldest,
            (SELECT MAX(fetched_at) FROM tide_series) AS newest`).Scan(&st.LookedUp, &st.NoSea, &st.Stored, &oldest, &newest)
	if err != nil {
		return TideStats{}, err
	}
	st.Oldest, st.Newest = statsISO(oldest), statsISO(newest)
	return st, nil
}

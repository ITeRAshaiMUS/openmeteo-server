package readstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"openmeteo-server/internal/datalog"
)

// DatalogReader: the Data log reads (datalog.Store). Add methods here and implement them on *Store
// in this file, on *svcclient.Collector (internal/svcclient/read_datalog.go) and as routes in
// internal/readapi/datalog.go.
type DatalogReader interface {
	datalog.Store
}

// DatalogRows is a page of rows of the "weather" or "assets" source.
func (s *Store) DatalogRows(ctx context.Context, source string, q datalog.RowQuery) (datalog.RowPage, error) {
	switch source {
	case datalog.SourceWeather:
		return s.weatherRows(ctx, q)
	case datalog.SourceAssets:
		return s.assetRows(ctx, q)
	}
	return datalog.RowPage{}, fmt.Errorf("unknown data source: %s", source)
}

func (s *Store) weatherRows(ctx context.Context, q datalog.RowQuery) (datalog.RowPage, error) {
	ids, err := datalog.CityIDs(q.EntityIDs)
	if err != nil {
		return datalog.RowPage{}, err
	}
	cols := make([]string, len(datalog.CityColumns))
	for i, c := range datalog.CityColumns {
		cols[i] = c.Key
	}
	var rows []datalog.Row
	var total int
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		res, err := s.DB.Query(gctx,
			`SELECT location_id, time, `+strings.Join(cols, ", ")+` FROM weather_readings
			 WHERE location_id = ANY($1::int[]) AND time BETWEEN $2 AND $3
			 ORDER BY time DESC, location_id LIMIT $4 OFFSET $5`,
			ids, q.From, q.To, q.Limit, q.Offset)
		if err != nil {
			return err
		}
		defer res.Close()
		rows = []datalog.Row{}
		for res.Next() {
			var loc int32
			var t time.Time
			var temp, app, hum, prec, wind, dir *float64
			var code *int32
			if err := res.Scan(&loc, &t, &temp, &app, &hum, &prec, &wind, &dir, &code); err != nil {
				return err
			}
			rows = append(rows, datalog.Row{Time: datalog.ISO(t), EntityID: fmt.Sprint(loc),
				Values: datalog.CityValues(temp, app, hum, prec, wind, dir, code)})
		}
		return res.Err()
	})
	g.Go(func() error {
		return s.DB.QueryRow(gctx,
			`SELECT count(*)::int AS n FROM weather_readings WHERE location_id = ANY($1::int[]) AND time BETWEEN $2 AND $3`,
			ids, q.From, q.To).Scan(&total)
	})
	if err := g.Wait(); err != nil {
		return datalog.RowPage{}, err
	}
	return datalog.RowPage{Columns: datalog.CityColumns, Rows: rows, Total: total}, nil
}

func (s *Store) assetRows(ctx context.Context, q datalog.RowQuery) (datalog.RowPage, error) {
	const keys = `SELECT DISTINCT asset_id, time FROM ramus_readings
	              WHERE asset_id = ANY($1::text[]) AND time BETWEEN $2 AND $3`
	var page []datalog.AssetReading
	var total int
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		rows, err := s.DB.Query(gctx,
			`WITH k AS (`+keys+` ORDER BY time DESC, asset_id LIMIT $4 OFFSET $5)
			 SELECT r.asset_id, r.time, r.section, r.data::text
			 FROM ramus_readings r JOIN k USING (asset_id, time)
			 ORDER BY r.time DESC, r.asset_id`,
			q.EntityIDs, q.From, q.To, q.Limit, q.Offset)
		if err != nil {
			return err
		}
		page, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (datalog.AssetReading, error) {
			var r datalog.AssetReading
			var data string
			err := row.Scan(&r.AssetID, &r.Time, &r.Section, &data)
			r.Data = []byte(data)
			return r, err
		})
		return err
	})
	g.Go(func() error {
		return s.DB.QueryRow(gctx, `SELECT count(*)::int AS n FROM (`+keys+`) x`, q.EntityIDs, q.From, q.To).Scan(&total)
	})
	if err := g.Wait(); err != nil {
		return datalog.RowPage{}, err
	}
	return datalog.AssetRows(page, total, func(first, last time.Time) ([]map[string]any, error) {
		rows, err := s.DB.Query(ctx,
			`SELECT * FROM asset_weather
			 WHERE asset_id = ANY($1::text[]) AND time BETWEEN date_trunc('hour', $2::timestamptz) AND $3`,
			q.EntityIDs, first, last)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowToMap)
	})
}

// DatalogAssetEntities lists the assets with their newest reading time and last GPS position.
func (s *Store) DatalogAssetEntities(ctx context.Context) ([]datalog.Entity, error) {
	return datalog.QueryEntities(ctx, s.DB,
		`SELECT a.asset_id AS id, COALESCE(a.name, a.asset_id) AS name, a.asset_type AS subtitle,
		        a.company_name AS "group",
		        (SELECT max(time) FROM ramus_readings r WHERE r.asset_id = a.asset_id) AS "lastTime",
		        (g.data->>'latitude')::float8 AS lat, (g.data->>'longitude')::float8 AS lon
		 FROM ramus_assets_v a
		 LEFT JOIN LATERAL (
		   SELECT data FROM ramus_readings r
		   WHERE r.asset_id = a.asset_id AND r.section = 'gps' AND r.data ? 'latitude'
		   ORDER BY time DESC LIMIT 1
		 ) g ON true
		 ORDER BY a.company_name NULLS LAST, a.name NULLS LAST, a.asset_id`)
}

// DatalogWeatherLastTimes maps location id → its newest fetched_at (locations with readings only).
func (s *Store) DatalogWeatherLastTimes(ctx context.Context) (map[string]string, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT location_id::text, max(fetched_at) FROM weather_readings GROUP BY location_id`)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var id string
	var t *time.Time
	_, err = pgx.ForEachRow(rows, []any{&id, &t}, func() error {
		if t != nil {
			out[id] = JSISO(*t)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

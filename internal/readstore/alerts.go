package readstore

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// AlertReader is every read of collection data the alert service makes (city and asset rules,
// asset zone crossings, ship alerts, voyage events). *Store implements it on the database (MODE=all and the
// collector's Read API); *svcclient.Collector implements it over the Read API (MODE=alerts).
//
// It is kept out of Reader on purpose: the backend never needs it.
type AlertReader interface {
	// WeatherPeaks scans weather_readings of each location in q.LocationIDs over [From, To) for
	// rows meeting "metric op threshold" (thunderstorm: weather_code >= 95, threshold ignored) and
	// returns one entry per requested location, in request order, First nil when nothing met it.
	// Metric must be in PeakMetrics or "thunderstorm", Op "<=" or ">=" (CheckPeakQuery); anything
	// else is an error (400 on the Read API). Never nil.
	WeatherPeaks(ctx context.Context, q PeakQuery) ([]WeatherPeak, error)

	// AssetMetricValues is the current value of an asset metric (asset_speed, asset_offline,
	// asset_rpm, asset_wind, asset_gust, asset_wave) for each active asset, or only assetID when
	// given. Unknown metric = empty list. Never nil.
	AssetMetricValues(ctx context.Context, metric string, assetID *string) ([]AssetValue, error)

	// AssetIdentities lists every asset with its raw RAMUS name and its display name (after renames,
	// COALESCE(display, asset_id) is left to the caller), ordered by asset_id. Never nil.
	AssetIdentities(ctx context.Context) ([]AssetIdentity, error)

	// GPSFixes returns the asset's gps fixes that have latitude and longitude: when since is nil only
	// the latest one, else every fix with time > since, ascending, at most 20000. Times keep the
	// database precision (microseconds). Never nil.
	GPSFixes(ctx context.Context, assetID string, since *time.Time) ([]GPSFix, error)

	// VoyageEvents returns the voyage events (departed, arrived, gap) with ts >= since, ascending.
	// Never nil.
	VoyageEvents(ctx context.Context, since time.Time) ([]VoyageEvent, error)
}

// PeakQuery is the input of WeatherPeaks.
type PeakQuery struct {
	LocationIDs []int     `json:"locationIds"`
	Metric      string    `json:"metric"`
	Op          string    `json:"op"`
	Threshold   float64   `json:"threshold"`
	From        time.Time `json:"from"` // the caller's now, truncated to the hour
	To          time.Time `json:"to"`   // the caller's now + hours ahead
}

// WeatherPeak is one location's result: when the condition is first met, and its most extreme value.
type WeatherPeak struct {
	LocationID int        `json:"locationId"`
	First      *time.Time `json:"first"`
	Peak       *float64   `json:"peak"`
	PeakTime   *time.Time `json:"peakTime"`
}

// AssetValue is the current value of a metric for one asset (nil = unknown). ramus.AssetValue is an
// alias of it.
type AssetValue struct {
	AssetID string   `json:"asset_id"`
	Name    string   `json:"name"`
	Lat     *float64 `json:"lat"`
	Lon     *float64 `json:"lon"`
	Value   *float64 `json:"value"`
}

// AssetIdentity is one row of ramus_assets joined with ramus_assets_v.
type AssetIdentity struct {
	AssetID string  `json:"asset_id"`
	Name    *string `json:"name"`    // ramus_assets.name, as RAMUS sends it
	Display *string `json:"display"` // ramus_assets_v.name, after renames
}

// GPSFix is one gps reading of an asset.
type GPSFix struct {
	Time    time.Time `json:"time"`
	Lat     *float64  `json:"lat"`
	Lon     *float64  `json:"lon"`
	Speed   *float64  `json:"speed"`
	Heading *float64  `json:"heading"`
}

var _ AlertReader = (*Store)(nil)

// PeakMetrics are the weather_readings columns WeatherPeaks may scan: the notify Metrics whitelist
// without "thunderstorm" (which reads weather_code). Only these names are ever put into SQL.
var PeakMetrics = map[string]bool{
	"temperature_2m":       true,
	"apparent_temperature": true,
	"wind_speed_10m":       true,
	"precipitation":        true,
	"relative_humidity_2m": true,
}

// CheckPeakQuery validates the metric and op of a PeakQuery.
func CheckPeakQuery(q PeakQuery) error {
	if q.Metric != "thunderstorm" && !PeakMetrics[q.Metric] {
		return fmt.Errorf("unknown metric: %s", q.Metric)
	}
	if q.Op != "<=" && q.Op != ">=" {
		return fmt.Errorf("op must be <= or >=")
	}
	return nil
}

// peakSQL builds the WeatherPeaks query ($1 location ids, $2 from, $3 to, $4 threshold unless
// thunderstorm). metric and op must have passed CheckPeakQuery.
func peakSQL(metric, op string) string {
	isStorm := metric == "thunderstorm"
	column := metric
	if isStorm {
		column = "weather_code"
	}
	cond := "w." + column + " " + op + " $4"
	peak := "MIN(w." + column + ")"
	switch {
	case isStorm:
		cond = "w.weather_code >= 95"
		peak = "MAX(w.weather_code)"
	case op == ">=":
		peak = "MAX(w." + column + ")"
	}
	order := "DESC"
	if op == "<=" {
		order = "ASC"
	}
	return `SELECT l.id, hit.first, hit.peak::float8, hit.peak_time
       FROM unnest($1::int[]) WITH ORDINALITY AS l(id, ord)
       LEFT JOIN LATERAL (
         SELECT MIN(w.time) AS first,
                ` + peak + ` AS peak,
                (ARRAY_AGG(w.time ORDER BY w.` + column + ` ` + order + `))[1] AS peak_time
         FROM weather_readings w
         WHERE w.location_id = l.id AND w.time >= $2::timestamptz AND w.time < $3::timestamptz
           AND ` + cond + `
       ) hit ON true
       ORDER BY l.ord`
}

func (s *Store) WeatherPeaks(ctx context.Context, q PeakQuery) ([]WeatherPeak, error) {
	if err := CheckPeakQuery(q); err != nil {
		return nil, err
	}
	if len(q.LocationIDs) == 0 {
		return []WeatherPeak{}, nil
	}
	args := []any{q.LocationIDs, q.From, q.To}
	if q.Metric != "thunderstorm" {
		args = append(args, q.Threshold)
	}
	rows, err := s.DB.Query(ctx, peakSQL(q.Metric, q.Op), args...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (WeatherPeak, error) {
		var p WeatherPeak
		err := row.Scan(&p.LocationID, &p.First, &p.Peak, &p.PeakTime)
		return p, err
	})
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []WeatherPeak{}
	}
	return list, nil
}

func arLatest(section string) string {
	return `(SELECT data FROM ramus_readings r WHERE r.asset_id = a.asset_id AND r.section = '` + section + `' ORDER BY time DESC LIMIT 1)`
}

// arValueSQL is valueSql of assetValues (ramus/assetRules.ts): the SQL for each metric's current value.
var arValueSQL = map[string]string{
	"asset_speed":   `(` + arLatest("gps") + `->>'speed')::float8`,
	"asset_offline": `extract(epoch FROM now() - (SELECT max(time) FROM ramus_readings r WHERE r.asset_id = a.asset_id AND r.section = 'gps')) / 60`,
	"asset_rpm":     `(SELECT GREATEST((d->'port'->>'rpm')::float8, (d->'starboard'->>'rpm')::float8, (d->'center'->>'rpm')::float8) FROM ` + arLatest("rpm") + ` AS t(d))`,
	"asset_wind":    `(SELECT wind_speed_10m FROM asset_weather w WHERE w.asset_id = a.asset_id ORDER BY time DESC LIMIT 1)`,
	"asset_gust":    `(SELECT wind_gusts_10m FROM asset_weather w WHERE w.asset_id = a.asset_id ORDER BY time DESC LIMIT 1)`,
	"asset_wave":    `(SELECT wave_height FROM asset_weather w WHERE w.asset_id = a.asset_id ORDER BY time DESC LIMIT 1)`,
}

// AssetMetricValues measures asset_offline against the database's now().
func (s *Store) AssetMetricValues(ctx context.Context, metric string, assetID *string) ([]AssetValue, error) {
	v, ok := arValueSQL[metric]
	if !ok {
		return []AssetValue{}, nil
	}
	rows, err := s.DB.Query(ctx,
		`SELECT a.asset_id, COALESCE(a.name, a.asset_id) AS name,
		        (`+arLatest("gps")+`->>'latitude')::float8 AS lat, (`+arLatest("gps")+`->>'longitude')::float8 AS lon,
		        `+v+` AS value
		 FROM ramus_assets_v a
		 WHERE a.active AND ($1::text IS NULL OR a.asset_id = $1)`,
		assetID)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AssetValue, error) {
		var a AssetValue
		var value any
		if err := row.Scan(&a.AssetID, &a.Name, &a.Lat, &a.Lon, &value); err != nil {
			return a, err
		}
		a.Value = arNumber(value)
		return a, nil
	})
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []AssetValue{}
	}
	return list, nil
}

// arNumber converts a scanned value to the number the TS code ends up using: REAL is node-pg's
// parseFloat of PostgreSQL's shortest text, NUMERIC (extract(epoch) / 60) is compared and rounded as
// Number(text).
func arNumber(v any) *float64 {
	var f float64
	switch x := v.(type) {
	case nil:
		return nil
	case float64:
		f = x
	case float32:
		f, _ = strconv.ParseFloat(strconv.FormatFloat(float64(x), 'g', -1, 32), 64)
	case int16:
		f = float64(x)
	case int32:
		f = float64(x)
	case int64:
		f = float64(x)
	case pgtype.Numeric:
		n, err := x.Float64Value()
		if err != nil || !n.Valid {
			return nil
		}
		f = n.Float64
	default:
		return nil
	}
	return &f
}

func (s *Store) AssetIdentities(ctx context.Context) ([]AssetIdentity, error) {
	rows, err := s.DB.Query(ctx, `SELECT a.asset_id, a.name, v.name AS display
		FROM ramus_assets a JOIN ramus_assets_v v USING (asset_id) ORDER BY a.asset_id`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AssetIdentity, error) {
		var r AssetIdentity
		err := row.Scan(&r.AssetID, &r.Name, &r.Display)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []AssetIdentity{}
	}
	return list, nil
}

func (s *Store) GPSFixes(ctx context.Context, assetID string, since *time.Time) ([]GPSFix, error) {
	order := "DESC LIMIT 1"
	if since != nil {
		order = "ASC LIMIT 20000"
	}
	rows, err := s.DB.Query(ctx,
		`SELECT time, (data->>'latitude')::float8 AS lat, (data->>'longitude')::float8 AS lon,
		        (data->>'speed')::float8 AS speed, (data->>'heading')::float8 AS heading
		 FROM ramus_readings
		 WHERE asset_id = $1 AND section = 'gps' AND data ? 'latitude' AND data ? 'longitude'
		   AND ($2::timestamptz IS NULL OR time > $2)
		 ORDER BY time `+order,
		assetID, since)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (GPSFix, error) {
		var f GPSFix
		err := row.Scan(&f.Time, &f.Lat, &f.Lon, &f.Speed, &f.Heading)
		return f, err
	})
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []GPSFix{}
	}
	return list, nil
}

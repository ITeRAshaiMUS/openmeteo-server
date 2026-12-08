package ramus

// Ship (asset) alert rules (port of ramus/assetRules.ts): limits on each asset's latest telemetry and
// the weather at its position. Checked with the other rules (internal/notify); edge-triggered per asset
// like the city/zone rules.

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AssetMetric is one ASSET_METRICS entry.
type AssetMetric struct {
	Label string `json:"label"`
	Unit  string `json:"unit"`
}

// AssetMetrics is ASSET_METRICS.
var AssetMetrics = map[string]AssetMetric{
	"asset_speed":   {Label: "Speed", Unit: "kn"},
	"asset_offline": {Label: "No position update for", Unit: "min"},
	"asset_rpm":     {Label: "Engine RPM", Unit: "rpm"},
	"asset_wind":    {Label: "Wind at the ship", Unit: "kn"},
	"asset_gust":    {Label: "Gusts at the ship", Unit: "kn"},
	"asset_wave":    {Label: "Waves at the ship", Unit: "m"},
}

// AssetMetricOrder is Object.keys(ASSET_METRICS).
var AssetMetricOrder = []string{"asset_speed", "asset_offline", "asset_rpm", "asset_wind", "asset_gust", "asset_wave"}

// AssetValue is the current value of a metric for one asset (nil = unknown).
type AssetValue struct {
	AssetID string   `json:"asset_id"`
	Name    string   `json:"name"`
	Lat     *float64 `json:"lat"`
	Lon     *float64 `json:"lon"`
	Value   *float64 `json:"value"`
}

func arLatest(section string) string {
	return `(SELECT data FROM ramus_readings r WHERE r.asset_id = a.asset_id AND r.section = '` + section + `' ORDER BY time DESC LIMIT 1)`
}

// arValueSQL is valueSql of assetValues: the SQL for each metric's current value.
var arValueSQL = map[string]string{
	"asset_speed":   `(` + arLatest("gps") + `->>'speed')::float8`,
	"asset_offline": `extract(epoch FROM now() - (SELECT max(time) FROM ramus_readings r WHERE r.asset_id = a.asset_id AND r.section = 'gps')) / 60`,
	"asset_rpm":     `(SELECT GREATEST((d->'port'->>'rpm')::float8, (d->'starboard'->>'rpm')::float8, (d->'center'->>'rpm')::float8) FROM ` + arLatest("rpm") + ` AS t(d))`,
	"asset_wind":    `(SELECT wind_speed_10m FROM asset_weather w WHERE w.asset_id = a.asset_id ORDER BY time DESC LIMIT 1)`,
	"asset_gust":    `(SELECT wind_gusts_10m FROM asset_weather w WHERE w.asset_id = a.asset_id ORDER BY time DESC LIMIT 1)`,
	"asset_wave":    `(SELECT wave_height FROM asset_weather w WHERE w.asset_id = a.asset_id ORDER BY time DESC LIMIT 1)`,
}

// AssetValues is assetValues: the current value of a metric for each active asset (or only assetID,
// when given). Unknown metric = empty list. Never nil.
func AssetValues(ctx context.Context, db *pgxpool.Pool, metric string, assetID *string) ([]AssetValue, error) {
	v, ok := arValueSQL[metric]
	if !ok {
		return []AssetValue{}, nil
	}
	rows, err := db.Query(ctx,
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

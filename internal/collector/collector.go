// Package collector fetches hourly Open-Meteo data for tracked locations and stores it
// (port of server/src/collector.ts).
package collector

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"time"

	"openmeteo-server/internal/openmeteo"
	"openmeteo-server/internal/sched"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Location is a row of the locations table (LocationRow).
type Location struct {
	ID        int       `json:"id" db:"id"`
	Name      string    `json:"name" db:"name"`
	Country   *string   `json:"country" db:"country"`
	Admin1    *string   `json:"admin1" db:"admin1"`
	Latitude  float64   `json:"latitude" db:"latitude"`
	Longitude float64   `json:"longitude" db:"longitude"`
	Timezone  *string   `json:"timezone" db:"timezone"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
}

// MarshalJSON writes created_at like node-pg + JSON.stringify (Date.toISOString).
func (l Location) MarshalJSON() ([]byte, error) {
	type plain Location
	return json.Marshal(struct {
		plain
		CreatedAt string `json:"created_at"`
	}{plain(l), l.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z")})
}

// ScanLocations collects `SELECT * FROM locations ...` rows; never nil.
func ScanLocations(rows pgx.Rows) ([]Location, error) {
	list, err := pgx.CollectRows(rows, pgx.RowToStructByName[Location])
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []Location{}
	}
	return list, nil
}

const upsertSQL = `
INSERT INTO weather_readings (
  location_id, time, temperature_2m, apparent_temperature,
  relative_humidity_2m, precipitation, wind_speed_10m, wind_direction_10m, weather_code
)
SELECT $1, to_timestamp(u.t), u.temp, u.app, u.rh, u.pr, u.ws, u.wd, u.wc
FROM unnest(
  $2::double precision[], $3::double precision[], $4::double precision[],
  $5::double precision[], $6::double precision[], $7::double precision[],
  $8::double precision[], $9::int[]
) AS u(t, temp, app, rh, pr, ws, wd, wc)
ON CONFLICT (location_id, time) DO UPDATE SET
  temperature_2m       = EXCLUDED.temperature_2m,
  apparent_temperature = EXCLUDED.apparent_temperature,
  relative_humidity_2m = EXCLUDED.relative_humidity_2m,
  precipitation        = EXCLUDED.precipitation,
  wind_speed_10m       = EXCLUDED.wind_speed_10m,
  wind_direction_10m   = EXCLUDED.wind_direction_10m,
  weather_code         = EXCLUDED.weather_code,
  fetched_at           = now()
`

// weatherCodes converts the weather_code series for the int[] parameter (nil stays NULL).
func weatherCodes(v []*float64) []*int32 {
	if v == nil {
		return nil
	}
	out := make([]*int32, len(v))
	for i, f := range v {
		if f != nil {
			n := int32(math.Round(*f))
			out[i] = &n
		}
	}
	return out
}

// UpsertHourly writes an hourly series for one location (insert or update by hour). Returns rows written.
func UpsertHourly(ctx context.Context, db *pgxpool.Pool, locationID int, h *openmeteo.HourlySeries) (int64, error) {
	tag, err := db.Exec(ctx, upsertSQL,
		locationID,
		h.Time,
		h.Temperature2m,
		h.ApparentTemperature,
		h.RelativeHumidity2m,
		h.Precipitation,
		h.WindSpeed10m,
		h.WindDirection10m,
		weatherCodes(h.WeatherCode),
	)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// CollectLocation fetches hourly data for one location from Open-Meteo and upserts it, recording a
// collection_runs row. Returns rows written. (TS defaults: pastDays 1, forecastDays 7.)
func CollectLocation(ctx context.Context, db *pgxpool.Pool, loc Location, pastDays, forecastDays int) (int64, error) {
	var runID int
	if err := db.QueryRow(ctx,
		`INSERT INTO collection_runs (location_id, status) VALUES ($1, 'running') RETURNING id`,
		loc.ID,
	).Scan(&runID); err != nil {
		return 0, err
	}

	rows, err := func() (int64, error) {
		h, err := openmeteo.FetchHourly(ctx, loc.Latitude, loc.Longitude, pastDays, forecastDays)
		if err != nil {
			return 0, err
		}
		return UpsertHourly(ctx, db, loc.ID, h)
	}()
	if err == nil {
		_, err = db.Exec(ctx,
			`UPDATE collection_runs SET status = 'success', rows_upserted = $2, finished_at = now() WHERE id = $1`,
			runID, rows,
		)
		if err == nil {
			return rows, nil
		}
	}
	// Record the failure even if ctx was cancelled meanwhile.
	if _, uerr := db.Exec(context.WithoutCancel(ctx),
		`UPDATE collection_runs SET status = 'error', error = $2, finished_at = now() WHERE id = $1`,
		runID, err.Error(),
	); uerr != nil {
		return 0, uerr
	}
	return 0, err
}

// Result is one entry of CollectAll: rows on success, error otherwise.
type Result struct {
	LocationID int     `json:"locationId"`
	Rows       *int64  `json:"rows,omitempty"`
	Error      *string `json:"error,omitempty"`
}

// CollectAll collects every location (1 past day, 7 forecast days), sequentially on purpose:
// keeps us well within Open-Meteo's fair-use limits. Never nil.
func CollectAll(ctx context.Context, db *pgxpool.Pool) ([]Result, error) {
	rows, err := db.Query(ctx, `SELECT * FROM locations ORDER BY id`)
	if err != nil {
		return nil, err
	}
	locations, err := ScanLocations(rows)
	if err != nil {
		return nil, err
	}
	results := []Result{}
	for _, loc := range locations {
		n, err := CollectLocation(ctx, db, loc, 1, 7)
		if err != nil {
			msg := err.Error()
			results = append(results, Result{LocationID: loc.ID, Error: &msg})
		} else {
			results = append(results, Result{LocationID: loc.ID, Rows: &n})
		}
	}
	return results, nil
}

// StartScheduler collects every location every intervalMinutes (first run after one interval,
// like setInterval). 0 / negative disables it.
func StartScheduler(ctx context.Context, db *pgxpool.Pool, intervalMinutes float64) {
	if !(intervalMinutes > 0) {
		log.Println("Scheduled collection disabled")
		return
	}
	log.Printf("Scheduled collection every %v minute(s)", intervalMinutes)
	interval := sched.Minutes(intervalMinutes)
	sched.Every(ctx, "collector", interval, interval, func(ctx context.Context) {
		results, err := CollectAll(ctx, db)
		if err != nil {
			log.Printf("[collector] run failed: %v", err)
			return
		}
		ok := 0
		for _, r := range results {
			if r.Error == nil {
				ok++
			}
		}
		log.Printf("[collector] %d/%d locations collected", ok, len(results))
	})
}

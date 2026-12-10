package readstore

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// WeatherReader: the reads of weather_readings and collection_runs behind /locations*, /map and
// /history/days. The locations table belongs to the backend, so these return readings keyed by
// location_id and the backend joins them with its locations.
type WeatherReader interface {
	// WeatherSummary is, per location that has readings, its reading count and latest fetched_at.
	WeatherSummary(ctx context.Context) ([]WeatherSummary, error)
	// CollectionRuns is the latest limit collection_runs of a location, newest first.
	CollectionRuns(ctx context.Context, locationID, limit int) ([]Row, error)
	// WeatherReadings is up to 5000 readings of a location in [from, to] (nil: unbounded), by time.
	WeatherReadings(ctx context.Context, locationID int, from, to *time.Time) ([]Row, error)
	// WeatherDaily is the daily aggregates of a location over the last days days (now() of the
	// database), with days cut in time zone tz. An unknown tz is the query's error.
	WeatherDaily(ctx context.Context, locationID int, tz string, days int) ([]Row, error)
	// WeatherNearest is the reading of a location closest to now (every column), nil when none.
	WeatherNearest(ctx context.Context, locationID int) (Row, error)
	// WeatherAt is, per location, the reading closest to at within ±90 minutes, plus the time
	// span of all readings.
	WeatherAt(ctx context.Context, at time.Time) (WeatherAt, error)
	// WeatherDays counts readings per day in time zone tz for the days around [from, to]
	// ("YYYY-MM-DD"; one extra day each side, the caller trims). An unknown tz is the query's error.
	WeatherDays(ctx context.Context, from, to, tz string) ([]WeatherDay, error)
}

// WeatherSummary is one location's reading count and last fetch (ISO string).
type WeatherSummary struct {
	LocationID    int     `json:"location_id"`
	ReadingCount  int     `json:"reading_count"`
	LastFetchedAt *string `json:"last_fetched_at"`
}

// WeatherAt is the answer of WeatherAt: range {min, max} (ISO strings or null) and the nearest
// reading of every location that has one (location_id plus the reading columns of /map).
type WeatherAt struct {
	Range    Row   `json:"range"`
	Readings []Row `json:"readings"`
}

// WeatherDay is the reading count of one day.
type WeatherDay struct {
	Day string `json:"day"`
	N   int    `json:"n"`
}

func (s *Store) WeatherSummary(ctx context.Context) ([]WeatherSummary, error) {
	rows, err := s.DB.Query(ctx, `
    SELECT location_id, COUNT(time)::int AS reading_count, MAX(fetched_at) AS last_fetched_at
    FROM weather_readings
    GROUP BY location_id
    ORDER BY location_id`)
	if err != nil {
		return nil, err
	}
	out := []WeatherSummary{}
	for rows.Next() {
		var (
			w    WeatherSummary
			last *time.Time
		)
		if err := rows.Scan(&w.LocationID, &w.ReadingCount, &last); err != nil {
			rows.Close()
			return nil, err
		}
		if last != nil {
			iso := JSISO(*last)
			w.LastFetchedAt = &iso
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) CollectionRuns(ctx context.Context, locationID, limit int) ([]Row, error) {
	return QueryMaps(ctx, s.DB,
		`SELECT * FROM collection_runs WHERE location_id = $1 ORDER BY started_at DESC LIMIT $2`,
		locationID, limit)
}

func (s *Store) WeatherReadings(ctx context.Context, locationID int, from, to *time.Time) ([]Row, error) {
	return QueryMaps(ctx, s.DB,
		`SELECT time, temperature_2m, apparent_temperature, relative_humidity_2m,
            precipitation, wind_speed_10m, wind_direction_10m, weather_code
     FROM weather_readings
     WHERE location_id = $1
       AND ($2::timestamptz IS NULL OR time >= $2)
       AND ($3::timestamptz IS NULL OR time <= $3)
     ORDER BY time
     LIMIT 5000`,
		locationID, from, to)
}

func (s *Store) WeatherDaily(ctx context.Context, locationID int, tz string, days int) ([]Row, error) {
	return QueryMaps(ctx, s.DB,
		`SELECT to_char(time AT TIME ZONE $2, 'YYYY-MM-DD') AS day,
            MIN(temperature_2m) AS temp_min,
            MAX(temperature_2m) AS temp_max,
            ROUND(AVG(temperature_2m)::numeric, 1)::float8 AS temp_avg,
            ROUND(SUM(precipitation)::numeric, 1)::float8  AS precip_sum,
            MAX(wind_speed_10m) AS wind_max,
            COUNT(*)::int       AS hours
     FROM weather_readings
     WHERE location_id = $1 AND time >= now() - make_interval(days => $3::int)
     GROUP BY day
     ORDER BY day`,
		locationID, tz, days)
}

func (s *Store) WeatherNearest(ctx context.Context, locationID int) (Row, error) {
	return QueryMap(ctx, s.DB,
		`SELECT * FROM weather_readings WHERE location_id = $1
       ORDER BY abs(extract(epoch FROM time - now())) LIMIT 1`,
		locationID)
}

func (s *Store) WeatherAt(ctx context.Context, at time.Time) (WeatherAt, error) {
	// DISTINCT ON keeps the first row per location: the closest one, the earlier on a tie.
	readings, err := QueryMaps(ctx, s.DB,
		`SELECT DISTINCT ON (w.location_id)
              w.location_id, w.time, w.temperature_2m, w.apparent_temperature, w.relative_humidity_2m,
              w.precipitation, w.wind_speed_10m, w.wind_direction_10m, w.weather_code
       FROM weather_readings w
       WHERE w.time BETWEEN $1::timestamptz - interval '90 minutes'
                        AND $1::timestamptz + interval '90 minutes'
       ORDER BY w.location_id, abs(extract(epoch FROM w.time - $1::timestamptz)), w.time`, at)
	if err != nil {
		return WeatherAt{}, err
	}
	rng, err := QueryMap(ctx, s.DB, `SELECT MIN(time) AS min, MAX(time) AS max FROM weather_readings`)
	if err != nil {
		return WeatherAt{}, err
	}
	return WeatherAt{Range: rng, Readings: readings}, nil
}

func (s *Store) WeatherDays(ctx context.Context, from, to, tz string) ([]WeatherDay, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT to_char(time AT TIME ZONE $3, 'YYYY-MM-DD') AS day, COUNT(*)::int AS n
		 FROM weather_readings
		 WHERE time >= ($1::date - 1) AND time < ($2::date + 2)
		 GROUP BY day ORDER BY day`,
		from, to, tz)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[WeatherDay])
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []WeatherDay{}
	}
	return list, nil
}

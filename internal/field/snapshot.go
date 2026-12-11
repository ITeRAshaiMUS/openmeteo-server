package field

// Weather history: field_points is overwritten by every fetch, so the hours around now are also
// kept in collection.weather_snapshots.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	snapshotBefore = 6 * time.Hour // a fetch corrects hours up to this old...
	snapshotAfter  = 3 * time.Hour // ...and gives the hours until the next fetch
)

// snapshotColumns: the value column and the direction column ("" = none) of each kept series.
var snapshotColumns = map[SeriesType][2]string{
	Wind:         {"wind_speed", "wind_dir"},
	WindGusts10m: {"wind_gust", ""},
	Waves:        {"wave_height", "wave_dir"},
	SeaLevel:     {"sea_level", ""},
}

// inSnapshotArea: Indonesian waters. The map also fetches the rest of the world, which is not kept.
func inSnapshotArea(p Point) bool {
	return p.Lat >= -11 && p.Lat <= 8 && p.Lon >= 95 && p.Lon <= 141
}

type snapshotRows struct {
	lat, lon []float64
	ts       []time.Time
	mag      []float64
	dir      []*int16
}

// snapshotOf picks the hours of o to keep, for a fetch at now.
func snapshotOf(o *outMap, now time.Time) snapshotRows {
	var r snapshotRows
	for i, p := range o.keys {
		s := o.vals[i]
		if s == nil || !inSnapshotArea(p) {
			continue
		}
		for h, v := range s.Mag {
			at := time.Unix(int64(s.Start), 0).Add(time.Duration(h) * time.Hour)
			if v == nil || at.Before(now.Add(-snapshotBefore)) || at.After(now.Add(snapshotAfter)) {
				continue
			}
			var dir *int16
			if h < len(s.Dir) && s.Dir[h] != nil {
				d := int16(*s.Dir[h])
				dir = &d
			}
			r.lat, r.lon = append(r.lat, p.Lat), append(r.lon, p.Lon)
			r.ts, r.mag, r.dir = append(r.ts, at), append(r.mag, *v), append(r.dir, dir)
		}
	}
	return r
}

func storeSnapshots(ctx context.Context, db *pgxpool.Pool, t SeriesType, o *outMap, now time.Time) error {
	cols, ok := snapshotColumns[t]
	if !ok {
		return nil
	}
	r := snapshotOf(o, now)
	if len(r.ts) == 0 {
		return nil
	}
	names, values := []string{cols[0]}, []string{"mag"}
	if cols[1] != "" {
		names, values = append(names, cols[1]), append(values, "dir")
	}
	set := make([]string, len(names))
	for i, n := range names {
		set[i] = n + " = EXCLUDED." + n
	}
	// Ordered, so that two fetches storing the same cells cannot deadlock.
	_, err := db.Exec(ctx, fmt.Sprintf(
		`INSERT INTO collection.weather_snapshots (lat, lon, valid_ts, fetched_ts, %s)
		 SELECT lat, lon, ts, $6, %s
		 FROM unnest($1::float8[], $2::float8[], $3::timestamptz[], $4::real[], $5::smallint[]) AS x(lat, lon, ts, mag, dir)
		 ORDER BY lat, lon, ts
		 ON CONFLICT (lat, lon, valid_ts) DO UPDATE SET fetched_ts = EXCLUDED.fetched_ts, %s`,
		strings.Join(names, ", "), strings.Join(values, ", "), strings.Join(set, ", ")),
		r.lat, r.lon, r.ts, r.mag, r.dir, now)
	return err
}

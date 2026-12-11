package positions

import (
	"context"
	"log"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/sched"
)

const (
	// margin: how far around a window points influence each other's flags.
	margin = 30 * time.Minute
	// deadLetterDays is how long unusable readings are kept for inspection.
	deadLetterDays = 14
	// rebuildDays is what the nightly rebuild covers (RAMUS data may arrive up to a week late).
	rebuildDays = 8
	// nightlyHour is the local hour (RAMUS_TIMEZONE) of the nightly run, after ramus.Reconcile.
	nightlyHour = 5
)

type deadLetter struct {
	ts     time.Time
	reason string
	data   string
}

// Rebuild writes collection.positions for one asset's telemetry in [from, to] and returns how many
// points it covers. Safe to repeat: same readings, same rows.
func Rebuild(ctx context.Context, db *pgxpool.Pool, assetID string, from, to time.Time) (int, error) {
	// Points up to margin around the window may get new flags, so they are rewritten too; the
	// second margin only gives those their neighbours.
	lo, hi := from.Add(-margin), to.Add(margin)
	pts, dead, err := load(ctx, db, assetID, lo.Add(-margin), hi.Add(margin))
	if err != nil {
		return 0, err
	}
	Check(pts)
	before := func(t time.Time) int { // how many points are before t
		return sort.Search(len(pts), func(i int) bool { return !pts[i].Time.Before(t) })
	}
	after := func(t time.Time) int { // index of the first point after t
		return sort.Search(len(pts), func(i int) bool { return pts[i].Time.After(t) })
	}
	covered := after(to) - before(from)
	pts = pts[before(lo):after(hi)]

	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := upsert(ctx, tx, assetID, pts); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM collection.dead_letters WHERE asset_id = $1 AND ts BETWEEN $2 AND $3`, assetID, lo, hi); err != nil {
		return 0, err
	}
	oldest := time.Now().AddDate(0, 0, -deadLetterDays)
	for _, d := range dead {
		if d.ts.Before(lo) || d.ts.After(hi) || d.ts.Before(oldest) {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO collection.dead_letters (asset_id, ts, reason, data) VALUES ($1, $2, $3, $4::text::jsonb)
			ON CONFLICT (asset_id, ts) DO UPDATE SET reason = EXCLUDED.reason, data = EXCLUDED.data`, assetID, d.ts, d.reason, d.data); err != nil {
			return 0, err
		}
	}
	return covered, tx.Commit(ctx)
}

// load reads the gps, rpm and flowmeter sections in [from, to] as points in time order.
func load(ctx context.Context, db *pgxpool.Pool, assetID string, from, to time.Time) ([]Point, []deadLetter, error) {
	rows, err := db.Query(ctx,
		`SELECT section, time, data::text, fetched_at FROM ramus_readings
		 WHERE asset_id = $1 AND section IN ('gps', 'rpm', 'flowmeter') AND time BETWEEN $2 AND $3
		 ORDER BY time`, assetID, from, to)
	if err != nil {
		return nil, nil, err
	}
	var pts []Point
	var dead []deadLetter
	rpm, fuel := map[int64]*float64{}, map[int64]*float64{}
	var section, data string
	var ts, fetched time.Time
	_, err = pgx.ForEachRow(rows, []any{&section, &ts, &data, &fetched}, func() error {
		switch section {
		case "rpm":
			rpm[ts.UnixMicro()] = parseRPM([]byte(data))
		case "flowmeter":
			fuel[ts.UnixMicro()] = parseFuelRate([]byte(data))
		default:
			p, err := parseGPS(ts, []byte(data), fetched)
			if err != nil {
				dead = append(dead, deadLetter{ts, err.Error(), data})
			} else {
				pts = append(pts, p)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for i := range pts {
		k := pts[i].Time.UnixMicro()
		pts[i].RPM, pts[i].FuelRate = rpm[k], fuel[k]
	}
	return pts, dead, nil
}

// upsert writes pts; rows that already hold the same values are left alone (no rewrite of
// compressed chunks on a repeat).
func upsert(ctx context.Context, tx pgx.Tx, assetID string, pts []Point) error {
	for len(pts) > 0 {
		n := min(len(pts), 1000)
		chunk := pts[:n]
		pts = pts[n:]
		ts, received := make([]time.Time, n), make([]time.Time, n)
		lat, lon := make([]float64, n), make([]float64, n)
		sog, heading, rpm, fuel := make([]*float64, n), make([]*float64, n), make([]*float64, n), make([]*float64, n)
		flags := make([]int16, n)
		for i, p := range chunk {
			ts[i], received[i], lat[i], lon[i] = p.Time, p.Received, p.Lat, p.Lon
			sog[i], heading[i], rpm[i], fuel[i], flags[i] = p.SOG, p.Heading, p.RPM, p.FuelRate, p.Flags
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO collection.positions AS p (asset_id, ts, received_ts, lat, lon, sog, heading, rpm, fuel_rate, qc_flags)
			 SELECT $1, * FROM unnest($2::timestamptz[], $3::timestamptz[], $4::float8[], $5::float8[],
			                          $6::real[], $7::real[], $8::real[], $9::real[], $10::smallint[])
			 ON CONFLICT (asset_id, ts) DO UPDATE SET
			   received_ts = EXCLUDED.received_ts, lat = EXCLUDED.lat, lon = EXCLUDED.lon, sog = EXCLUDED.sog,
			   heading = EXCLUDED.heading, rpm = EXCLUDED.rpm, fuel_rate = EXCLUDED.fuel_rate, qc_flags = EXCLUDED.qc_flags
			 WHERE (p.received_ts, p.lat, p.lon, p.sog, p.heading, p.rpm, p.fuel_rate, p.qc_flags) IS DISTINCT FROM
			       (EXCLUDED.received_ts, EXCLUDED.lat, EXCLUDED.lon, EXCLUDED.sog, EXCLUDED.heading, EXCLUDED.rpm, EXCLUDED.fuel_rate, EXCLUDED.qc_flags)`,
			assetID, ts, received, lat, lon, sog, heading, rpm, fuel, flags); err != nil {
			return err
		}
	}
	return nil
}

// RebuildRange runs Rebuild day by day for assetID ("" = every asset with GPS readings) over the
// stored telemetry in [from, to] (zero = no limit). progress is called after each asset.
func RebuildRange(ctx context.Context, db *pgxpool.Pool, assetID string, from, to time.Time, progress func(assetID string, points int)) error {
	type span struct {
		id          string
		first, last time.Time
	}
	rows, err := db.Query(ctx,
		`SELECT asset_id, min(time), max(time) FROM ramus_readings
		 WHERE section = 'gps' AND ($1 = '' OR asset_id = $1)
		   AND ($2::timestamptz IS NULL OR time >= $2) AND ($3::timestamptz IS NULL OR time <= $3)
		 GROUP BY asset_id ORDER BY asset_id`, assetID, orNull(from), orNull(to))
	if err != nil {
		return err
	}
	spans, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (s span, err error) {
		return s, r.Scan(&s.id, &s.first, &s.last)
	})
	if err != nil {
		return err
	}
	for _, s := range spans {
		total := 0
		for start := s.first; !start.After(s.last); start = start.Add(24 * time.Hour) {
			stop := start.Add(24*time.Hour - time.Microsecond)
			if stop.After(s.last) {
				stop = s.last
			}
			n, err := Rebuild(ctx, db, s.id, start, stop)
			if err != nil {
				return err
			}
			total += n
		}
		if progress != nil {
			progress(s.id, total)
		}
	}
	return nil
}

func orNull(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Nightly rebuilds the last days (repairing anything a failed Rebuild left out) and drops old
// dead letters.
func Nightly(ctx context.Context, db *pgxpool.Pool) error {
	if err := RebuildRange(ctx, db, "", time.Now().AddDate(0, 0, -rebuildDays), time.Time{}, nil); err != nil {
		return err
	}
	_, err := db.Exec(ctx, `DELETE FROM collection.dead_letters WHERE ts < now() - $1::int * interval '1 day'`, deadLetterDays)
	return err
}

// StartScheduler runs Nightly every night.
func StartScheduler(ctx context.Context, db *pgxpool.Pool) {
	sched.Daily(ctx, "positions", nightlyHour, config.Get().Ramus.Timezone, func(ctx context.Context) {
		if err := Nightly(ctx, db); err != nil {
			log.Printf("[positions] nightly rebuild failed: %v", err)
		}
	})
}

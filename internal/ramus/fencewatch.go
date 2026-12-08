package ramus

// Assets entering and leaving geofences (port of ramus/fenceWatch.ts).
//
// For every zone with watch_assets on (optionally only for watch_asset_ids), each asset's GPS fixes are
// walked in time order from where the last check stopped; every boundary crossing becomes a notification
// ("Asset 55 entered Zone 1"). The first time an asset/zone pair is seen, its state is set from the latest
// fix without announcing anything. Runs after each telemetry ingest (AfterIngest) and when a zone's
// watch settings change (geofence.CheckAssetFences).

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/geofence"
	"openmeteo-server/internal/notify/store"
)

type fwState struct {
	assetID  string
	fenceID  int
	inside   bool
	since    time.Time
	lastTime time.Time
}

type fwFix struct {
	time    time.Time
	lat     *float64
	lon     *float64
	speed   *float64
	heading *float64
}

var fwRunning atomic.Bool

// fwMS truncates to milliseconds, as node-pg Dates do.
func fwMS(t time.Time) time.Time { return t.Truncate(time.Millisecond) }

// fwLocalTime is localTime: "2024-05-01 14:02 (UTC+7)" in the RAMUS timezone.
func fwLocalTime(t time.Time, tz int) string {
	d := fwMS(t).UTC().Add(time.Duration(tz) * time.Hour)
	sign := ""
	if tz >= 0 {
		sign = "+"
	}
	return d.Format("2006-01-02 15:04") + " (UTC" + sign + fmt.Sprint(tz) + ")"
}

// fwNum is a nullable number as JS arithmetic sees it (null → 0).
func fwNum(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// fwCrossingBody is the notification body of a crossing.
func fwCrossingBody(fix fwFix, tz int) string {
	var extra []string
	if fix.speed != nil {
		extra = append(extra, jsNumberString(geo.JSRound(*fix.speed*10)/10)+" kn")
	}
	if fix.heading != nil {
		extra = append(extra, "heading "+jsNumberString(geo.JSRound(*fix.heading))+"°")
	}
	body := "Crossed the zone boundary at " + fwLocalTime(fix.time, tz)
	if len(extra) > 0 {
		body += " · " + strings.Join(extra, ", ")
	}
	return body
}

// CheckAssetFences is checkAssetFences: check all watched zones; returns how many crossings were
// announced. A call while a check is running returns 0 straight away.
func CheckAssetFences(ctx context.Context, db *pgxpool.Pool) (int, error) {
	if !fwRunning.CompareAndSwap(false, true) {
		return 0, nil
	}
	defer fwRunning.Store(false)

	fences, err := geofence.Query(ctx, db, `WHERE watch_assets AND listed`)
	if err != nil {
		return 0, err
	}
	if len(fences) == 0 {
		return 0, nil
	}
	type asset struct{ id, name string }
	rows, err := db.Query(ctx, `SELECT asset_id, COALESCE(name, asset_id) AS name FROM ramus_assets_v`)
	if err != nil {
		return 0, err
	}
	assets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (asset, error) {
		var a asset
		err := row.Scan(&a.id, &a.name)
		return a, err
	})
	if err != nil {
		return 0, err
	}
	rows, err = db.Query(ctx, `SELECT asset_id, fence_id, inside, since, last_time FROM asset_fence_state`)
	if err != nil {
		return 0, err
	}
	states, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (fwState, error) {
		var s fwState
		err := row.Scan(&s.assetID, &s.fenceID, &s.inside, &s.since, &s.lastTime)
		s.since, s.lastTime = fwMS(s.since), fwMS(s.lastTime)
		return s, err
	})
	if err != nil {
		return 0, err
	}
	key := func(assetID string, fenceID int) string { return fmt.Sprintf("%s|%d", assetID, fenceID) }
	stateOf := map[string]fwState{}
	for _, s := range states {
		stateOf[key(s.assetID, s.fenceID)] = s
	}
	tz := config.Get().Ramus.Timezone
	announced := 0

	// New fixes since the oldest checkpoint (or just the latest fix when starting).
	query := func(assetID string, since *time.Time) ([]fwFix, error) {
		order := "DESC LIMIT 1"
		if since != nil {
			order = "ASC LIMIT 20000"
		}
		rows, err := db.Query(ctx,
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
		return pgx.CollectRows(rows, func(row pgx.CollectableRow) (fwFix, error) {
			var f fwFix
			err := row.Scan(&f.time, &f.lat, &f.lon, &f.speed, &f.heading)
			f.time = fwMS(f.time)
			return f, err
		})
	}

	for _, a := range assets {
		var watching []geofence.Fence
		for _, f := range fences {
			if len(f.WatchAssetIDs) == 0 || slices.Contains(f.WatchAssetIDs, a.id) {
				watching = append(watching, f)
			}
		}
		if len(watching) == 0 {
			continue
		}
		var from *time.Time
		known := 0
		for _, f := range watching {
			if s, ok := stateOf[key(a.id, f.ID)]; ok {
				known++
				if from == nil || s.lastTime.Before(*from) {
					t := s.lastTime
					from = &t
				}
			}
		}
		fixes, err := query(a.id, from)
		if err != nil {
			return announced, err
		}
		// Nothing new, but a zone was just switched on: start it from the latest fix.
		if len(fixes) == 0 && known < len(watching) {
			if fixes, err = query(a.id, nil); err != nil {
				return announced, err
			}
		}
		if len(fixes) == 0 {
			continue
		}
		latest := fixes[len(fixes)-1]

		for _, f := range watching {
			shape := f.ToShape()
			st, ok := stateOf[key(a.id, f.ID)]
			if !ok {
				// First look: remember where it is now, without announcing.
				fix := fixes[0]
				if from != nil {
					fix = latest
				}
				st = fwState{assetID: a.id, fenceID: f.ID, inside: geo.FenceContainsPoint(shape, fwNum(fix.lat), fwNum(fix.lon)),
					since: fix.time, lastTime: fix.time}
			} else {
				for _, fix := range fixes {
					if !fix.time.After(st.lastTime) {
						continue
					}
					inside := geo.FenceContainsPoint(shape, fwNum(fix.lat), fwNum(fix.lon))
					if inside != st.inside {
						verb := "left"
						if inside {
							verb = "entered"
						}
						body := fwCrossingBody(fix, tz)
						color := f.Color
						fenceID := f.ID
						if err := store.InsertNotification(ctx, db, store.NewNotification{
							Kind:    "asset-fence",
							Title:   a.name + " " + verb + " " + f.Name,
							Body:    &body,
							Color:   &color,
							Lat:     fix.lat,
							Lon:     fix.lon,
							FenceID: &fenceID,
						}); err != nil {
							return announced, err
						}
						announced++
						st.inside, st.since = inside, fix.time
					}
					st.lastTime = fix.time
				}
			}
			if _, err := db.Exec(ctx,
				`INSERT INTO asset_fence_state (asset_id, fence_id, inside, since, last_time) VALUES ($1, $2, $3, $4, $5)
				 ON CONFLICT (asset_id, fence_id) DO UPDATE SET inside = EXCLUDED.inside, since = EXCLUDED.since, last_time = EXCLUDED.last_time`,
				st.assetID, st.fenceID, st.inside, st.since, st.lastTime); err != nil {
				return announced, err
			}
		}
	}
	return announced, nil
}

package voyage

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/geo"
)

// ErrNotUnknownStop: the call does not exist (any more) or is not an unknown stop.
var ErrNotUnknownStop = errors.New("not an unknown stop")

// confirming makes a double click wait for the first one's rebuild.
var confirming sync.Mutex

// ConfirmStop makes the place of an unknown stop a port, and rebuilds the vessels that stopped
// there.
func ConfirmStop(ctx context.Context, db *pgxpool.Pool, callID int64, name string, radiusKm float64) (extraPortID int64, err error) {
	confirming.Lock()
	defer confirming.Unlock()

	var lat, lon float64
	err = db.QueryRow(ctx, `SELECT lat, lon FROM collection.port_calls WHERE id = $1 AND kind = 'unknown'`, callID).Scan(&lat, &lon)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotUnknownStop
	}
	if err != nil {
		return 0, err
	}
	stops, err := unknownStops(ctx, db)
	if err != nil {
		return 0, err
	}
	// An unknown stop inside a confirmed port is left from a rebuild that failed: no second port.
	extraPortID, plat, plon, pradius, err := portAround(ctx, db, lat, lon)
	if err != nil {
		return 0, err
	}
	if extraPortID != 0 {
		lat, lon, radiusKm = plat, plon, max(radiusKm, pradius)
		_, err = db.Exec(ctx, `UPDATE collection.extra_ports SET name = $2, radius_km = $3 WHERE id = $1`, extraPortID, name, radiusKm)
	} else {
		err = db.QueryRow(ctx, `INSERT INTO collection.extra_ports (name, lat, lon, radius_km) VALUES ($1, $2, $3, $4) RETURNING id`,
			name, lat, lon, radiusKm).Scan(&extraPortID)
	}
	if err != nil {
		return 0, err
	}

	earliest := map[string]time.Time{} // asset → its first stop here
	for _, s := range stops {
		if t, ok := earliest[s.asset]; geo.HaversineKm(lat, lon, s.lat, s.lon) <= radiusKm && (!ok || s.arrived.Before(t)) {
			earliest[s.asset] = s.arrived
		}
	}
	var errs []error
	for asset, t := range earliest {
		// Just before the stop: starts at the call before it, which the stop may now merge with.
		if _, err := RebuildAsset(ctx, db, asset, t.Add(-time.Microsecond)); err != nil {
			errs = append(errs, err)
		}
	}
	return extraPortID, errors.Join(errs...)
}

// portAround is the confirmed port the place is inside of; id 0 = none.
func portAround(ctx context.Context, q querier, lat, lon float64) (id int64, plat, plon, radiusKm float64, err error) {
	rows, err := q.Query(ctx, `SELECT id, lat, lon, radius_km FROM collection.extra_ports ORDER BY id`)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var i int64
	var a, o, r float64
	_, err = pgx.ForEachRow(rows, []any{&i, &a, &o, &r}, func() error {
		if id == 0 && geo.HaversineKm(lat, lon, a, o) <= r {
			id, plat, plon, radiusKm = i, a, o, r
		}
		return nil
	})
	return id, plat, plon, radiusKm, err
}

type unknownStop struct {
	asset    string
	lat, lon float64
	arrived  time.Time
}

func unknownStops(ctx context.Context, q querier) ([]unknownStop, error) {
	rows, err := q.Query(ctx, `SELECT asset_id, lat, lon, arrived_ts FROM collection.port_calls WHERE kind = 'unknown'`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s unknownStop, err error) {
		return s, r.Scan(&s.asset, &s.lat, &s.lon, &s.arrived)
	})
}

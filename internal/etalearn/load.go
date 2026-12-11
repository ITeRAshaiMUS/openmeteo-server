package etalearn

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"openmeteo-server/internal/voyage"
)

// LoadTables reads the eta_speeds rows Predict can use for a route (may be "") and vessel, and the
// port_waits rows of a port (may be "").
func LoadTables(ctx context.Context, q voyage.Querier, route, assetID, portKey string) (Tables, error) {
	var t Tables
	rows, err := q.Query(ctx,
		`SELECT route, asset_id, wave_bin, head_bin, median_kn::float8, p25_kn::float8, p75_kn::float8, samples, voyages
		 FROM collection.eta_speeds
		 WHERE (route = $1 OR route = '*') AND (asset_id = $2 OR asset_id = '*')`, route, assetID)
	if err != nil {
		return t, err
	}
	if t.Speeds, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (s SpeedRow, err error) {
		return s, r.Scan(&s.Route, &s.AssetID, &s.WaveBin, &s.HeadBin, &s.MedianKn, &s.P25Kn, &s.P75Kn, &s.Samples, &s.Voyages)
	}); err != nil {
		return t, err
	}
	if portKey == "" {
		return t, nil
	}
	rows, err = q.Query(ctx,
		`SELECT port_key, asset_id, median_min::float8, p75_min::float8, samples
		 FROM collection.port_waits WHERE port_key = $1 AND (asset_id = $2 OR asset_id = '*')`, portKey, assetID)
	if err != nil {
		return t, err
	}
	t.Waits, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (w WaitRow, err error) {
		return w, r.Scan(&w.PortKey, &w.AssetID, &w.MedianMin, &w.P75Min, &w.Samples)
	})
	return t, err
}

// Underway is a vessel's voyage in progress.
type Underway struct {
	VoyageID int64
	AssetID  string
	FromKey  string // "" = left an unknown place
	FromName string
	Depart   time.Time
}

// LoadUnderway is the asset's voyage in progress; nil when it is in port.
func LoadUnderway(ctx context.Context, q voyage.Querier, assetID string) (*Underway, error) {
	u := Underway{AssetID: assetID}
	var key, name *string
	err := q.QueryRow(ctx,
		`SELECT v.id, c.port_key, c.port_name, v.depart_ts
		 FROM collection.voyages v JOIN collection.port_calls c ON c.id = v.from_call_id
		 WHERE v.asset_id = $1 AND v.status = 'underway'
		 ORDER BY v.depart_ts DESC LIMIT 1`, assetID).Scan(&u.VoyageID, &key, &name, &u.Depart)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if key != nil {
		u.FromKey = *key
	}
	if name != nil {
		u.FromName = *name
	}
	return &u, nil
}

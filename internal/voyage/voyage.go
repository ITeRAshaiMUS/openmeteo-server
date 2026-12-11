// Package voyage turns the vessel tracks in collection.positions into port calls, voyages from port
// to port, and voyage points labelled with the time left to arrival (the ETA training set).
// Everything it writes is derived and can be rebuilt.
package voyage

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"openmeteo-server/internal/geo"
)

// Kinds of port call.
const (
	KindPort      = "port"
	KindAnchorage = "anchorage"
	KindUnknown   = "unknown" // a long stop outside every known zone
)

// Voyage statuses.
const (
	StatusUnderway  = "underway"
	StatusArrived   = "arrived"
	StatusAbandoned = "abandoned"
)

// Point is one good (qc_flags = 0) row of collection.positions.
type Point struct {
	Time     time.Time
	Lat, Lon float64
	SOG      *float64 // kn
	Heading  *float64
	RPM      *float64
}

// Zone is a port or anchorage outline.
type Zone struct {
	Key      string // ports.key or "extra:<id>"
	Name     string
	Kind     string // KindPort or KindAnchorage
	Lat, Lon float64
	AreaKm2  float64
	Ring     []geo.XY // geo.FenceRing
	Box      geo.Box  // geo.BBox(Ring)
}

// Call is one stay at a port, anchorage or unknown place (collection.port_calls).
type Call struct {
	ID       int64
	Kind     string
	PortKey  string // "" = unknown
	PortName string
	Lat, Lon float64
	Entered  time.Time
	Arrived  time.Time
	Anchored *time.Time
	Berthed  *time.Time
	Departed *time.Time // nil = still there
}

// Voyage is one leg (collection.voyages).
type Voyage struct {
	ID      int64
	AssetID string
	From    Call
	To      *Call // nil until arrived
	Depart  time.Time
	Arrive  *time.Time
}

// querier is a *pgxpool.Pool or a pgx.Tx.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// loadPoints reads the good points of an asset with from <= ts <= to, in time order; a zero time
// means no limit on that side.
func loadPoints(ctx context.Context, q querier, assetID string, from, to time.Time) ([]Point, error) {
	// Plain bounds, not "$2 IS NULL OR": that would read the vessel's whole history every time once
	// Postgres switches to a generic plan.
	if to.IsZero() {
		to = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	rows, err := q.Query(ctx,
		`SELECT ts, lat, lon, sog::float8, heading::float8, rpm::float8 FROM collection.positions
		 WHERE asset_id = $1 AND qc_flags = 0
		   AND ts >= $2 AND ts <= $3
		 ORDER BY ts`, assetID, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p Point, err error) {
		return p, r.Scan(&p.Time, &p.Lat, &p.Lon, &p.SOG, &p.Heading, &p.RPM)
	})
}

// lockAsset serialises the writers of one asset's voyages until the transaction ends (the
// scheduler, the backfill command, and old and new server versions during a deploy).
func lockAsset(ctx context.Context, tx pgx.Tx, assetID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('voyage:' || $1, 0))`, assetID)
	return err
}

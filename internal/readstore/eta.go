package readstore

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// EtaFix is the latest position, current speed and 6 h average moving speed of an asset. Time
// travels as RFC 3339 with nanoseconds, so it round-trips exactly.
type EtaFix struct {
	Time  time.Time `json:"time"`
	Lat   float64   `json:"lat"`
	Lon   float64   `json:"lon"`
	Speed *float64  `json:"speed"`
	Avg   *float64  `json:"avg"`
	// Name is the asset's display name, or its id when it has none.
	Name string `json:"name"`
}

// EtaPort is an imported port or anchorage offered as an ETA destination.
type EtaPort struct {
	Name     string  `json:"name"`
	Category string  `json:"category"`
	Lat      float64 `json:"lat"`
	Lon      float64 `json:"lon"`
	Locode   *string `json:"locode"`
}

// EtaReader: the reads GET /eta, /eta/ports and /eta/accuracy need.
type EtaReader interface {
	// EtaFix is the asset's latest GPS fix, nil when it has none; the 6 h average counts the
	// readings at or above minMovingKn.
	EtaFix(ctx context.Context, assetID string, minMovingKn float64) (*EtaFix, error)
	// EtaPorts is up to 8 ports whose name or locode name is ILIKE contains or whose locode is
	// ILIKE prefix (LIKE patterns, already escaped), best matches first; never nil.
	EtaPorts(ctx context.Context, contains, prefix string) ([]EtaPort, error)
	// EtaLearned is what the learned ETA needs for the asset heading to toLat/toLon (eta_learned.go);
	// never nil from the database.
	EtaLearned(ctx context.Context, assetID string, toLat, toLon float64) (*EtaLearned, error)
	// EtaAccuracy is the error of the scored predictions per model, by model name; never nil.
	EtaAccuracy(ctx context.Context, route, assetID string, since time.Time) ([]EtaAccuracy, error)
}

func (s *Store) EtaFix(ctx context.Context, assetID string, minMovingKn float64) (*EtaFix, error) {
	var f EtaFix
	err := s.DB.QueryRow(ctx,
		`SELECT g.time, (g.data->>'latitude')::float8 AS lat, (g.data->>'longitude')::float8 AS lon,
		        (g.data->>'speed')::float8 AS speed,
		        (SELECT avg((r.data->>'speed')::float8) FROM ramus_readings r
		         WHERE r.asset_id = $1 AND r.section = 'gps' AND r.time > g.time - interval '6 hours'
		           AND (r.data->>'speed')::float8 >= $2) AS avg,
		        COALESCE(a.name, $1) AS name
		 FROM ramus_readings g LEFT JOIN ramus_assets_v a ON a.asset_id = g.asset_id
		 WHERE g.asset_id = $1 AND g.section = 'gps' AND g.data ? 'latitude' AND g.data ? 'longitude'
		 ORDER BY g.time DESC LIMIT 1`,
		assetID, minMovingKn,
	).Scan(&f.Time, &f.Lat, &f.Lon, &f.Speed, &f.Avg, &f.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *Store) EtaPorts(ctx context.Context, contains, prefix string) ([]EtaPort, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT name, category, lat, lon, locode FROM ports
		 WHERE name ILIKE $1 OR locode_name ILIKE $1 OR locode ILIKE $2
		 ORDER BY (name ILIKE $2) DESC, category = 'port' DESC, (gfw->>'cell_count')::int DESC, name
		 LIMIT 8`,
		contains, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EtaPort{}
	for rows.Next() {
		var p EtaPort
		if err := rows.Scan(&p.Name, &p.Category, &p.Lat, &p.Lon, &p.Locode); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

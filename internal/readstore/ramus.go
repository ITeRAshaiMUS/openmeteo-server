package readstore

import (
	"context"
	"time"

	"golang.org/x/sync/errgroup"
)

// RamusReader: the RAMUS telemetry reads behind /ramus/status and /ramus/assets*.
type RamusReader interface {
	// RamusStatus is the last 20 ingest runs and the sync state of every asset.
	RamusStatus(ctx context.Context) (*RamusStatus, error)
	// RamusPositions is every asset with its last two GPS fixes ("fixes", newest first) and its
	// latest asset weather at or before at. Firing ship alerts are not included (backend-owned).
	RamusPositions(ctx context.Context, at time.Time) ([]Row, error)
	// RamusAsset is one asset with its devices, latest reading per section and section stats;
	// nil when the asset does not exist.
	RamusAsset(ctx context.Context, id string) (*RamusAsset, error)
	// RamusReadings is stored telemetry in [from, to], oldest first; sections empty means all.
	RamusReadings(ctx context.Context, id string, sections []string, from, to time.Time, limit int) ([]Row, error)
	// RamusTrack is the GPS points in [from, to], oldest first (at most 50000).
	RamusTrack(ctx context.Context, id string, from, to time.Time) ([]Row, error)
}

// RamusStatus is the DB part of GET /ramus/status.
type RamusStatus struct {
	Runs   []Row `json:"runs"`
	Assets []Row `json:"assets"`
}

// RamusAsset is GET /ramus/assets/{id} before it is flattened into one object.
type RamusAsset struct {
	Asset    Row   `json:"asset"`
	Devices  []Row `json:"devices"`
	Latest   []Row `json:"latest"`
	Sections []Row `json:"sections"`
}

func (s *Store) RamusStatus(ctx context.Context) (*RamusStatus, error) {
	var out RamusStatus
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		out.Runs, err = QueryMaps(gctx, s.DB, `SELECT * FROM ramus_runs ORDER BY id DESC LIMIT 20`)
		return
	})
	g.Go(func() (err error) {
		out.Assets, err = QueryMaps(gctx, s.DB,
			`SELECT a.asset_id, a.name, a.active, s.last_time, s.last_run_at, s.last_status, s.last_error, s.cooldown_until
			 FROM ramus_assets_v a LEFT JOIN ramus_sync_state s USING (asset_id)
			 ORDER BY a.name NULLS LAST, a.asset_id`)
		return
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *Store) RamusPositions(ctx context.Context, at time.Time) ([]Row, error) {
	return QueryMaps(ctx, s.DB,
		`SELECT a.asset_id, a.name, a.status, a.active, a.asset_type, a.asset_category, a.company_name, a.device_count,
		        g.fixes, to_jsonb(w) - 'asset_id' AS weather
		 FROM ramus_assets_v a
		 LEFT JOIN LATERAL (
		   SELECT json_agg(json_build_object('time', time, 'data', data) ORDER BY time DESC) AS fixes
		   FROM (
		     SELECT time, data FROM ramus_readings r
		     WHERE r.asset_id = a.asset_id AND r.section = 'gps' AND r.data ? 'latitude' AND r.time <= $1
		     ORDER BY time DESC LIMIT 2
		   ) last2
		 ) g ON true
		 LEFT JOIN LATERAL (
		   SELECT * FROM asset_weather aw WHERE aw.asset_id = a.asset_id AND aw.time <= $1
		   ORDER BY aw.time DESC LIMIT 1
		 ) w ON true
		 ORDER BY a.name NULLS LAST, a.asset_id`,
		at)
}

func (s *Store) RamusAsset(ctx context.Context, id string) (*RamusAsset, error) {
	asset, err := QueryMap(ctx, s.DB, `SELECT * FROM ramus_assets_v WHERE asset_id = $1`, id)
	if err != nil || asset == nil {
		return nil, err
	}
	out := RamusAsset{Asset: asset}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		out.Devices, err = QueryMaps(gctx, s.DB, `SELECT * FROM ramus_devices WHERE asset_id = $1 ORDER BY device_type_name, name`, id)
		return
	})
	g.Go(func() (err error) {
		out.Latest, err = QueryMaps(gctx, s.DB,
			`SELECT DISTINCT ON (section) section, time, data FROM ramus_readings WHERE asset_id = $1 ORDER BY section, time DESC`, id)
		return
	})
	g.Go(func() (err error) {
		out.Sections, err = QueryMaps(gctx, s.DB,
			`SELECT section, count(*)::int AS rows, min(time) AS first, max(time) AS last
			 FROM ramus_readings WHERE asset_id = $1 GROUP BY section ORDER BY section`, id)
		return
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *Store) RamusReadings(ctx context.Context, id string, sections []string, from, to time.Time, limit int) ([]Row, error) {
	if sections == nil {
		sections = []string{} // cardinality(NULL) is NULL, not 0
	}
	return QueryMaps(ctx, s.DB,
		`SELECT section, time, data FROM ramus_readings
		 WHERE asset_id = $1 AND time BETWEEN $2 AND $3 AND (cardinality($4::text[]) = 0 OR section = ANY($4::text[]))
		 ORDER BY time, section LIMIT $5`,
		id, from, to, sections, limit)
}

func (s *Store) RamusTrack(ctx context.Context, id string, from, to time.Time) ([]Row, error) {
	return QueryMaps(ctx, s.DB,
		`SELECT time, (data->>'latitude')::float8 AS latitude, (data->>'longitude')::float8 AS longitude,
		        (data->>'speed')::float8 AS speed
		 FROM ramus_readings
		 WHERE asset_id = $1 AND section = 'gps' AND time BETWEEN $2 AND $3
		   AND data ? 'latitude' AND data ? 'longitude'
		 ORDER BY time LIMIT 50000`,
		id, from, to)
}

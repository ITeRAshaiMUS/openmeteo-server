package handlers

import (
	"context"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"
)

// collectionSchema is the cleaned, long-term data (Phase 2). Only the collector writes it.
const collectionSchema = `
CREATE SCHEMA IF NOT EXISTS collection;

-- One row per vessel and GPS minute, built from ramus_readings (internal/positions) and rebuildable
-- from it at any time.
CREATE TABLE IF NOT EXISTS collection.positions (
  asset_id     TEXT NOT NULL,             -- ramus_assets.asset_id
  ts           TIMESTAMPTZ NOT NULL,      -- device time
  received_ts  TIMESTAMPTZ NOT NULL,      -- when RAMUS received it
  lat          DOUBLE PRECISION NOT NULL,
  lon          DOUBLE PRECISION NOT NULL,
  sog          REAL,                      -- kn
  cog          REAL,                      -- RAMUS does not send it
  heading      REAL,
  rpm          REAL,                      -- fastest main engine
  fuel_rate    REAL,                      -- sum of the flowmeters' volumeFlowrate, as RAMUS sends it
  qc_flags     SMALLINT NOT NULL DEFAULT 0, -- positions.Flag* bits; 0 = good
  PRIMARY KEY (asset_id, ts)
);

-- GPS readings that cannot be a position, with the reason. Dropped after 14 days.
CREATE TABLE IF NOT EXISTS collection.dead_letters (
  asset_id  TEXT NOT NULL,
  ts        TIMESTAMPTZ NOT NULL,
  reason    TEXT NOT NULL,
  data      JSONB,
  PRIMARY KEY (asset_id, ts)
);

-- Weather per map grid cell and hour, kept forever (field_points only holds the latest fetch).
-- A later fetch replaces an hour until it is 6 hours old (internal/field/snapshot.go).
CREATE TABLE IF NOT EXISTS collection.weather_snapshots (
  lat         DOUBLE PRECISION NOT NULL,
  lon         DOUBLE PRECISION NOT NULL,
  valid_ts    TIMESTAMPTZ NOT NULL,
  fetched_ts  TIMESTAMPTZ NOT NULL,
  wind_speed  REAL,       -- km/h
  wind_dir    SMALLINT,   -- degrees it comes from
  wind_gust   REAL,       -- km/h
  wave_height REAL,       -- m
  wave_dir    SMALLINT,   -- degrees they come from
  sea_level   REAL,       -- m
  PRIMARY KEY (lat, lon, valid_ts)
);

-- Other vessels, from AIS (internal/ais; off unless AIS_PROVIDER is set).
CREATE TABLE IF NOT EXISTS collection.ais_positions (
  mmsi        INTEGER NOT NULL,
  ts          TIMESTAMPTZ NOT NULL,   -- the minute
  lat         DOUBLE PRECISION NOT NULL,
  lon         DOUBLE PRECISION NOT NULL,
  sog         REAL,                   -- kn
  cog         REAL,
  heading     REAL,
  nav_status  SMALLINT,
  source      TEXT NOT NULL,          -- the provider
  PRIMARY KEY (mmsi, ts)
);
-- destination and reported_eta are typed in by the crew: hints only.
CREATE TABLE IF NOT EXISTS collection.ais_vessels (
  mmsi          INTEGER PRIMARY KEY,
  imo           INTEGER,
  name          TEXT,
  call_sign     TEXT,
  ship_type     SMALLINT,
  length        REAL,                 -- m
  beam          REAL,                 -- m
  draught       REAL,                 -- m
  destination   TEXT,
  reported_eta  TEXT,                 -- "MM-DD HH:MM" UTC (AIS carries no year)
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Phase 3: port calls, voyages and the ETA training set (internal/voyage). All of it is derived from
-- collection.positions and can be rebuilt. Ports are copied (key and name), not referenced: a port
-- import may delete a port, and that must not delete history.
CREATE TABLE IF NOT EXISTS collection.port_calls (
  id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  asset_id     TEXT NOT NULL,
  kind         TEXT NOT NULL CHECK (kind IN ('port', 'anchorage', 'unknown')),
  port_key     TEXT,                      -- ports.key or 'extra:<id>'; null = unknown
  port_name    TEXT,
  lat          DOUBLE PRECISION NOT NULL, -- where the vessel lay
  lon          DOUBLE PRECISION NOT NULL,
  entered_ts   TIMESTAMPTZ NOT NULL,      -- first point in the zone
  arrived_ts   TIMESTAMPTZ NOT NULL,      -- start of the first stop
  anchored_ts  TIMESTAMPTZ,               -- start of the stop at an anchorage
  berthed_ts   TIMESTAMPTZ,               -- start of the stop in a port
  departed_ts  TIMESTAMPTZ,               -- null = still there
  UNIQUE (asset_id, arrived_ts)
);
-- One row per leg. from_call_id/to_call_id are port_calls ids.
CREATE TABLE IF NOT EXISTS collection.voyages (
  id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  asset_id        TEXT NOT NULL,
  from_call_id    BIGINT NOT NULL UNIQUE,
  to_call_id      BIGINT,
  depart_ts       TIMESTAMPTZ NOT NULL,
  arrive_ts       TIMESTAMPTZ,
  distance_nm     REAL,                   -- sailed
  status          TEXT NOT NULL CHECK (status IN ('underway', 'arrived', 'abandoned')),
  max_gap_min     REAL NOT NULL DEFAULT 0, -- longest silence
  usable          BOOLEAN NOT NULL DEFAULT false, -- good enough to learn from (arrived only)
  unusable_reason TEXT                    -- unknown_port | same_port | gap; null when usable or not arrived
);
CREATE INDEX IF NOT EXISTS voyages_asset_idx ON collection.voyages (asset_id, depart_ts DESC);
-- Written once the voyage has arrived.
CREATE TABLE IF NOT EXISTS collection.voyage_points (
  voyage_id       BIGINT NOT NULL REFERENCES collection.voyages (id) ON DELETE CASCADE,
  ts              TIMESTAMPTZ NOT NULL,
  dist_to_go_nm   REAL,                   -- along the reference route; null = no route or off it
  time_to_go_min  REAL NOT NULL,          -- the ETA target: arrive_ts - ts
  features        JSONB NOT NULL,
  PRIMARY KEY (voyage_id, ts)
);
-- Reference route per port pair.
CREATE TABLE IF NOT EXISTS collection.routes (
  from_key    TEXT NOT NULL,
  to_key      TEXT NOT NULL,
  points      JSONB NOT NULL,             -- [[lon, lat], ...]
  length_nm   REAL NOT NULL,
  source      TEXT NOT NULL CHECK (source IN ('router', 'track')),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (from_key, to_key)
);
-- Places confirmed as a port that the port import does not have.
CREATE TABLE IF NOT EXISTS collection.extra_ports (
  id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name        TEXT NOT NULL,
  lat         DOUBLE PRECISION NOT NULL,
  lon         DOUBLE PRECISION NOT NULL,
  radius_km   DOUBLE PRECISION NOT NULL,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- What the alert service announces. gap: ts is the last point before the silence.
CREATE TABLE IF NOT EXISTS collection.voyage_events (
  id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  kind        TEXT NOT NULL CHECK (kind IN ('departed', 'arrived', 'gap')),
  asset_id    TEXT NOT NULL,
  voyage_id   BIGINT NOT NULL REFERENCES collection.voyages (id) ON DELETE CASCADE,
  ts          TIMESTAMPTZ NOT NULL,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (kind, voyage_id, ts)
);
CREATE INDEX IF NOT EXISTS voyage_events_ts_idx ON collection.voyage_events (ts);

-- Phase 4: the learned ETA (internal/etalearn). eta_speeds and port_waits are rebuilt every night
-- from voyage_points and port_calls. asset_id '*' = every vessel; route '*' = every route.
CREATE TABLE IF NOT EXISTS collection.eta_speeds (
  route       TEXT NOT NULL,              -- "<from key>><to key>" or '*'
  asset_id    TEXT NOT NULL,              -- or '*'
  wave_bin    SMALLINT NOT NULL,          -- etalearn.WaveBin; -1 = any
  head_bin    SMALLINT NOT NULL,          -- etalearn.HeadBin; -1 = any
  median_kn   REAL NOT NULL,              -- speed made good along the reference route
  p25_kn      REAL NOT NULL,
  p75_kn      REAL NOT NULL,
  samples     INT NOT NULL,               -- 30-minute windows
  voyages     INT NOT NULL,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (route, asset_id, wave_bin, head_bin)
);
-- Time from entering a port's zone (or first stop) to berthing.
CREATE TABLE IF NOT EXISTS collection.port_waits (
  port_key    TEXT NOT NULL,
  asset_id    TEXT NOT NULL,              -- or '*'
  median_min  REAL NOT NULL,
  p75_min     REAL NOT NULL,
  samples     INT NOT NULL,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (port_key, asset_id)
);
-- Where a vessel is going. The only table the Mentari backend writes.
CREATE TABLE IF NOT EXISTS collection.voyage_plans (
  id                BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  asset_id          TEXT NOT NULL,
  to_port_key       TEXT,                 -- ports.key or 'extra:<id>'; null = a bare position
  to_name           TEXT,
  to_lat            DOUBLE PRECISION NOT NULL,
  to_lon            DOUBLE PRECISION NOT NULL,
  planned_depart_ts TIMESTAMPTZ,
  draft_m           REAL,
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  closed_at         TIMESTAMPTZ           -- set when the vessel arrives there, or the plan is cancelled
);
CREATE UNIQUE INDEX IF NOT EXISTS voyage_plans_open_idx ON collection.voyage_plans (asset_id) WHERE closed_at IS NULL;
-- Every ETA the collector made for an underway voyage, scored once it arrives.
CREATE TABLE IF NOT EXISTS collection.eta_predictions (
  id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  asset_id       TEXT NOT NULL,
  voyage_id      BIGINT NOT NULL REFERENCES collection.voyages (id) ON DELETE CASCADE,
  plan_id        BIGINT,
  run_ts         TIMESTAMPTZ NOT NULL,    -- the position time it was made from
  model          TEXT NOT NULL,           -- baseline | learned-v1 | ais
  dist_to_go_nm  REAL,
  speed_kn       REAL,
  wait_min       REAL,
  eta_ts         TIMESTAMPTZ NOT NULL,    -- arrival at the destination zone
  actual_ts      TIMESTAMPTZ,             -- voyages.arrive_ts, once arrived there
  error_min      REAL,                    -- eta_ts - actual_ts
  details        JSONB,
  UNIQUE (voyage_id, model, run_ts)
);
CREATE INDEX IF NOT EXISTS eta_predictions_open_idx ON collection.eta_predictions (voyage_id) WHERE actual_ts IS NULL;
-- A RAMUS vessel's AIS identity.
CREATE TABLE IF NOT EXISTS collection.vessel_links (
  asset_id  TEXT PRIMARY KEY,
  mmsi      BIGINT UNIQUE,
  imo       BIGINT
);
`

// hypertables are the collection tables that become TimescaleDB hypertables, compressed after 10
// days (the nightly jobs still rewrite the last 8).
var hypertables = []struct{ table, timeCol, segmentBy string }{
	{"collection.positions", "ts", "asset_id"},
	{"collection.weather_snapshots", "valid_ts", "lat, lon"},
	{"collection.ais_positions", "ts", "mmsi"},
}

// migrateCollection creates the collection schema. With the TimescaleDB extension installed in this
// database the big tables also become hypertables; without it they stay plain tables and
// everything works the same.
func migrateCollection(ctx context.Context, conn *pgx.Conn) error {
	if _, err := conn.Exec(ctx, collectionSchema); err != nil {
		return err
	}
	var timescale bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&timescale); err != nil {
		return err
	}
	if !timescale {
		return nil
	}
	for _, h := range hypertables {
		if err := makeHypertable(ctx, conn, h.table, h.timeCol, h.segmentBy); err != nil {
			log.Printf("migrate: %s stays a plain table: %v", h.table, err)
		}
	}
	return nil
}

func makeHypertable(ctx context.Context, conn *pgx.Conn, table, timeCol, segmentBy string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	var done bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM timescaledb_information.hypertables WHERE hypertable_schema || '.' || hypertable_name = $1)`,
		table).Scan(&done); err != nil || done {
		return err
	}
	for _, sql := range []string{
		fmt.Sprintf(`SELECT create_hypertable('%s', '%s', chunk_time_interval => interval '7 days', migrate_data => true)`, table, timeCol),
		fmt.Sprintf(`ALTER TABLE %s SET (timescaledb.compress, timescaledb.compress_segmentby = '%s', timescaledb.compress_orderby = '%s DESC')`, table, segmentBy, timeCol),
		fmt.Sprintf(`SELECT add_compression_policy('%s', interval '10 days')`, table),
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

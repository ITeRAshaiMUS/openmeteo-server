package handlers

import (
	"context"
	"log"

	"openmeteo-server/internal/config"

	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `
CREATE TABLE IF NOT EXISTS locations (
  id          SERIAL PRIMARY KEY,
  name        TEXT NOT NULL,
  country     TEXT,
  admin1      TEXT,
  latitude    DOUBLE PRECISION NOT NULL,
  longitude   DOUBLE PRECISION NOT NULL,
  timezone    TEXT,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (latitude, longitude)
);

-- One row per location per hour. Forecast hours are overwritten on each
-- collection, so past hours end up holding the latest (most accurate) values.
CREATE TABLE IF NOT EXISTS weather_readings (
  location_id           INTEGER NOT NULL REFERENCES locations(id) ON DELETE CASCADE,
  time                  TIMESTAMPTZ NOT NULL,
  temperature_2m        DOUBLE PRECISION,
  apparent_temperature  DOUBLE PRECISION,
  relative_humidity_2m  DOUBLE PRECISION,
  precipitation         DOUBLE PRECISION,
  wind_speed_10m        DOUBLE PRECISION,
  weather_code          INTEGER,
  fetched_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (location_id, time)
);

CREATE TABLE IF NOT EXISTS collection_runs (
  id             SERIAL PRIMARY KEY,
  location_id    INTEGER REFERENCES locations(id) ON DELETE CASCADE,
  started_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  finished_at    TIMESTAMPTZ,
  rows_upserted  INTEGER,
  status         TEXT NOT NULL,
  error          TEXT
);

ALTER TABLE weather_readings ADD COLUMN IF NOT EXISTS wind_direction_10m DOUBLE PRECISION;

-- Wind / wave time series for map grid points (animated layers).
-- One row per grid point, holding ~14 days of hourly values as arrays.
CREATE TABLE IF NOT EXISTS field_points (
  type        TEXT NOT NULL,
  lat         DOUBLE PRECISION NOT NULL,
  lon         DOUBLE PRECISION NOT NULL,
  start_time  DOUBLE PRECISION NOT NULL,   -- unix seconds of the first hour
  mag         REAL[] NOT NULL,             -- wind km/h or wave height m
  dir         SMALLINT[] NOT NULL,         -- degrees the flow comes from
  has_data    BOOLEAN NOT NULL,            -- false = outside source coverage
  fetched_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  used_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (type, lat, lon)
);

-- Tide predictions. A requested point maps to the nearest sea cell (looked up once);
-- each sea cell stores its 15-minute sea level series (1 day back, 7 days ahead).
CREATE TABLE IF NOT EXISTS tide_sea_points (
  key        TEXT PRIMARY KEY,            -- requested lat,lon rounded to 0.01
  sea_lat    DOUBLE PRECISION,            -- NULL = no sea within the search radius
  sea_lon    DOUBLE PRECISION,
  found_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS tide_series (
  sea_lat       DOUBLE PRECISION NOT NULL,
  sea_lon       DOUBLE PRECISION NOT NULL,
  start_time    DOUBLE PRECISION NOT NULL,  -- unix seconds of the first value
  step_seconds  INTEGER NOT NULL,           -- 900 = 15 minutes
  heights       REAL[] NOT NULL,            -- metres above mean sea level
  fetched_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  used_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (sea_lat, sea_lon)
);

-- Saved ruler / distance measurements drawn on the map.
CREATE TABLE IF NOT EXISTS measurements (
  id           SERIAL PRIMARY KEY,
  name         TEXT NOT NULL,
  points       JSONB NOT NULL,              -- [[lat, lon], ...] in drawing order
  color        TEXT NOT NULL DEFAULT '#facc15',
  visible      BOOLEAN NOT NULL DEFAULT true,
  distance_km  DOUBLE PRECISION NOT NULL,   -- great-circle length, computed on save
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Line type for measurements: solid | dashed | dotted | dashdot.
ALTER TABLE measurements ADD COLUMN IF NOT EXISTS line_style TEXT NOT NULL DEFAULT 'solid';

-- CAP weather alerts (BMKG, WMO register country feeds, GDACS cyclones).
CREATE TABLE IF NOT EXISTS cap_feeds (
  id               TEXT PRIMARY KEY,
  name             TEXT NOT NULL,
  url              TEXT NOT NULL,
  country          TEXT,
  source           TEXT NOT NULL,             -- fixed | wmo-register
  etag             TEXT,                      -- for conditional GET
  last_modified    TEXT,
  last_polled_at   TIMESTAMPTZ,
  last_ok_at       TIMESTAMPTZ,
  last_error       TEXT,
  last_item_count  INTEGER,
  last_new_alerts  INTEGER
);

CREATE TABLE IF NOT EXISTS cap_alerts (
  id            SERIAL PRIMARY KEY,
  feed_id       TEXT NOT NULL,
  sender        TEXT NOT NULL,
  identifier    TEXT NOT NULL,
  sent          TIMESTAMPTZ NOT NULL,
  status        TEXT NOT NULL,                -- Actual | Exercise | System | Test | Draft
  msg_type      TEXT NOT NULL,                -- Alert | Update | Cancel | Ack | Error
  scope         TEXT,
  source_url    TEXT,
  language      TEXT,
  categories    TEXT[] NOT NULL DEFAULT '{}',
  event         TEXT,
  urgency       TEXT,
  severity      TEXT,
  certainty     TEXT,
  headline      TEXT,
  description   TEXT,
  instruction   TEXT,
  web           TEXT,
  sender_name   TEXT,
  onset         TIMESTAMPTZ,
  effective     TIMESTAMPTZ,
  expires       TIMESTAMPTZ,
  area_desc     TEXT,
  geometry      JSONB,                        -- GeoJSON MultiPolygon (polygons + circles)
  bbox_west     DOUBLE PRECISION,
  bbox_south    DOUBLE PRECISION,
  bbox_east     DOUBLE PRECISION,
  bbox_north    DOUBLE PRECISION,
  geocodes      JSONB NOT NULL DEFAULT '[]',
  parameters    JSONB NOT NULL DEFAULT '{}',
  references_   JSONB NOT NULL DEFAULT '[]',
  superseded_by INTEGER REFERENCES cap_alerts(id) ON DELETE SET NULL,
  cancelled     BOOLEAN NOT NULL DEFAULT false,
  raw_xml       TEXT,
  ingested_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (sender, identifier)
);
CREATE INDEX IF NOT EXISTS cap_alerts_active_idx ON cap_alerts (expires) WHERE superseded_by IS NULL AND NOT cancelled;
CREATE INDEX IF NOT EXISTS cap_alerts_bbox_idx ON cap_alerts (bbox_west, bbox_east, bbox_south, bbox_north);

-- Small key/value settings (e.g. 'cap_countries': the ISO-3 countries to monitor, chosen in the app).
CREATE TABLE IF NOT EXISTS app_settings (
  key         TEXT PRIMARY KEY,
  value       JSONB NOT NULL,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- CAP document URLs already downloaded, so each is fetched once.
CREATE TABLE IF NOT EXISTS cap_seen_urls (
  url         TEXT PRIMARY KEY,
  feed_id     TEXT NOT NULL,
  fetched_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  ok          BOOLEAN NOT NULL
);

-- Geofences drawn on the map: a polygon (points = vertices) or a circle (points = [centre], radius_km).
-- Monitored for CAP alerts overlapping them and tracked cities inside them.
CREATE TABLE IF NOT EXISTS geofences (
  id          SERIAL PRIMARY KEY,
  name        TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('polygon', 'circle')),
  points      JSONB NOT NULL,
  radius_km   DOUBLE PRECISION,
  color       TEXT NOT NULL DEFAULT '#38bdf8',
  visible     BOOLEAN NOT NULL DEFAULT true,
  notify      BOOLEAN NOT NULL DEFAULT true,
  area_km2    DOUBLE PRECISION NOT NULL DEFAULT 0,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Alerts sent by the ships themselves (SHIP_ALERTS_URL), kept 90 days after they resolve.
CREATE TABLE IF NOT EXISTS ship_alerts (
  id              BIGINT PRIMARY KEY,      -- the sender's id
  alert_key       TEXT NOT NULL,           -- ONAC_OFF, OVERSPEED, BATTERY_LOW_VOLTAGE, ...
  client_id       TEXT NOT NULL,           -- ship id at the sender (e.g. citra55)
  asset_id        TEXT,                    -- matched RAMUS asset, if any
  level           TEXT NOT NULL,           -- CRITICAL | WARNING | INFO
  message         TEXT NOT NULL,
  source          TEXT,
  status          TEXT NOT NULL,           -- firing | resolved
  first_fired_at  TIMESTAMPTZ NOT NULL,
  last_fired_at   TIMESTAMPTZ NOT NULL,
  resolved_at     TIMESTAMPTZ,
  received_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS ship_alerts_status_idx ON ship_alerts (status, last_fired_at DESC);
CREATE INDEX IF NOT EXISTS ship_alerts_asset_idx ON ship_alerts (asset_id, last_fired_at DESC);

-- Zones can watch assets entering/leaving them (all assets, or only watch_asset_ids).
ALTER TABLE geofences ADD COLUMN IF NOT EXISTS watch_assets BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE geofences ADD COLUMN IF NOT EXISTS watch_asset_ids TEXT[];

-- Where each watched asset was relative to each zone at the last check (server/src/ramus/fenceWatch.ts).
CREATE TABLE IF NOT EXISTS asset_fence_state (
  asset_id   TEXT NOT NULL,
  fence_id   INTEGER NOT NULL REFERENCES geofences(id) ON DELETE CASCADE,
  inside     BOOLEAN NOT NULL,
  since      TIMESTAMPTZ NOT NULL,   -- when it entered/left (or was first seen)
  last_time  TIMESTAMPTZ NOT NULL,   -- last GPS fix checked
  PRIMARY KEY (asset_id, fence_id)
);

-- Alert system: notification history (the bell), user weather rules, and what has been announced.
CREATE TABLE IF NOT EXISTS notifications (
  id           SERIAL PRIMARY KEY,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  kind         TEXT NOT NULL,          -- cap-fence | cap-city | rule | geofence
  title        TEXT NOT NULL,
  body         TEXT,
  severity     TEXT,                   -- CAP severity, or null
  color        TEXT,
  lat          DOUBLE PRECISION,
  lon          DOUBLE PRECISION,
  fence_id     INTEGER,
  location_id  INTEGER,
  read_at      TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS notifications_created_idx ON notifications (created_at DESC);

CREATE TABLE IF NOT EXISTS alert_rules (
  id           SERIAL PRIMARY KEY,
  name         TEXT NOT NULL,
  metric       TEXT NOT NULL,          -- temperature_2m | apparent_temperature | wind_speed_10m | precipitation | relative_humidity_2m | thunderstorm
  op           TEXT NOT NULL DEFAULT '>=' CHECK (op IN ('>=', '<=')),
  threshold    DOUBLE PRECISION NOT NULL DEFAULT 0,
  location_id  INTEGER REFERENCES locations(id) ON DELETE CASCADE,  -- null = every tracked city
  hours_ahead  INTEGER NOT NULL DEFAULT 24,
  enabled      BOOLEAN NOT NULL DEFAULT true,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Rules apply to tracked cities (city forecasts) or to geofence zones (map grid: wind, waves, sea level).
ALTER TABLE alert_rules ADD COLUMN IF NOT EXISTS scope TEXT NOT NULL DEFAULT 'cities';
ALTER TABLE alert_rules ADD COLUMN IF NOT EXISTS fence_id INTEGER REFERENCES geofences(id) ON DELETE CASCADE;  -- null = every zone
-- Ship rules (scope 'assets'): one asset, or null = every asset.
ALTER TABLE alert_rules ADD COLUMN IF NOT EXISTS asset_id TEXT;

-- Things already announced (e.g. 'fence:3:alert:120', 'rule:2:loc:5'), so each is announced once.
CREATE TABLE IF NOT EXISTS notify_seen (
  key         TEXT PRIMARY KEY,
  seen_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS collection_runs_location_idx
  ON collection_runs (location_id, started_at DESC);

-- RAMUS vessel telemetry (server/src/ramus/).
CREATE TABLE IF NOT EXISTS ramus_assets (
  asset_id        TEXT PRIMARY KEY,         -- UUID or numeric ID, as RAMUS returns it
  name            TEXT,
  status          TEXT,
  active          BOOLEAN NOT NULL DEFAULT false,  -- listed by RAMUS with filterStatus=active
  asset_type      TEXT,
  asset_category  TEXT,
  company_id      TEXT,
  company_name    TEXT,
  metadata        JSONB,
  device_count    INTEGER,
  created_at      TIMESTAMPTZ,
  updated_at      TIMESTAMPTZ,
  synced_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS ramus_devices (
  device_id         TEXT PRIMARY KEY,
  unique_id         TEXT,
  name              TEXT,
  status            TEXT,
  asset_id          TEXT,
  asset_name        TEXT,
  device_type_id    TEXT,
  device_type_name  TEXT,
  description       TEXT,
  metadata          JSONB,
  created_at        TIMESTAMPTZ,
  updated_at        TIMESTAMPTZ,
  synced_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One row per asset, report-log section (gps, rpm, ae, flowmeter, bunker, gateway, operation_mode, ...)
-- and timestamp, holding that section's values as RAMUS sends them.
CREATE TABLE IF NOT EXISTS ramus_readings (
  asset_id    TEXT NOT NULL,
  section     TEXT NOT NULL,
  time        TIMESTAMPTZ NOT NULL,
  data        JSONB NOT NULL,
  fetched_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (asset_id, section, time)
);
CREATE INDEX IF NOT EXISTS ramus_readings_time_idx ON ramus_readings (time);

-- Per-asset sync cursor: telemetry is stored up to last_time.
CREATE TABLE IF NOT EXISTS ramus_sync_state (
  asset_id        TEXT PRIMARY KEY,
  last_time       TIMESTAMPTZ,
  last_run_at     TIMESTAMPTZ,
  last_status     TEXT,
  last_error      TEXT,
  cooldown_until  TIMESTAMPTZ
);

-- Weather at each asset's position, one row per asset and hour (position = last GPS fix in that hour),
-- interpolated from the stored map grid (field_points). Wind in knots; waves/sea level null inland.
CREATE TABLE IF NOT EXISTS asset_weather (
  asset_id                 TEXT NOT NULL,
  time                     TIMESTAMPTZ NOT NULL,
  latitude                 DOUBLE PRECISION NOT NULL,
  longitude                DOUBLE PRECISION NOT NULL,
  temperature_2m           REAL,
  apparent_temperature     REAL,
  relative_humidity_2m     REAL,
  precipitation            REAL,
  weather_code             SMALLINT,
  cloud_cover              REAL,
  pressure_msl             REAL,
  visibility               REAL,
  wind_speed_10m           REAL,
  wind_direction_10m       REAL,
  wind_gusts_10m           REAL,
  wave_height              REAL,
  wave_direction           REAL,
  sea_level_height_msl     REAL,
  fetched_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (asset_id, time)
);
-- Asset weather now comes from the stored map grid (field_points), which has sea level but not these.
ALTER TABLE asset_weather ADD COLUMN IF NOT EXISTS sea_level_height_msl REAL;
ALTER TABLE asset_weather DROP COLUMN IF EXISTS wave_period;
ALTER TABLE asset_weather DROP COLUMN IF EXISTS swell_wave_height;
ALTER TABLE asset_weather DROP COLUMN IF EXISTS sea_surface_temperature;

-- Display names that replace the names RAMUS sends (the asset list is re-synced, so the originals are
-- kept and the renames applied on read). Filled from RAMUS_RENAME_ASSETS / RAMUS_RENAME_COMPANIES at start.
-- kind = 'asset' (key = asset ID or original asset name) | 'company' (key = original company name).
CREATE TABLE IF NOT EXISTS ramus_renames (
  kind     TEXT NOT NULL,
  key      TEXT NOT NULL,
  display  TEXT NOT NULL,
  PRIMARY KEY (kind, key)
);

-- Assets with the display names applied: read names from here, not from ramus_assets.
CREATE OR REPLACE VIEW ramus_assets_v AS
SELECT a.asset_id,
       COALESCE((SELECT display FROM ramus_renames WHERE kind = 'asset' AND key = a.asset_id),
                (SELECT display FROM ramus_renames WHERE kind = 'asset' AND key = a.name),
                a.name) AS name,
       a.status, a.active, a.asset_type, a.asset_category, a.company_id,
       COALESCE((SELECT display FROM ramus_renames WHERE kind = 'company' AND key = a.company_name), a.company_name) AS company_name,
       a.metadata, a.device_count, a.created_at, a.updated_at, a.synced_at
FROM ramus_assets a;

CREATE TABLE IF NOT EXISTS ramus_runs (
  id           SERIAL PRIMARY KEY,
  started_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  finished_at  TIMESTAMPTZ,
  status       TEXT NOT NULL,           -- running | ok | partial | error | skipped
  assets       INTEGER,
  rows_upserted INTEGER,
  requests     INTEGER,
  error        TEXT
);

-- Ports and anchorages imported from Global Fishing Watch (server/src/ports), each with a geofence.
CREATE TABLE IF NOT EXISTS ports (
  id            SERIAL PRIMARY KEY,
  key           TEXT NOT NULL UNIQUE,     -- gfw:IDN:<label>:<sublabel>:<n>
  name          TEXT NOT NULL,
  category      TEXT NOT NULL CHECK (category IN ('port', 'anchorage')),
  country       TEXT NOT NULL,
  lat           DOUBLE PRECISION NOT NULL,
  lon           DOUBLE PRECISION NOT NULL,
  locode        TEXT,                     -- UN/LOCODE, e.g. IDTPP
  locode_name   TEXT,
  locode_match  TEXT,                     -- wpi (from its WPI entry) | name | nearest
  wpi_number    INTEGER,
  wpi_name      TEXT,
  wpi           JSONB,                    -- the World Port Index record, as published
  wpi_match     TEXT,                     -- name | nearest
  gfw           JSONB NOT NULL,           -- GFW names, visit counts and the anchorage cells
  source        TEXT NOT NULL,            -- gfw-full | gfw-public
  imported_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS ports_locode_idx ON ports (locode);

-- Indonesian World Port Index entries from the last successful download (reused when NGA can't be reached).
CREATE TABLE IF NOT EXISTS wpi_ports (
  number  INTEGER,
  name    TEXT NOT NULL,
  locode  TEXT,
  data    JSONB NOT NULL,
  source  TEXT NOT NULL,
  saved_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS port_imports (
  id           SERIAL PRIMARY KEY,
  at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  gfw_source   TEXT NOT NULL,
  gfw_file     TEXT,
  cells        INTEGER,
  ports        INTEGER,
  anchorages   INTEGER,
  with_locode  INTEGER,
  with_wpi     INTEGER,
  wpi_source   TEXT,
  wpi_error    TEXT
);

-- A port's zone (port_id set) stays off the Geofences page until you add it (listed); then it works like
-- a zone you drew. Zones you draw are always listed.
ALTER TABLE geofences ADD COLUMN IF NOT EXISTS port_id INTEGER UNIQUE REFERENCES ports(id) ON DELETE CASCADE;
ALTER TABLE geofences ADD COLUMN IF NOT EXISTS listed BOOLEAN NOT NULL DEFAULT true;
`

func MustDBPool(ctx context.Context) *pgxpool.Pool {
	dsn := config.Get().DatabaseURL

	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("gagal bikin pool: %v", err)
	}
	return db
}

// migrateLockKey is the pg_advisory_lock key that serialises Migrate across processes
// (backend, collector and alerts may start at the same time against one database).
const migrateLockKey int64 = 0x6d656e7461726931 // "mentari1"

// Migrate creates / updates the schema (idempotent; same DDL as server/src/db.ts migrate()).
// It holds a session-level advisory lock on one dedicated connection while the DDL runs, so
// several processes starting together don't run it concurrently.
func Migrate(ctx context.Context, db *pgxpool.Pool) error {
	conn, err := db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateLockKey); err != nil {
		return err
	}
	defer func() {
		// Unlock even if ctx was cancelled meanwhile; if this fails the lock goes with the session.
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrateLockKey); err != nil {
			log.Printf("migrate: advisory unlock: %v", err)
			conn.Conn().Close(context.Background()) // drop the session so the lock is released
		}
	}()
	if _, err = conn.Exec(ctx, schema); err != nil {
		return err
	}
	return migrateCollection(ctx, conn.Conn())
}

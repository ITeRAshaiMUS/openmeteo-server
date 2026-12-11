-- Mentari: database roles for the split services (Phase 1).
--
-- Manual. Run once as a superuser (or the database owner with CREATEROLE), connected to the
-- Mentari database, AFTER the schema exists (start any service once so Migrate has run):
--
--   psql "$OWNER_DATABASE_URL" -v ON_ERROR_STOP=1 -f docs/sql/roles.sql
--
-- Then set the passwords interactively (never commit them):
--
--   \password mentari_collection
--   \password mentari_alerts
--   \password mentari_backend
--
-- Safe to run again: roles are created only if missing, GRANT/REVOKE are idempotent.
--
-- NOT WIRED YET. Every service still connects with DATABASE_URL, usually the owner role. To use
-- these roles, give each service its own DATABASE_URL (user mentari_collection / mentari_alerts /
-- mentari_backend).
--
-- MIGRATIONS. Every mode runs handlers.Migrate at startup. Its DDL (CREATE TABLE/INDEX IF NOT
-- EXISTS, ALTER TABLE ... ADD COLUMN IF NOT EXISTS, CREATE OR REPLACE VIEW) needs the table owner,
-- so it fails under any of the three roles below, not just the backend one. Run migrations with the
-- owner role (one service or a deploy step with MIGRATE unset), then start the services under these
-- roles with MIGRATE=false, which skips Migrate.
--
-- Table ownership follows the code as of 2026-12-11 (schema in handlers/db.go, writes found by grep).
-- Foreign-key cascades (e.g. deleting a location deletes its weather_readings) run with the table
-- owner's rights, so they need no extra grants.

------------------------------------------------------------------------------------------------
-- Roles
------------------------------------------------------------------------------------------------
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mentari_collection') THEN
    CREATE ROLE mentari_collection LOGIN;   -- no password here: set it with \password
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mentari_alerts') THEN
    CREATE ROLE mentari_alerts LOGIN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mentari_backend') THEN
    CREATE ROLE mentari_backend LOGIN;
  END IF;
END
$$;

DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mentari_collection, mentari_alerts, mentari_backend',
                 current_database());
END
$$;

GRANT USAGE ON SCHEMA public TO mentari_collection, mentari_alerts, mentari_backend;

-- Start from a clean slate on the existing tables, so re-running after a change in this file
-- also removes grants that were dropped from it.
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM mentari_collection, mentari_alerts, mentari_backend;

------------------------------------------------------------------------------------------------
-- Reads: every service may read every table and the view.
-- (Collector reads locations and geofences; alerts read locations, geofences, alert_rules,
-- app_settings and their own tables; backend shows everything.)
------------------------------------------------------------------------------------------------
GRANT SELECT ON ALL TABLES IN SCHEMA public TO mentari_collection, mentari_alerts, mentari_backend;
-- ("ALL TABLES" includes views, so ramus_assets_v is covered.)

-- Except the backend and the alert service on collection data: in MODE=backend and MODE=alerts
-- they read weather, RAMUS, asset weather, ports and grid data only through the collector's Read
-- API (GET /read/..., internal/readapi; zone rules use POST /field/series). A query that slips back
-- in fails with "permission denied" instead of coupling them to these tables again. (MODE=all
-- still reads them directly: run it as the owner, not these roles.)
REVOKE SELECT ON weather_readings, collection_runs, field_points, tide_sea_points, tide_series,
  ramus_assets, ramus_assets_v, ramus_renames, ramus_devices, ramus_readings, ramus_sync_state,
  ramus_runs, asset_weather, ports, wpi_ports, port_imports
FROM mentari_backend, mentari_alerts;

------------------------------------------------------------------------------------------------
-- mentari_collection: full write on collection tables
------------------------------------------------------------------------------------------------
GRANT INSERT, UPDATE, DELETE ON
  weather_readings, collection_runs,
  field_points, tide_sea_points, tide_series,
  ramus_assets, ramus_devices, ramus_readings, ramus_sync_state, ramus_runs, ramus_renames,
  asset_weather,
  ports, wpi_ports, port_imports
TO mentari_collection;

-- The collection schema (positions, weather and AIS history; handlers/db_collection.go) is the
-- collector's alone: the other two roles get nothing in it.
GRANT USAGE ON SCHEMA collection TO mentari_collection;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA collection TO mentari_collection;
ALTER DEFAULT PRIVILEGES IN SCHEMA collection
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO mentari_collection;

-- Phase 4 (learned ETA): eta_speeds, port_waits, eta_predictions, voyage_plans and vessel_links are
-- collection tables too, so the two grants above cover them. Their ids are GENERATED ... AS IDENTITY,
-- which needs no sequence grant. voyage_plans is the one collection table the Mentari backend
-- writes, but through the collector (handlers/voyageplans.go proxies /voyage-plans in
-- MODE=backend), so the write runs under mentari_collection. GET /eta (learned block) and
-- GET /eta/accuracy read through the Read API as well: mentari_backend and mentari_alerts still get
-- nothing in this schema.

-- Port import (ports.ImportPortsIfEmpty, cmd/ports-import) upserts each port's zone into geofences,
-- a user table. Known Phase 1 leftover.
GRANT INSERT, UPDATE ON geofences TO mentari_collection;

------------------------------------------------------------------------------------------------
-- mentari_alerts: write on alert tables
------------------------------------------------------------------------------------------------
GRANT INSERT, UPDATE, DELETE ON
  cap_feeds, cap_alerts, cap_seen_urls,
  ship_alerts, asset_fence_state,
  notify_seen, notifications
TO mentari_alerts;

------------------------------------------------------------------------------------------------
-- mentari_backend: no access to collection data (see the REVOKE above), read/write on user-owned
-- tables
------------------------------------------------------------------------------------------------
GRANT INSERT, UPDATE, DELETE ON
  locations, measurements, geofences, alert_rules,
  app_settings            -- notify_settings and cap_countries are saved from the app
TO mentari_backend;

-- Not needed: POST /history (handlers/history.go) upserts weather_readings, but in MODE=backend it
-- is proxied to the collector, which writes under mentari_collection.

-- notifications: the bell's read state (UPDATE read_at), deleting one or all (DELETE), and
-- notifications the browser posts (INSERT, POST /notifications). The alert service creates the rest.
GRANT INSERT, UPDATE, DELETE ON notifications TO mentari_backend;

-- Editing or deleting a rule clears its notify_seen markers so it can fire again.
GRANT DELETE ON notify_seen TO mentari_backend;

-- Turning a zone's asset watch off/changing it forgets asset positions (geofence.ResetWatch).
GRANT DELETE ON asset_fence_state TO mentari_backend;

------------------------------------------------------------------------------------------------
-- Sequences (SERIAL ids): nextval needs USAGE.
------------------------------------------------------------------------------------------------
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO mentari_collection, mentari_alerts, mentari_backend;

------------------------------------------------------------------------------------------------
-- Tables added by later migrations: the owner role creates them, so give the services read access
-- by default. Write grants for a new table must be added to this file by hand.
-- Run this part as the role that owns the tables (the one Migrate runs as), or add
-- FOR ROLE <owner> when running as a superuser.
------------------------------------------------------------------------------------------------
ALTER DEFAULT PRIVILEGES IN SCHEMA public
  GRANT SELECT ON TABLES TO mentari_collection, mentari_alerts, mentari_backend;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
  GRANT USAGE, SELECT ON SEQUENCES TO mentari_collection, mentari_alerts, mentari_backend;

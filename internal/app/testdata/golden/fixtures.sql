-- Fixture data for the golden read-route test (golden_test.go). Fixed timestamps around
-- 2026-11-20 so every response is reproducible; ids are explicit.
TRUNCATE locations, weather_readings, collection_runs, field_points, tide_sea_points, tide_series,
  geofences, ship_alerts, asset_fence_state, notifications, alert_rules, notify_seen,
  ramus_assets, ramus_devices, ramus_readings, ramus_sync_state, asset_weather, ramus_renames,
  ramus_runs, ports, wpi_ports, port_imports, cap_alerts, cap_feeds,
  collection.port_calls, collection.voyages, collection.voyage_points, collection.routes, collection.extra_ports,
  collection.voyage_events RESTART IDENTITY CASCADE;

INSERT INTO locations (id, name, country, admin1, latitude, longitude, timezone, created_at) VALUES
  (1, 'Jakarta', 'Indonesia', 'DKI Jakarta', -6.2, 106.8, 'Asia/Jakarta', '2026-11-01T00:00:00Z'),
  (2, 'Bandung', 'Indonesia', 'Jawa Barat', -6.9, 107.6, 'Asia/Jakarta', '2026-11-02T00:00:00Z'),
  (3, 'Empty Town', NULL, NULL, 1.0, 100.0, NULL, '2026-11-03T00:00:00Z');
SELECT setval('locations_id_seq', 3);

-- Jakarta: 48 hours from 2026-11-19 00:00Z; Bandung: 24 hours from 2026-11-19 12:00Z.
INSERT INTO weather_readings (location_id, time, temperature_2m, apparent_temperature, relative_humidity_2m,
  precipitation, wind_speed_10m, wind_direction_10m, weather_code, fetched_at)
SELECT 1, '2026-11-19T00:00:00Z'::timestamptz + make_interval(hours => h),
       25 + (h % 7) * 0.5, 27 + (h % 5) * 0.3, 70 + (h % 10), CASE WHEN h % 6 = 0 THEN 1.2 ELSE 0 END,
       5 + (h % 4) * 1.5, (h * 15) % 360, CASE WHEN h % 6 = 0 THEN 61 ELSE 1 END, '2026-11-20T06:00:00Z'
FROM generate_series(0, 47) h;
INSERT INTO weather_readings (location_id, time, temperature_2m, apparent_temperature, relative_humidity_2m,
  precipitation, wind_speed_10m, wind_direction_10m, weather_code, fetched_at)
SELECT 2, '2026-11-19T12:00:00Z'::timestamptz + make_interval(hours => h),
       20 + (h % 3) * 0.25, NULL, 85, 0.1 * (h % 3), 3.3, NULL, 3, '2026-11-20T07:30:00.123Z'
FROM generate_series(0, 23) h;

INSERT INTO collection_runs (id, location_id, started_at, finished_at, rows_upserted, status, error) VALUES
  (1, 1, '2026-11-20T05:00:00Z', '2026-11-20T05:00:02Z', 48, 'ok', NULL),
  (2, 1, '2026-11-20T06:00:00Z', '2026-11-20T06:00:01.5Z', 48, 'ok', NULL),
  (3, 2, '2026-11-20T06:00:00Z', NULL, NULL, 'error', 'HTTP 429');
SELECT setval('collection_runs_id_seq', 3);

INSERT INTO field_points (type, lat, lon, start_time, mag, dir, has_data, fetched_at, used_at) VALUES
  ('wind', -6.0, 106.5, 1763510400, '{1.5,2.5}', '{90,180}', true, '2026-11-20T00:00:00Z', '2026-11-20T00:00:00Z'),
  ('wind', -6.5, 106.5, 1763510400, '{1,2}', '{10,20}', true, '2026-11-20T00:00:00Z', '2026-11-20T00:00:00Z'),
  ('waves', -6.0, 106.5, 1763510400, '{0.5,0.7}', '{45,50}', false, '2026-11-20T00:00:00Z', '2026-11-20T00:00:00Z');
INSERT INTO tide_sea_points (key, sea_lat, sea_lon, found_at) VALUES
  ('-6.10,106.80', -6.1, 106.75, '2026-11-20T00:00:00Z'),
  ('1.00,100.00', NULL, NULL, '2026-11-20T00:00:00Z');
INSERT INTO tide_series (sea_lat, sea_lon, start_time, step_seconds, heights, fetched_at, used_at) VALUES
  (-6.1, 106.75, 1763510400, 900, '{0.1,0.2,0.3}', '2026-11-20T00:00:00Z', '2026-11-20T00:00:00Z');

-- RAMUS: three assets (one renamed, one without a name), devices, telemetry, sync state, runs.
INSERT INTO ramus_assets (asset_id, name, status, active, asset_type, asset_category, company_id, company_name,
  metadata, device_count, created_at, updated_at, synced_at) VALUES
  ('a1', 'KM Satu', 'online', true, 'vessel', 'tug', 'c1', 'PT Laut', '{"imo": "123"}', 2, '2026-01-01T00:00:00Z', '2026-11-01T00:00:00Z', '2026-11-20T00:00:00Z'),
  ('a2', 'TB Dua', 'offline', true, 'vessel', 'barge', 'c1', 'PT Laut', NULL, 1, '2026-01-02T00:00:00Z', '2026-11-02T00:00:00Z', '2026-11-20T00:00:00Z'),
  ('a3', NULL, NULL, false, NULL, NULL, NULL, NULL, NULL, 0, NULL, NULL, '2026-11-20T00:00:00Z');
INSERT INTO ramus_renames (kind, key, display) VALUES
  ('asset', 'a2', 'TB Dua Baru'), ('company', 'PT Laut', 'PT Laut Jaya');
INSERT INTO ramus_devices (device_id, unique_id, name, status, asset_id, asset_name, device_type_id, device_type_name,
  description, metadata, created_at, updated_at, synced_at) VALUES
  ('d1', 'u1', 'Gateway', 'online', 'a1', 'KM Satu', 't1', 'gateway', NULL, '{"fw": "1.2"}', '2026-01-01T00:00:00Z', NULL, '2026-11-20T00:00:00Z'),
  ('d2', 'u2', 'Flowmeter', 'online', 'a1', 'KM Satu', 't2', 'flowmeter', 'main', NULL, '2026-01-01T00:00:00Z', NULL, '2026-11-20T00:00:00Z'),
  ('d3', 'u3', 'Gateway', 'offline', 'a2', 'TB Dua', 't1', 'gateway', NULL, NULL, NULL, NULL, '2026-11-20T00:00:00Z');

-- a1: GPS every 10 minutes for 12 hours from 2026-11-20 00:00Z, sailing east; no heading in the data.
INSERT INTO ramus_readings (asset_id, section, time, data, fetched_at)
SELECT 'a1', 'gps', '2026-11-20T00:00:00Z'::timestamptz + make_interval(mins => m * 10),
       jsonb_build_object('latitude', -6.1 + m * 0.001, 'longitude', 106.8 + m * 0.01, 'speed', 8 + (m % 5) * 0.5, 'altitude', NULL),
       '2026-11-20T12:05:00Z'
FROM generate_series(0, 71) m;
INSERT INTO ramus_readings (asset_id, section, time, data, fetched_at)
SELECT 'a1', 'rpm', '2026-11-20T00:00:00Z'::timestamptz + make_interval(mins => m * 30),
       jsonb_build_object('rpm', 900 + m, 'running', m % 2 = 0), '2026-11-20T12:05:00Z'
FROM generate_series(0, 23) m;
-- a2: two fixes with a heading, then a fix without position.
INSERT INTO ramus_readings (asset_id, section, time, data, fetched_at) VALUES
  ('a2', 'gps', '2026-11-20T03:00:00Z', '{"latitude": -5.5, "longitude": 106.0, "speed": 0.2, "heading": 45}', '2026-11-20T12:05:00Z'),
  ('a2', 'gps', '2026-11-20T03:10:00Z', '{"latitude": -5.5, "longitude": 106.0, "speed": 0.1, "heading": 46}', '2026-11-20T12:05:00Z'),
  ('a2', 'gps', '2026-11-20T03:20:00Z', '{"speed": 0}', '2026-11-20T12:05:00Z'),
  ('a2', 'flowmeter', '2026-11-20T03:00:00Z', '{"rate": 12.5, "total": 100000}', '2026-11-20T12:05:00Z');

INSERT INTO ramus_sync_state (asset_id, last_time, last_run_at, last_status, last_error, cooldown_until) VALUES
  ('a1', '2026-11-20T11:50:00Z', '2026-11-20T12:05:00Z', 'ok', NULL, NULL),
  ('a2', '2026-11-20T03:20:00Z', '2026-11-20T12:05:00Z', 'error', 'quota', '2026-11-20T13:00:00Z');
INSERT INTO ramus_runs (id, started_at, finished_at, status, assets, rows_upserted, requests, error) VALUES
  (1, '2026-11-20T11:55:00Z', '2026-11-20T11:56:00Z', 'ok', 2, 120, 6, NULL),
  (2, '2026-11-20T12:05:00Z', '2026-11-20T12:06:00Z', 'partial', 2, 10, 4, 'a2: quota');
SELECT setval('ramus_runs_id_seq', 2);

INSERT INTO asset_weather (asset_id, time, latitude, longitude, temperature_2m, apparent_temperature,
  relative_humidity_2m, precipitation, weather_code, cloud_cover, pressure_msl, visibility, wind_speed_10m,
  wind_direction_10m, wind_gusts_10m, wave_height, wave_direction, sea_level_height_msl, fetched_at)
SELECT 'a1', '2026-11-20T00:00:00Z'::timestamptz + make_interval(hours => h), -6.1 + h * 0.006, 106.8 + h * 0.06,
       28.5 + h * 0.1, 31.2, 75, 0, 2, 40.5, 1009.3, 24000, 12.3 + h, 270, 18.7, 0.8 + h * 0.05, 260, 0.41,
       '2026-11-20T12:10:00Z'
FROM generate_series(0, 11) h;

-- Ports: two ports and an anchorage; port 1 and the anchorage have a zone (listed / unlisted).
INSERT INTO ports (id, key, name, category, country, lat, lon, locode, locode_name, locode_match, wpi_number,
  wpi_name, wpi, wpi_match, gfw, source, imported_at) VALUES
  (1, 'gfw:IDN:TANJUNG PRIOK::0', 'Tanjung Priok', 'port', 'IDN', -6.1, 106.88, 'IDTPP', 'Tanjung Priok', 'wpi', 51190,
   'TANJUNG PRIOK', '{"Harbor Size": "L", "Harbor Type": "CN", "Max Vessel Length (m)": "300", "Repairs": "A"}', 'name',
   '{"cell_count": 12, "label": "TANJUNG PRIOK", "cells": [{"lat": -6.1, "lon": 106.88}]}', 'gfw-public', '2026-11-01T00:00:00Z'),
  (2, 'gfw:IDN:CIREBON::0', 'Cirebon', 'port', 'IDN', -6.71, 108.57, 'IDCBN', 'Cirebon', 'name', NULL,
   NULL, NULL, NULL, '{"cell_count": 3, "label": "CIREBON"}', 'gfw-public', '2026-11-01T00:00:00Z'),
  (3, 'gfw:IDN:PRIOK ANCH::0', 'Priok Anchorage', 'anchorage', 'IDN', -6.0, 106.9, NULL, NULL, NULL, NULL,
   NULL, NULL, NULL, '{"cell_count": 5, "label": "PRIOK ANCH"}', 'gfw-public', '2026-11-01T00:00:00Z');
SELECT setval('ports_id_seq', 3);
INSERT INTO port_imports (id, at, gfw_source, gfw_file, cells, ports, anchorages, with_locode, with_wpi, wpi_source, wpi_error) VALUES
  (1, '2026-11-01T00:00:00Z', 'gfw-public', 'a.csv', 20, 2, 1, 2, 1, 'nga', NULL),
  (2, '2026-11-02T00:00:00Z', 'gfw-public', 'b.csv', 20, 2, 1, 2, 1, 'cache', 'timeout');
SELECT setval('port_imports_id_seq', 2);

INSERT INTO geofences (id, name, kind, points, radius_km, color, visible, notify, area_km2, created_at, updated_at,
  watch_assets, watch_asset_ids, port_id, listed) VALUES
  (1, 'Tanjung Priok', 'polygon', '[[-6.05, 106.85], [-6.05, 106.95], [-6.15, 106.95], [-6.15, 106.85]]', NULL,
   '#38bdf8', true, true, 120, '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z', true, NULL, 1, true),
  (2, 'Priok Anchorage', 'polygon', '[[-5.95, 106.85], [-5.95, 106.95], [-6.05, 106.95]]', NULL,
   '#38bdf8', true, false, 40, '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z', false, NULL, 3, false),
  (3, 'Java Sea', 'circle', '[[-6.0, 106.5]]', 150, '#f97316', true, true, 70000, '2026-11-05T00:00:00Z', '2026-11-05T00:00:00Z',
   true, '{a1,a2}', NULL, true);
SELECT setval('geofences_id_seq', 3);
INSERT INTO asset_fence_state (asset_id, fence_id, inside, since, last_time) VALUES
  ('a1', 3, true, '2026-11-20T01:00:00Z', '2026-11-20T11:50:00Z'),
  ('a2', 3, true, '2026-11-20T03:00:00Z', '2026-11-20T03:10:00Z'),
  ('zz', 3, true, '2026-11-20T04:00:00Z', '2026-11-20T04:00:00Z'),
  ('a1', 1, false, '2026-11-20T00:00:00Z', '2026-11-20T11:50:00Z');

INSERT INTO ship_alerts (id, alert_key, client_id, asset_id, level, message, source, status, first_fired_at,
  last_fired_at, resolved_at, received_at, updated_at) VALUES
  (9000000001, 'OVERSPEED', 'satu01', 'a1', 'WARNING', 'Speed above 12 kn', 'gw', 'firing', '2026-11-20T05:00:00Z', '2026-11-20T06:00:00Z', NULL, '2026-11-20T06:00:00Z', '2026-11-20T06:00:00Z'),
  (9000000002, 'ONAC_OFF', 'satu01', 'a1', 'CRITICAL', 'Shore power off', 'gw', 'firing', '2026-11-20T04:00:00Z', '2026-11-20T04:30:00Z', NULL, '2026-11-20T04:30:00Z', '2026-11-20T04:30:00Z'),
  (9000000003, 'BATTERY_LOW_VOLTAGE', 'dua02', 'a2', 'INFO', 'Battery 11.2 V', 'gw', 'resolved', '2026-11-19T04:00:00Z', '2026-11-19T05:00:00Z', '2026-11-19T06:00:00Z', '2026-11-19T06:00:00Z', '2026-11-19T06:00:00Z'),
  (9000000004, 'OVERSPEED', 'other99', NULL, 'WARNING', 'Speed above 12 kn', 'gw', 'firing', '2026-11-20T02:00:00Z', '2026-11-20T02:00:00Z', NULL, '2026-11-20T02:00:00Z', '2026-11-20T02:00:00Z'),
  (9000000005, 'ONAC_OFF', 'tiga03', 'a3', 'CRITICAL', 'Shore power off', 'gw', 'firing', '2026-11-20T01:00:00Z', '2026-11-20T01:00:00Z', NULL, '2026-11-20T01:00:00Z', '2026-11-20T01:00:00Z');

INSERT INTO alert_rules (id, name, metric, op, threshold, location_id, hours_ahead, enabled, created_at, scope, fence_id, asset_id) VALUES
  (1, 'Hot Jakarta', 'temperature_2m', '>=', 33, 1, 24, true, '2026-11-01T00:00:00Z', 'cities', NULL, NULL),
  (2, 'Windy zone', 'wind_speed_10m', '>=', 40, NULL, 24, true, '2026-11-02T00:00:00Z', 'zones', 3, NULL),
  (3, 'Satu waves', 'wave_height', '>=', 2.5, NULL, 12, true, '2026-11-03T00:00:00Z', 'assets', NULL, 'a1'),
  (4, 'Dua waves', 'wave_height', '>=', 2.5, NULL, 12, false, '2026-11-04T00:00:00Z', 'assets', NULL, 'a2'),
  (5, 'Gone ship', 'wave_height', '>=', 2.5, NULL, 12, true, '2026-11-05T00:00:00Z', 'assets', NULL, 'gone'),
  (6, 'All ships', 'wind_speed_10m', '>=', 30, NULL, 12, true, '2026-11-06T00:00:00Z', 'assets', NULL, NULL);
SELECT setval('alert_rules_id_seq', 6);

-- Voyages. a1: Tanjung Priok → Cirebon (through an anchorage, so with a queue) → an unknown jetty →
-- underway. a2: abandoned.
INSERT INTO collection.port_calls (id, asset_id, kind, port_key, port_name, lat, lon, entered_ts, arrived_ts,
  anchored_ts, berthed_ts, departed_ts) OVERRIDING SYSTEM VALUE VALUES
  (1, 'a1', 'port', 'gfw:IDN:TANJUNG PRIOK::0', 'Tanjung Priok', -6.1, 106.88, '2026-11-17T01:00:00Z', '2026-11-17T02:00:00Z', NULL, '2026-11-17T02:00:00Z', '2026-11-18T00:00:00Z'),
  (2, 'a1', 'port', 'gfw:IDN:CIREBON::0', 'Cirebon', -6.71, 108.57, '2026-11-18T11:30:00Z', '2026-11-18T12:00:00Z', '2026-11-18T12:00:00Z', '2026-11-18T14:45:00Z', '2026-11-19T06:00:00.5Z'),
  (3, 'a1', 'unknown', NULL, NULL, -6.3, 107.5, '2026-11-19T13:00:00Z', '2026-11-19T13:00:00Z', NULL, NULL, '2026-11-20T00:00:00Z'),
  (4, 'a2', 'anchorage', 'gfw:IDN:PRIOK ANCH::0', 'Priok Anchorage', -6.0, 106.9, '2026-10-01T00:00:00Z', '2026-10-01T00:30:00Z', '2026-10-01T00:30:00Z', NULL, '2026-10-02T00:00:00Z'),
  (5, 'a3', 'unknown', NULL, NULL, -5.1, 105.2, '2026-11-20T02:00:00Z', '2026-11-20T02:00:00Z', NULL, NULL, NULL);
INSERT INTO collection.voyages (id, asset_id, from_call_id, to_call_id, depart_ts, arrive_ts, distance_nm, status,
  max_gap_min, usable, unusable_reason) OVERRIDING SYSTEM VALUE VALUES
  (1, 'a1', 1, 2, '2026-11-18T00:00:00Z', '2026-11-18T12:00:00Z', 112.3, 'arrived', 12.5, true, NULL),
  (2, 'a1', 2, 3, '2026-11-19T06:00:00.5Z', '2026-11-19T13:00:00Z', 68.27, 'arrived', 30, false, 'unknown_port'),
  (3, 'a1', 3, NULL, '2026-11-20T00:00:00Z', NULL, 40.1, 'underway', 10, false, NULL),
  (4, 'a2', 4, NULL, '2026-10-02T00:00:00Z', NULL, NULL, 'abandoned', 5000, false, NULL);
INSERT INTO collection.voyage_points (voyage_id, ts, dist_to_go_nm, time_to_go_min, features) VALUES
  (1, '2026-11-18T06:00:00Z', 55.555, 360, '{"sog_15m": 9.4, "wind_head_kn": -3.2, "local_hour": 13}'),
  (1, '2026-11-18T00:10:00Z', 110.25, 710, '{"sog_15m": 4.1, "wind_head_kn": null, "local_hour": 7}'),
  (1, '2026-11-18T11:50:00Z', NULL, 10, '{}');
INSERT INTO collection.voyage_events (id, kind, asset_id, voyage_id, ts) OVERRIDING SYSTEM VALUE VALUES
  (1, 'departed', 'a1', 1, '2026-11-18T00:00:00Z'), (2, 'arrived', 'a1', 1, '2026-11-18T12:00:00Z'),
  (3, 'departed', 'a1', 2, '2026-11-19T06:00:00.5Z'), (4, 'gap', 'a1', 2, '2026-11-19T08:00:00Z');

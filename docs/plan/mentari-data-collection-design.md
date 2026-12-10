# Mentari — Data Collection Design

_26 Nov 2026 · source: Claude Docs (web), saved copy in [`original/`](original/mentari-data-collection-design.html)_

## Purpose and scope

Today Mentari collects everything inside one Express process: eight scheduled jobs writing to one PostgreSQL 16 database. This design splits collection into its own system, separate from the Mentari backend, then grows it in phases until the ETA learns from past voyages. The backend only reads from it, through a read API and a read-only database role. The same system later becomes the RAMUS V5 collection server.

Design goals:

- **Training data first.** Every position point can be labelled later with its true time-to-arrival.
- **Context at the moment.** Wind, waves and current are stored as they were at each point, not re-fetched later.
- **Replayable.** Raw messages are archived, so voyages and features can be rebuilt when the logic changes.
- **Portable.** Tables and topics match the planned V5 layout (single PostgreSQL, collection server in Singapore).
- **Decoupled.** Separate repo, deploy and server from the web backend. The backend never writes telemetry; collection never serves users.

**Out of scope: alerting.** Alerts run as their own service and take with them what Mentari does today for alerts: ship alerts from the ships' alert endpoint, official CAP warnings (BMKG, GDACS, WMO-listed national services), ship and zone rules, geofence crossings and the notification bell. Collection only provides validated points, weather at assets and voyage events; it evaluates no rules and sends no notifications.

## Mentari today

The current collection jobs, all started from `internal/app/app.go` (`startCollectorJobs` / `startAlertJobs`), and where each one goes after the split. File names in parentheses are the Go packages; the original TypeScript file each was ported from is noted after it.

| Job (file) | Pulls from | Interval | Writes to | Moves to |
|---|---|---|---|---|
| RAMUS telemetry (`internal/ramus/ingest.go`, was `ramus/ingest.ts`) | RAMUS Open API: GPS, RPM, aux engines, flowmeter, bunker | 10 min, minute data | `ramus_readings` (kept forever: `RAMUS_RETENTION_DAYS=0` by default; was 90 days in the TS backend) | Collection |
| Wind and wave grid (`internal/field`, was `field.ts`) | Open-Meteo forecast + marine | 180 min, 0.5° grid | `field_points` | Collection |
| Tides and sea level (`internal/tides`, was `tides.ts`) | Open-Meteo marine | 180 min | sea level grid | Collection |
| Weather at assets (`internal/ramus/weather.go`, was `ramus/weather.ts`) | Stored grid, blended at each asset's hourly position | 30 min, 48 h lookback | `asset_weather` | Collection |
| City weather (`internal/collector`, was `collector.ts`) | Open-Meteo forecast | 60 min | `weather_readings` | Collection |
| Ship alerts (`internal/ramus/shipalerts.go`, was `ramus/shipAlerts.ts`) | Ships' alert endpoint | 60 s | `ship_alerts` | Alert service |
| CAP warnings (`internal/cap/ingest.go`, was `cap/ingest.ts`) | BMKG, GDACS, WMO-listed feeds | 10 min | `cap_alerts` | Alert service |
| Rules and crossings (`internal/notify/notify.go`, `internal/ramus/assetrules.go`, `internal/ramus/fencewatch.go`, was `notifications.ts`, `assetRules.ts`, `fenceWatch.ts`) | Mentari's own database | 10 min | `notifications` | Alert service |

On-demand fetchers stay with the backend: map tiles (EMODnet, Seascape, OpenSeaMap), geocoding and Nominatim lookups, and ETA routing (`internal/waterrouter`, `internal/searoute`, ports of `waterRouter.ts` and searoute-ts). The port import (GFW anchorages, UN/LOCODE, WPI; `internal/ports/import.go`, `cmd/ports-import`) moves to collection, since port zones drive voyage detection.

Today's ETA is route distance ÷ speed, where speed is the typed value, else current SOG, else the 6-hour moving average, else 10 kn. It ignores weather, currents and port waiting time.

## Data sources

Vessel data starts as today's RAMUS Open API polling and moves to EMQX push in a later phase; the rest are pulled or curated.

| Source | How it arrives | Rate | Fields kept | Used for |
|---|---|---|---|---|
| Vessel telemetry, now (RAMUS Open API) | Polled, quota-aware, last 15 min re-fetched for late data | Every 10 min, minute rows | GPS, SOG, heading, ME RPM, aux engines, flowmeter, bunker | Track, voyages, ETA target |
| Vessel telemetry, later (TSU, ERU, Meridian M20 via EMQX) | MQTT push | 1 / min, near real time | Same fields, keyed by name | Live ETA without 10-min lag |
| AIS, other vessels (aisstream.io to start; paid satellite AIS later) | WebSocket stream, filtered by bounding box and ship type | Every message, stored at most 1 / min per MMSI | MMSI, IMO, name, type, size, position, SOG, COG, heading, nav status, destination, reported ETA, draught | Traffic near the fleet, port congestion, more voyages to learn from |
| AIS, own fleet (ship's AIS transponder via the gateway's NMEA input) | MQTT push, with telemetry | As sent | Same AIS fields for RAMUS vessels | Cross-check GPS; destination and draught typed in by crew |
| Weather and sea state (Open-Meteo forecast + marine) | Pulled into a 0.5° grid, blended at asset positions | Grid every 3 h; assets every 30 min | wind and gusts, waves, swell, current, sea level, visibility | ETA features, map layers |
| Ports and anchorages (GFW, UN/LOCODE, WPI) | Imported once, then edited as zones | On change | name, codes, polygon zone, port or anchorage | Port-call detection |
| Voyage plan (optional) | Entered in Mentari, sent through the Read API | Per voyage | destination, planned departure, draft | Known destination for live ETA |

**AIS choice:** aisstream.io is free but in beta, with no uptime guarantee, and coverage depends on shore receivers, so check Indonesian waters on its coverage map before relying on it. Paid feeds (Spire, MarineTraffic/Kpler, VesselFinder, Datalastic) add satellite AIS for open sea, plus history for backfilling training data. Keep the AIS client behind one interface so the provider can change without touching the rest.

Payloads are parsed by field name, never by column position. This avoids the shifted-column problem already seen in CSV exports when a blank GPS altitude moved later fields left.

## Ingestion architecture

![Collection runs as its own service; the backend and alerts only consume it](ingestion-architecture.svg)

Everything inside the shaded box deploys together on the collection server and owns the database. Phase 1 keeps today's RAMUS API polling, and the AIS stream joins in phase 2; EMQX push, the voyage builder and the learned ETA arrive in later phases. The alert service and Mentari backend sit outside and only consume: the backend's single write is voyage plans, through the Read API.

## Data model

One PostgreSQL database with TimescaleDB, in its own `collection` schema. The collection service owns every write. The Mentari backend gets a read-only role; through the Read API it can write `voyage_plans` only.

| Table | Grain | Key columns | Notes |
|---|---|---|---|
| `positions` (hypertable) | 1 row per vessel per minute | vessel_id, ts, lat, lon, sog, cog, heading, rpm, fuel_rate, qc_flags | Unique on (vessel_id, ts); compressed after 7 days |
| `weather_snapshots` | 1 row per grid cell per hour | cell_id, valid_ts, fetched_ts, wind\_\*, wave\_\*, swell\_\*, current\_\* | 0.5° cells, today's field_points; keeps the forecast as fetched |
| `ports` | 1 row per port or jetty | port_id, name, geofence (polygon), tz | Edited by ops |
| `port_calls` | 1 row per stay in a geofence | vessel_id, port_id, arrived_ts, departed_ts | Built by voyage builder |
| `voyages` | 1 row per port-to-port leg | voyage_id, vessel_id, from_port, to_port, depart_ts, arrive_ts, distance_nm, status | status = underway / arrived / abandoned |
| `voyage_points` | 1 row per position inside a voyage | voyage_id, ts, dist_to_go_nm, time_to_go_min, features (jsonb) | The ETA training set; rebuilt on replay |
| `voyage_plans` | 1 row per planned voyage | vessel_id, to_port, planned_depart_ts | Only table the backend writes |
| `eta_predictions` | 1 row per vessel per run | vessel_id, voyage_id, run_ts, eta_ts, p10_ts, p90_ts, model_version | Kept to score accuracy after arrival |

```sql
CREATE TABLE collection.positions (
  vessel_id   int          NOT NULL,
  ts          timestamptz  NOT NULL,   -- device time, UTC
  received_ts timestamptz  NOT NULL,
  lat double precision, lon double precision,
  sog real, cog real, heading real,
  rpm real, fuel_rate real,
  qc_flags    smallint     NOT NULL DEFAULT 0,
  PRIMARY KEY (vessel_id, ts)
);
SELECT create_hypertable('collection.positions', 'ts', chunk_time_interval => interval '7 days');
```

**Migration from Mentari:** `ramus_readings` (one JSONB row per asset, section and minute) is flattened into `positions` by a one-time backfill, then by the ingest job. `asset_weather` becomes a feature lookup for `voyage_points`. Ports and zones keep their ids so geofences in the alert service still match.

AIS tables sit beside the RAMUS ones, so AIS never overwrites what a RAMUS vessel's own sensors report:

| Table | Grain | Key columns | Notes |
|---|---|---|---|
| `ais_positions` (hypertable) | 1 row per MMSI per minute, at most | mmsi, ts, lat, lon, sog, cog, heading, nav_status, source | Compressed after 7 days |
| `ais_vessels` | 1 row per MMSI, updated on static messages | mmsi, imo, name, call_sign, ship_type, length, beam, draught, destination, reported_eta | Destination and ETA are typed by crew; treat as hints |
| `vessel_links` | 1 row per RAMUS asset | asset_id, mmsi, imo | Joins a RAMUS vessel to its AIS identity; voyages built from AIS carry source = ais |

## Voyage segmentation and ETA training data

A voyage is the time between leaving one port geofence and settling inside the next. The voyage builder runs every 5 minutes and on replay, turning raw points into labelled training rows.

1. **Detect port calls.** Vessel inside a port polygon with SOG under 1 kn for 15 min or more opens a port call; leaving the polygon above 3 kn closes it.
2. **Cut voyages.** Each departed → arrived pair becomes a `voyages` row. Departures with no arrival after 2× the route's longest past duration are marked abandoned.
3. **Build reference routes.** Start with Mentari's existing water router (depth grid + `internal/searoute`, the Go port of searoute-ts) for each port pair; once a pair has 5+ completed voyages, switch to the median track actually sailed. Distance-to-go is measured along this route, not as a straight line, so headland detours don't distort the ETA.
4. **Label every point.** On arrival, each point in the voyage gets `time_to_go_min = arrive_ts − ts`. This is the ETA target.
5. **Attach features.** Per point, store:
   - dist_to_go_nm along the reference route
   - SOG averaged over 15 and 60 min, ME RPM
   - head/tail wind, wave and current components along the vessel's course, from the nearest hourly snapshot
   - hour of day (local), vessel_id, route (port pair)
6. **Emit events.** Publish `voyage/departed`, `voyage/arrived` and `voyage/gap` to MQTT for the alert system and the backend.

How the ETA learns from past voyages, in three steps of rising effort:

1. **Learned speed.** Replace the fallback chain (typed, SOG, 6 h average, 10 kn) with the median speed of past voyages on the same route, by vessel, binned by head/tail wind and wave height. Distance stays from the router.
2. **Port and waiting time.** Learn time from geofence entry to berth from `port_calls`, per port and per vessel, and add it to the arrival.
3. **Trained model.** Gradient-boosted model on `voyage_points` predicting `time_to_go_min`, with p10 and p90 bounds. Every prediction is stored in `eta_predictions` and scored after arrival, so a new model ships only if it beats the current one on mean absolute error.

What AIS adds to the ETA:

- **More voyages to learn from.** The voyage builder runs on AIS tracks too, so routes the fleet sails rarely still have past trips from other vessels of similar type and size.
- **Port congestion.** Count AIS vessels at anchor in each port zone (nav status 1, SOG under 1 kn); queue length becomes a feature for waiting time.
- **Destination hint.** When no voyage plan is entered, the AIS destination field suggests the next port, matched to UN/LOCODE.
- **Benchmark.** The ETA crews report over AIS gives a baseline the learned ETA must beat.

## Data quality and validation

Bad points are flagged, not deleted: each failed check sets a bit in `qc_flags`, and the voyage builder skips flagged points. Raw messages stay in the archive either way.

| Check | Rule | Action |
|---|---|---|
| Null island | lat and lon both 0, or outside ±90 / ±180 | Flag, exclude from track |
| Position jump | Implied speed from previous point > 25 kn | Flag; keep for review |
| Duplicate | Same vessel_id + ts already stored | Upsert, last write wins |
| Late data | Arrives after newer points (store-and-forward) | Accept up to 7 days late; re-run voyage builder for that window |
| Clock drift | device ts differs from received ts by > 5 min while online | Flag; use received ts |
| Gap | No point for > 10 min while underway | Write gap marker, emit `voyage/gap` |
| Stale SOG | SOG > 2 kn but position unchanged for 5 points | Flag GPS as frozen |
| Schema | Missing required fields or wrong types | Reject to dead-letter topic with the reason |

AIS adds its own checks: drop the "not available" values (lat 91, lon 181, SOG 102.3 kn, heading 511); reject MMSIs that aren't 9 digits; flag an MMSI seen in two places at once (shared or spoofed); and accept satellite messages arriving minutes late, since they come in bursts.

## Retention and storage

Keep per-minute positions forever: past voyages are the ETA model's only training data. At the full fleet of about 60 vessels that is 86,400 rows a day, about 31.5 million a year. Estimated at roughly 150 bytes a row with indexes, that is about 5 GB a year raw, well under 1 GB after Timescale compression.

> **Do this now:** Mentari deletes RAMUS telemetry after 90 days (`RAMUS_RETENTION_DAYS=90`), which throws away future training data. Set it to 0 today; at roughly 1–2 MB per asset per day as JSONB it is cheap to keep until the split.
>
> **Status (2026-12-08):** done — default is now 0 in `internal/config/config.go`.

AIS is the largest input by far, so it is filtered before it is stored: only bounding boxes around the fleet's sailing areas, only cargo, tanker, tug and passenger types, and at most one row per MMSI per minute. Keep `ais_positions` at full rate for 1 year, then downsample to 10 minutes; `ais_vessels` and AIS-built voyages are kept forever.

| Data | Hot (uncompressed) | Then | Kept |
|---|---|---|---|
| positions | 7 days | Compressed chunks | Forever |
| 10-min continuous aggregate (map, overviews) | Always | — | Forever |
| weather_snapshots | 30 days | Compressed | Forever (small: ~1,440 rows/day) |
| voyages, port_calls, voyage_points, eta_predictions | Always | — | Forever |
| Raw MQTT archive (JSONL, daily files, object storage) | — | — | 1 year, for replay |
| Dead-letter topic | 14 days | — | Dropped |

## Roadmap

Each phase ships on its own and leaves Mentari working; the ETA gets better from phase 3 on.

| Phase | What changes | Done when |
|---|---|---|
| 1. Split out | Move the five collection jobs and port import into a separate service and repo; same RAMUS API polling; alert jobs move to the alert service | Mentari backend has no schedulers left and reads only through the Read API |
| 2. Keep and clean history, start AIS | TimescaleDB, positions backfilled from ramus_readings, QC flags, retention forever, raw archive; AIS stream for the fleet's areas starts recording, since its history only builds from day one | 90+ days of clean minute data per vessel and of AIS around the fleet |
| 3. Voyages | Voyage builder on RAMUS and AIS tracks: port calls from GFW zones, voyages, voyage_points labelled with time-to-go; vessel_links set up | Past voyages listed per vessel and route, checked by hand on a few known trips |
| 4. Learned ETA | Learned speed by route and sea state, then port waiting time with AIS congestion; predictions stored and scored against today's ETA and the AIS-reported ETA | Error after arrival lower than both |
| 5. Real time and model | EMQX push instead of 10-min polling, own-ship AIS from gateways; trained model with p10/p90; same service moves to the V5 collection server | Live ETA updates every minute; V5 backend reads it |

Phase 1 is in progress: see [phase1-runbook.md](phase1-runbook.md).

## Interfaces, path to V5 and open questions

The collection system exposes three contracts; anything else is internal and can change freely.

| Consumer | Interface | What it gets |
|---|---|---|
| Mentari backend | Read API (REST, internal network) + read-only DB role | Latest positions, tracks, voyages, current ETA, weather grid tiles, asset weather |
| Mentari backend | Write through the Read API | Voyage plans (destination, departure, draft) |
| Alert service | Read API, plus events (webhook now, MQTT topics once EMQX is in) | Latest positions and readings for ship rules, weather at assets, zones, voyage/departed, voyage/arrived, voyage/gap |

For V5, the service moves as-is to the Singapore collection server; the ASP.NET backend reads the same tables and API.

Open questions:

- [ ] Does Mentari get the full fleet or a test subset of vessels?
- [ ] Open-Meteo's free tier is for non-commercial use; confirm a paid API plan before production.
- [ ] Is the destination usually known at departure, or must it be inferred from heading and history?
- [ ] Which port pairs come first for checking voyages by hand (e.g. Jetty ULK → Morowali)?
- [ ] Does the RAMUS Open API daily quota cover a full-fleet backfill, or does phase 2 need a direct database export?
- [ ] Where does the alert service run: next to collection, or with the backend?
- [ ] Is aisstream.io coverage good enough on the fleet's routes, or is a paid satellite AIS feed needed from the start?
- [ ] Which bounding boxes and ship types should the AIS stream keep?
- [ ] Do RAMUS gateways have access to each ship's AIS transponder output (NMEA 0183) for own-ship AIS?

## Sources

- aisstream.io documentation
- Spire Maritime Standard AIS
- Mentari repo: github.com/DEsiege/open-meteo-app (README, `server/src`)

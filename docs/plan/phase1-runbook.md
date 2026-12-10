# Phase 1 runbook — split out collection and alerts

_8 Dec 2026 · status: in progress · design: [mentari-data-collection-design.md](mentari-data-collection-design.md)_

Phase 1 runs collection and alerts as their own processes. The web backend keeps serving users, has no schedulers, and reaches collection and alerts only through their internal HTTP APIs. All three still share one database and one Go module; a separate repo comes later.

## Modes and binaries

One binary, four modes, picked by `MODE`:

| MODE | Runs | Listens on |
|---|---|---|
| `all` (default) | Public API + every scheduler. Today's single process; Mentari works unchanged. | `PORT` (4000) |
| `backend` | Public API only, no schedulers. Jobs go to collector/alerts over HTTP. | `PORT` (4000) |
| `collector` | Weather, field grid, tides, RAMUS ingest, asset weather, port import + collector API | `COLLECTOR_PORT`, else `PORT`, else 8091 |
| `alerts` | CAP ingest, notifications, ship alerts, zone checks + alert API | `ALERTS_PORT`, else `PORT`, else 8092 |

```sh
go run .                    # MODE from env, default all
go run ./cmd/collector      # same as MODE=collector
go run ./cmd/alerts         # same as MODE=alerts
```

### Run the split locally

Three terminals, same `DATABASE_URL` (a `.env` in the working directory is loaded). The alert service reads collection data from the collector, so its jobs log errors until the collector is up:

```sh
go run ./cmd/collector                       # :8091, posts webhooks to ALERTS_URL
go run ./cmd/alerts                          # :8092, reads through COLLECTOR_URL
MODE=backend go run .                        # :4000, uses COLLECTOR_URL / ALERTS_URL
```

Defaults (`http://localhost:8091`, `http://localhost:8092`) fit this layout, so no extra env is needed locally. Quick checks:

```sh
curl localhost:8091/health; curl localhost:8092/health; curl localhost:4000/health
curl localhost:4000/ramus/status             # state comes from the collector
curl -X POST localhost:4000/collect-all      # collector logs the run
```

**Start order does not matter.** Every mode runs `handlers.Migrate` at startup under a Postgres advisory lock, so processes starting together migrate one at a time.

## Environment per service

`DATABASE_URL` is used by every service (default `postgres://postgres:postgres@localhost:5432/open_meteo`). `MODE` picks the service.

Shared by every service:

- `INTERNAL_TOKEN`: shared bearer token of the internal APIs. When set, the collector and alert APIs answer 401 without `Authorization: Bearer <token>` (except `GET /health`), and the backend client, the backend's reverse proxy and the collector's webhook send it. Empty = no check (a warning is logged at start). Set the same value on all three services.
- `MIGRATE`: `false` (or `0`, `no`, `off`) skips `handlers.Migrate` at startup. Default: migrate.

| Service | Variables (default) |
|---|---|
| Backend | `PORT` (4000), `CLIENT_ORIGIN` (http://localhost:5173), `CLIENT_DIST` (client/dist), `TILE_CACHE_DIR` (tile-cache), `TILE_USER_AGENT`, `COLLECTOR_URL` (http://localhost:8091), `ALERTS_URL` (http://localhost:8092) |
| Collector | `COLLECTOR_PORT` (8091), `ALERTS_URL` (webhook target), `COLLECT_INTERVAL_MINUTES` (60), `FIELD_COLLECT_INTERVAL_MINUTES` (180, also tides), `RAMUS_API_URL` (https://api.ramus.asia), `RAMUS_API_TOKEN`, `RAMUS_INTERVAL_MINUTES` (10), `RAMUS_RESOLUTION` (minute), `RAMUS_TIMEZONE` (7), `RAMUS_BACKFILL_HOURS` (24), `RAMUS_MAX_DAYS_PER_RUN` (2), `RAMUS_PAGE_SIZE` (100), `RAMUS_QUOTA_RESERVE` (20), `RAMUS_RETENTION_DAYS` (0), `RAMUS_ASSET_IDS`, `RAMUS_RENAME_ASSETS`, `RAMUS_RENAME_COMPANIES`, `ASSET_WEATHER_INTERVAL_MINUTES` (30), `ASSET_WEATHER_LOOKBACK_HOURS` (48) |
| Alerts | `ALERTS_PORT` (8092), `COLLECTOR_URL` (http://localhost:8091, Read API and `POST /field/series`), `CAP_COUNTRIES` (default list, overridden in the app), `CAP_INTERVAL_MINUTES` (10, 0 disables), `CAP_MAX_AGE_HOURS` (72), `CAP_MAX_FETCHES_PER_RUN` (150), `CAP_USER_AGENT`, `SHIP_ALERTS_URL` (empty disables), `SHIP_ALERTS_INTERVAL_SECONDS` (60), `SHIP_ALERTS_CLIENT_MAP` |

`RAMUS_RETENTION_DAYS` now defaults to **0 = keep forever**; a value above 0 still deletes older `ramus_readings` and `asset_weather`. `MODE=all` reads all of the above.

## Internal APIs

No CORS; auth only through `INTERNAL_TOKEN` (see above). **Internal network only:** do not expose 8091/8092.

### Collector (`COLLECTOR_PORT`, 8091)

| Method and path | Response |
|---|---|
| `GET /health` | `{ok: true}` (DB reachable) |
| `GET /status` | `{running, lastUsage, enabled, intervalMinutes, resolution, timezone, retentionDays}` (RAMUS ingest state and the collector's RAMUS settings) |
| `POST /collect-all` | City weather results, like the public route |
| `POST /locations/{id}/collect` | Body `{pastDays?, forecastDays?}` → `{rows}` |
| `POST /field/collect` | Points refreshed per layer |
| `POST /field/series` | Body `{type, points: [{lat, lon}]}` → hourly series of those grid points (`field.LoadFieldSeries`: fetches missing points from Open-Meteo and stores them). Used by the alert service's zone rules; 400 on an unknown type |
| `POST /history` | Body `{date, before?, after?}` → `{start, end, fetched, fromCache}` (Open-Meteo archive/forecast into `weather_readings`; 429 if Open-Meteo rate-limits) |
| `POST /ramus/sync` | 202 `{started: true}`; 409 if a run is in progress; 400 if no `RAMUS_API_TOKEN` |
| `GET /field/{type}/{step}/{tx}/{ty}` | One field tile (fetches and stores missing points) |
| `GET /tides?lat=&lon=` | Tide series |
| `GET /locations/{id}/tides` | Tide series of a stored location |

After each RAMUS ingest the collector posts `{ALERTS_URL}/events/ramus-ingested` (5 s timeout, best effort: failures are logged, never retried).

### Read API (collector, `GET /read/...`)

Typed reads of collection-owned data (`internal/readapi` over `internal/readstore`), gzip, same `INTERNAL_TOKEN`. The backend and the alert service read collection data only through these; `MODE=all` calls the same `readstore` code in-process. Times in the query are RFC 3339 and the caller sends every default (e.g. "now") explicitly; a missing row is 200 `null`; a bad parameter 400; a failed query 500 `{"error"}`.

| Path | Serves (public route) |
|---|---|
| `/read/assets` | asset list (`ramus_assets_v`); the backend caches it 2 min for vessel names (`/ship-alerts*`, `/geofences/status`, `/notifications/rules`) |
| `/read/weather/summary`, `/read/weather/at?at=` | `/locations`, `/map` (merged with `locations` in the backend) |
| `/read/weather/readings`, `/daily`, `/nearest`, `/days`; `/read/collection-runs` | `/locations/{id}/readings`, `/daily`, `/current` fallback, `/history/days`, `/locations/{id}/runs` |
| `/read/ramus/status`, `/positions?at=`, `/assets/{id}`, `/assets/{id}/readings`, `/assets/{id}/track` | `/ramus/status`, `/ramus/assets` (firing ship alerts merged in the backend), `/ramus/assets/{id}...` |
| `/read/eta/fix?asset=`, `/read/eta/ports` | `/eta` (routing stays in the backend), `/eta/ports` |
| `/read/ports`, `/read/ports/{id}` | `/ports`, `/ports/{id}` (zones from `geofences` merged in the backend) |
| `/read/stats/field`, `/read/stats/tides` | `/field/stats`, `/tides/stats` |
| `/read/datalog/{source}/rows`, `/read/datalog/assets/entities`, `/read/datalog/weather/last-times` | `/datalog/*` (CSV up to 200k rows) |

Reads of the alert service (`readstore.AlertReader`, MODE=alerts via `internal/alertsrc`):

| Path | Serves (alert job) |
|---|---|
| `/read/weather/peaks?location=1,2&metric=&op=&threshold=&from=&to=` | city rules (`notify`): first time and peak of "metric op threshold" per location in `[from, to)`; `metric` from the city METRICS whitelist (or `thunderstorm`), `op` `<=`/`>=`, else 400. `location` may repeat. The caller sends `from` = now truncated to the hour, `to` = now + hours ahead |
| `/read/assets/values?metric=&asset=` | ship rules (`asset_speed`, `asset_offline`, `asset_rpm`, `asset_wind`, `asset_gust`, `asset_wave`; unknown metric = `[]`) |
| `/read/assets/identities` | asset ids with RAMUS and display names: zone crossings, ship-alert matching and titles |
| `/read/ramus/assets/{id}/fixes?since=` | gps fixes after `since` (ascending, max 20000), or only the latest without `since`: zone crossings, ship-alert positions |

Timeouts: 30 s; 10 min for tracks, readings, data log rows, gps fixes and `POST /field/series`.

### Alerts (`ALERTS_PORT`, 8092)

| Method and path | Response |
|---|---|
| `GET /health` | `{ok: true}` |
| `POST /events/ramus-ingested` | 202 `{started}`; `false` if a zone check is already running |
| `POST /fences/check` | `{crossings}` (after a zone's watch settings change) |
| `POST /cap/ingest` | `{results, registerError}` (ingest every feed now) |
| `POST /cap/request-ingest` | 202 `{requested: true}` (ingest feeds that are due, e.g. new countries) |
| `POST /notifications/check` | `{created}` |
| `GET /ship-alerts/state` | `{lastSync, lastError}` |
| `GET /cap/status` | `{countries, registerError}` |

A lost webhook only delays crossings: the alert service also checks asset zones itself, 1 min after start and then every 10 min.

## Backend in MODE=backend

Implemented by `handlers.RemoteJobs` (`handlers/servicejobs.go`) on top of `internal/svcclient`:

- No schedulers, no `ramus.ApplyRenames`, no port import, no in-process zone hooks.
- Job routes forward to the services: `/collect-all`, `/locations/{id}/collect`, the initial 7-day collect on `POST /locations`, `/field/collect`, `/ramus/sync` and the `/ramus/status` ingest state and RAMUS settings (`enabled`, `running`, `usage`, `intervalMinutes`, `resolution`, `timezone`, `retentionDays`) go to the collector; `/alerts/ingest`, the follow-up ingest on `PUT /alerts/countries`, the country list on `GET /alerts/countries`, `/notifications/check`, the zone check on `PATCH /geofences/{id}` and the ship-alert sync state on `GET /ship-alerts` go to alerts. The backend needs no `RAMUS_API_TOKEN`: the collector decides (its 400 is passed through).
- `/field/*` tiles, `/tides`, `/locations/{id}/tides` and `POST /history` are reverse-proxied to the collector, since they fetch and write. The proxy drops the client's `Authorization` header and sends `INTERNAL_TOKEN`.
- Collection data (weather readings, RAMUS telemetry, asset weather, ports, grid stats) is read through the collector's Read API (`handlers.RemoteReader`, set with `handlers.SetReader`). User-owned reads and writes (locations, measurements, geofences, rules, notifications, settings) and alert tables stay on the database.

In `MODE=all` the same handlers call the jobs in-process (`handlers.LocalJobs`) and read the database directly (`readstore.Store`), as before.

### When a service is down or fails

- A service answering non-2xx: the backend answers with the same status and `{"error": <upstream message>}` (e.g. 409 on `/ramus/sync` while a run is in progress).
- A service unreachable or timing out: **502** `{"error": "collector service: ..."}` / `"alerts service: ..."` on the job routes, and 502 `{"error": "collector service unavailable: ..."}` on the proxied tile and tide routes.
- Timeouts: 30 s for state reads and triggers (`/status`, `/ramus/sync`, `/cap/request-ingest`, `/cap/status`, `/ship-alerts/state`); 10 min for synchronous jobs (collect-all, location collect, field collect, CAP ingest, notifications check, fence check). Proxied routes have no extra timeout.
- Read API unreachable: 502 `{"error": "collector service: ..."}` on the read routes, except `GET /locations` (locations listed, `reading_count`/`last_fetched_at` null) and the vessel names (last cached list, else asset ids / null names).
- Degrades instead of failing: `GET /ramus/status` (error logged; `running: false`, `usage: null`, the backend's own RAMUS settings), `GET /ship-alerts` (`lastError` = the error), `GET /alerts/countries` (empty `countries`, `registerError` = the error), `PUT /alerts/countries` (countries saved, request-ingest failure logged), `PATCH /geofences/{id}` (fence check failure logged), `POST /locations` (201 with `collectError`).

## Alert service in MODE=alerts

- Collection data comes from the collector: city rules (`/read/weather/peaks`; `locations` itself is read from the database), ship rules (`/read/assets/values`), asset zone crossings and ship alerts (`/read/assets/identities`, `/read/ramus/assets/{id}/fixes`). `app.RunAlerts` sets `alertsrc.Set(collector client)`; `MODE=all` keeps `readstore.New(db)` in-process.
- Zone rules load grid series with `POST /field/series` (`zone.SetSeriesLoader`), so the alert process never calls Open-Meteo or writes `field_points`.
- Collector down or failing: the run fails and logs (`[notify] check failed`, `[zones] asset check failed`, `[ship-alerts] sync failed`, which also sets `lastError`); the next scheduled run retries. A zone rule whose series cannot be loaded is logged and skipped, the other rules still run. `POST /notifications/check` and `POST /fences/check` answer 500 with the error.

## Database roles

[`docs/sql/roles.sql`](../sql/roles.sql) creates `mentari_collection`, `mentari_alerts` and `mentari_backend` (manual, superuser). It is **not wired in**: every service still uses `DATABASE_URL`. To use the roles, give each service its own `DATABASE_URL`.

`mentari_backend` and `mentari_alerts` have no SELECT on the collection tables (they read them through the Read API), and `mentari_alerts` no longer writes `field_points`; run `MODE=all` as the owner, not as these roles.

Migrate needs the table owner. Run it once with the owner role (any mode, `MIGRATE` unset), then start the services under their roles with `MIGRATE=false`.

## Tests

`go test ./...` needs no database: the remote `Jobs`, the service clients, the Read API and both internal APIs are tested with `httptest`. `TestBackendReadsOnlyThroughReadAPI` (internal/app) fails when SQL in `handlers`, `internal/datalog` or `internal/geofence` names a collection table; `TestAlertsReadOnlyThroughReadAPI` does the same for the alert code (`internal/notify`, `notify/store`, `zone`, `cap`, `alertapi`, and `ramus/assetrules.go`, `fencewatch.go`, `shipalerts.go`).

Golden test of 44 read routes, local (`MODE=all`) and through a collector (`MODE=backend`), on a disposable database whose name contains "golden":

```sh
GOLDEN_DATABASE_URL=postgres://postgres:postgres@localhost:5432/open_meteo_golden \
  go test -tags golden ./internal/app/ -run TestGolden
```

Responses are pinned in `internal/app/testdata/golden/*.golden` (fixtures in `fixtures.sql`); `-update` rewrites them from the current code. `TestPutCountriesRequestsIngest` (handlers) also runs when `JOBS_TEST_DATABASE_URL` points at a disposable database.

### RAMUS end-to-end

Two checks against the **real RAMUS API**; both use quota, so neither runs in `go test ./...`. Each needs a disposable database whose name contains `test` or `e2e` (they refuse others).

**Token.** Never commit it. In Claude Code type `! export RAMUS_API_TOKEN=...` (the `!` runs it in your shell, so it is not sent as a message), or put `RAMUS_API_TOKEN=...` in `.env` at the repo root (gitignored). Both checks read only that variable from `.env`; they never print it.

Ingest test (in-process: migrate, auth, usage, one asset, two syncs, readstore reads):

```sh
RAMUS_E2E_DATABASE_URL=postgres://postgres:postgres@localhost:5432/open_meteo_e2e \
  go test -tags ramus_e2e -run TestRamusE2E -v ./internal/ramus/
```

Optional: `RAMUS_E2E_ASSET_ID` (default: the first active asset), `RAMUS_E2E_BACKFILL_HOURS` (1). It truncates the `ramus_*` tables, skips when the remaining quota is below `RAMUS_QUOTA_RESERVE` + 30, and logs the requests both runs used. Fails with a hint if the asset has no data in the backfill window: pick another asset.

Split test (three processes on :18091 / :18092 / :14000, random `INTERNAL_TOKEN`, 1 h backfill, CAP / ship alerts / weather schedulers off):

```sh
E2E_DATABASE_URL=postgres://postgres:postgres@localhost:5432/open_meteo_e2e \
  RAMUS_ASSET_IDS=<id> scripts/e2e-split.sh
```

Needs `go`, `curl`, `jq`, `openssl`. Prints PASS/FAIL per check (health, collector 401 without token, `POST /ramus/sync`, run finished with status ok, `/ramus/assets` with a position, ingest webhook, `/geofences/status`, `/notifications/check`), exits 1 on any failure with the log tails; logs stay in the printed temp directory. Without `RAMUS_ASSET_IDS` every active asset is synced (more quota). The collector's own scheduler also runs 20 s after start, so the sync may answer 409 and the script waits for that run.

**Quota.** Each RAMUS request counts against the daily quota: the ingest test uses roughly 10–20 requests for one asset (catalog pages, usage, report-log pages); the split test about the same per asset plus one scheduled run.

## Deploy

The root `Dockerfile` builds one image: the Go server (every mode) plus the web client, built from `open-meteo-app` (git fetch of `CLIENT_REPO`@`CLIENT_REF`, private repo so a `CLIENT_GIT_TOKEN` is needed; or a local checkout via `--build-context`). Run it three times with `MODE=backend`, `MODE=collector` and `MODE=alerts`, one `DATABASE_URL`, and `COLLECTOR_URL` / `ALERTS_URL` pointing at the private hostnames. Only the backend gets a public domain. `MODE=all` (the default) still deploys as one service.

With `MODE=collector` / `MODE=alerts` and no `COLLECTOR_PORT` / `ALERTS_PORT`, the service listens on `PORT` when set (Railway injects it), else 8091 / 8092. `cmd/collector` and `cmd/alerts` do not set `MODE`, so locally they keep 8091 / 8092 even when `.env` sets `PORT`.

Railway: config-as-code per service in [`deploy/railway/`](../../deploy/railway/) (`backend.toml`, `collector.toml`, `alerts.toml`); variables per service, staging steps, the production cutover order, verification, rollback and the CLI commands are in [`deploy/railway/README.md`](../../deploy/railway/README.md).

## Known gaps in Phase 1

- **Other Open-Meteo / register fetches in the backend (read-only, nothing stored):** `/geocode`, `/point`, `/locations/{id}/current` (live, falls back to `weather_readings`) and `/alerts/feeds` (WMO register).
- **Port import writes a user table.** The collector's port import upserts port zones into `geofences`.
- **`cap.RequestIngest`** works in any mode, but when `CAP_INTERVAL_MINUTES` is 0 the scheduler never sets its context, so on-demand runs use a background context that shutdown does not cancel.
- **Internal auth is a shared token**, sent in clear over HTTP: fine on a private network; use TLS or mTLS if the services talk across hosts.
- **roles.sql not applied by any script.** Run it by hand, then give each service its own `DATABASE_URL` and `MIGRATE=false` (keep one owner-role process or deploy step migrating).
- **`DELETE /locations` relies on the FK cascade** to `weather_readings` and `collection_runs`, so it only works while the database is shared.
- **New tables are readable by every role** (default privileges grant SELECT): add a collection table to the `REVOKE` in roles.sql by hand.
- **Same repo and module.** Separate repo later.
- **The web client is built from another repo** (`open-meteo-app`, fetched at image build time): a client-only change does not trigger a deploy, and the build needs a GitHub token. The Dockerfile and Railway config now live in this repo ([`deploy/railway/`](../../deploy/railway/)); the cutover itself is still manual.

## Done when

From the design: _Mentari backend has no schedulers left and reads only through the Read API._

| Part | Status |
|---|---|
| Backend has no schedulers (`MODE=backend`) | Done |
| Collection and alert jobs run as their own processes | Done (`cmd/collector`, `cmd/alerts`) |
| Backend reaches jobs only through internal APIs | Done (remote `Jobs`, reverse proxy, including `POST /history`) |
| Backend reads collection data only through a Read API | Done (`GET /read/...`; guarded by `TestBackendReadsOnlyThroughReadAPI`) |
| Alert service reads collection data only through the collector | Done (`/read/weather/peaks`, `/read/assets/*`, `/read/ramus/assets/{id}/fixes`, `POST /field/series`; guarded by `TestAlertsReadOnlyThroughReadAPI`) |
| Backend and alerts DB roles without access to collection data | Script written (`REVOKE` on collection tables); usable with `MIGRATE=false` (applied by hand) |
| Internal API auth | Done (`INTERNAL_TOKEN`) |
| Separate deploy | Dockerfile + Railway config written (`deploy/railway/`); cutover not done |
| Separate repo | Not started |
| `RAMUS_RETENTION_DAYS` = 0 | Done |

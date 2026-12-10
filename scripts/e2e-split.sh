#!/usr/bin/env bash
# End-to-end check of the Phase 1 split against the real RAMUS API: builds the server once, starts
# collector (:18091), alerts (:18092) and backend (:14000) on a disposable database, runs one RAMUS
# sync through the backend and checks what the user-facing routes return.
#
#   RAMUS_API_TOKEN=... E2E_DATABASE_URL=postgres://postgres:postgres@localhost:5432/open_meteo_e2e \
#     [RAMUS_ASSET_IDS=123] scripts/e2e-split.sh
#
# RAMUS_API_TOKEN may also come from ./.env (only that variable is read). The database name must
# contain "test" or "e2e". Uses RAMUS quota: without RAMUS_ASSET_IDS every active asset is synced
# (1 h backfill each). Never prints the tokens.
set -euo pipefail

cd "$(dirname "$0")/.."
repo=$(pwd)

die() { echo "e2e-split: $*" >&2; exit 2; }

for cmd in go curl jq openssl; do
	command -v "$cmd" >/dev/null || die "$cmd is required"
done

if [[ -z "${RAMUS_API_TOKEN:-}" && -f .env ]]; then
	RAMUS_API_TOKEN=$(sed -n 's/^[[:space:]]*\(export[[:space:]]\{1,\}\)\{0,1\}RAMUS_API_TOKEN=//p' .env | tail -n 1 | sed "s/^[\"']//; s/[\"']\$//")
fi
[[ -n "${RAMUS_API_TOKEN:-}" ]] || die "RAMUS_API_TOKEN is not set (export it or put it in .env)"
[[ -n "${E2E_DATABASE_URL:-}" ]] || die "E2E_DATABASE_URL is not set (a disposable database whose name contains test or e2e)"

# postgres://user:pass@host:port/dbname[?params]: the database name must be given explicitly.
if [[ ${E2E_DATABASE_URL%%\?*} =~ ^postgres(ql)?://[^/]+/([^/]+)$ ]]; then
	db_name=${BASH_REMATCH[2]}
else
	die "E2E_DATABASE_URL must be postgres://.../<dbname> with an explicit database name"
fi
case "${db_name,,}" in
	*test* | *e2e*) ;;
	*) die "refusing database \"$db_name\": its name must contain test or e2e" ;;
esac
if [[ -z "${RAMUS_ASSET_IDS:-}" ]]; then
	echo "e2e-split: RAMUS_ASSET_IDS not set: every active asset is synced (more quota)" >&2
fi

COLLECTOR_PORT=18091
ALERTS_PORT=18092
BACKEND_PORT=14000
collector="http://localhost:$COLLECTOR_PORT"
alerts="http://localhost:$ALERTS_PORT"
backend="http://localhost:$BACKEND_PORT"

tmp=$(mktemp -d "${TMPDIR:-/tmp}/e2e-split.XXXXXX")
pids=()
failed=0

cleanup() {
	local pid
	for pid in "${pids[@]}"; do
		kill "$pid" 2>/dev/null || true
	done
	for pid in "${pids[@]}"; do
		wait "$pid" 2>/dev/null || true
	done
	rm -f "$tmp/server" "$tmp/auth.hdr"
	if [[ $failed -eq 0 ]]; then
		rm -rf "$tmp"
	else
		echo "logs kept in $tmp" >&2
	fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

INTERNAL_TOKEN=$(openssl rand -hex 32)
# Header file (mode 600) so the token never appears in a process list.
(umask 077 && printf 'Authorization: Bearer %s\n' "$INTERNAL_TOKEN" >"$tmp/auth.hdr")

echo "building server..."
go build -o "$tmp/server" .

# start NAME VAR=VALUE...: runs the server in $tmp (no repo .env is loaded) with the shared env.
start() {
	local name=$1
	shift
	(
		cd "$tmp"
		export DATABASE_URL="$E2E_DATABASE_URL" INTERNAL_TOKEN RAMUS_API_TOKEN
		export RAMUS_ASSET_IDS="${RAMUS_ASSET_IDS:-}" RAMUS_BACKFILL_HOURS=1 RAMUS_MAX_DAYS_PER_RUN=1
		export CAP_INTERVAL_MINUTES=0 SHIP_ALERTS_URL=""
		export COLLECT_INTERVAL_MINUTES=0 FIELD_COLLECT_INTERVAL_MINUTES=0 ASSET_WEATHER_INTERVAL_MINUTES=0
		export CLIENT_DIST="$tmp/no-client" TILE_CACHE_DIR="$tmp/tile-cache"
		export "$@"
		exec ./server
	) >"$tmp/$name.log" 2>&1 &
	pids+=($!)
}

pass() { printf 'PASS  %s\n' "$1"; }
fail() {
	printf 'FAIL  %s\n' "$1"
	failed=1
}
check() { # check NAME COMMAND...
	local name=$1
	shift
	if "$@"; then pass "$name"; else fail "$name"; fi
}

# status URL [curl args...]: the HTTP status code (000 when unreachable).
status() {
	local url=$1
	shift
	curl -s -o /dev/null -w '%{http_code}' --max-time 30 "$@" "$url" || true
}

wait_health() { # wait_health URL: up to 90 s
	local i
	for ((i = 0; i < 90; i++)); do
		[[ $(status "$1/health") == 200 ]] && return 0
		sleep 1
	done
	return 1
}

start collector MODE=collector COLLECTOR_PORT=$COLLECTOR_PORT ALERTS_URL="$alerts"
start alerts MODE=alerts ALERTS_PORT=$ALERTS_PORT COLLECTOR_URL="$collector"
start backend MODE=backend PORT=$BACKEND_PORT COLLECTOR_URL="$collector" ALERTS_URL="$alerts"

check "collector /health" wait_health "$collector"
check "alerts /health" wait_health "$alerts"
check "backend /health" wait_health "$backend"

if [[ $failed -eq 0 ]]; then
	check "collector rejects a request without INTERNAL_TOKEN (401)" test "$(status "$collector/status")" = 401
	check "collector accepts INTERNAL_TOKEN (200)" test "$(status "$collector/status" -H @"$tmp/auth.hdr")" = 200

	code=$(status "$backend/ramus/sync" -X POST)
	case $code in
		202) pass "POST /ramus/sync started a run (202)" ;;
		409) pass "POST /ramus/sync: a scheduled run is in progress (409), waiting for it" ;;
		*) fail "POST /ramus/sync answered $code (want 202 or 409)" ;;
	esac

	sleep 2
	done_sync=0
	for ((i = 0; i < 300; i++)); do
		body=$(curl -sf --max-time 30 "$backend/ramus/status" || true)
		if [[ -n $body ]] && jq -e '.running == false and (.runs | length) > 0 and .runs[0].finished_at != null' <<<"$body" >/dev/null; then
			done_sync=1
			break
		fi
		sleep 2
	done
	if [[ $done_sync -eq 1 ]]; then
		pass "RAMUS run finished (GET /ramus/status running=false)"
		run=$(jq -c '.runs[0] | {status, assets, rows_upserted, requests, error}' <<<"$body")
		echo "      latest run: $run"
		run_status=$(jq -r '.runs[0].status' <<<"$body")
		check "latest RAMUS run status ok (got $run_status)" test "$run_status" = ok
		echo "      quota: $(jq -c '.usage | if . == null then null else {remaining_quota, checkedAt} end' <<<"$body")"
	else
		fail "RAMUS run did not finish within 10 min"
	fi

	assets=$(curl -sf --max-time 60 "$backend/ramus/assets" || echo '[]')
	with_pos=$(jq '[.[] | select(.latitude != null and .longitude != null)] | length' <<<"$assets" 2>/dev/null || echo 0)
	echo "      /ramus/assets: $(jq length <<<"$assets" 2>/dev/null || echo 0) asset(s), $with_pos with a position"
	check "GET /ramus/assets has an asset with a position" test "$with_pos" -ge 1

	# The collector posts /events/ramus-ingested after each run; success is not logged on either
	# side, failures are ("[zones] ingest webhook ..." in the collector, "[zones] asset check
	# failed" in alerts). Give the background zone check a moment, then also post it directly.
	sleep 3
	check "collector webhook to alerts did not fail (collector log)" \
		bash -c '! grep -q "\[zones\] ingest webhook" "$1"' _ "$tmp/collector.log"
	check "alerts zone check after ingest did not fail (alerts log)" \
		bash -c '! grep -q "\[zones\] asset check failed" "$1"' _ "$tmp/alerts.log"
	check "alerts accepts POST /events/ramus-ingested (202)" \
		test "$(status "$alerts/events/ramus-ingested" -X POST -H @"$tmp/auth.hdr")" = 202

	check "GET /geofences/status (200)" test "$(status "$backend/geofences/status")" = 200
	check "POST /notifications/check (200)" test "$(status "$backend/notifications/check" -X POST)" = 200
fi

for name in collector alerts backend; do
	if grep -qE 'panic:|Failed to start server' "$tmp/$name.log"; then
		fail "$name log has a panic or startup failure"
	fi
done

if [[ $failed -ne 0 ]]; then
	for name in collector alerts backend; do
		echo "----- $name.log (last 40 lines) -----"
		tail -n 40 "$tmp/$name.log" | grep -v -F "$INTERNAL_TOKEN" | grep -v -F "$RAMUS_API_TOKEN" || true
	done
	echo "FAILED"
	exit 1
fi
echo "ALL PASSED"

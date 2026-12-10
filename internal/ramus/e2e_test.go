//go:build ramus_e2e

// End-to-end test of the RAMUS ingest against the real RAMUS API and a disposable database.
// It uses real quota (a few dozen requests), so it only runs with the ramus_e2e build tag:
//
//	RAMUS_API_TOKEN=... \
//	RAMUS_E2E_DATABASE_URL=postgres://postgres:postgres@localhost:5432/open_meteo_e2e \
//	  go test -tags ramus_e2e -run TestRamusE2E -v ./internal/ramus/
//
// Optional: RAMUS_E2E_ASSET_ID (asset to ingest; default the first active one),
// RAMUS_E2E_BACKFILL_HOURS (default 1). RAMUS_API_TOKEN may also come from the repo's .env.
// The database name must contain "test" or "e2e": the test truncates the ramus_* tables.
//
// External test package: handlers (Migrate) imports ramus.
package ramus_test

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/ramus"
	"openmeteo-server/internal/readstore"
)

// e2eToken is RAMUS_API_TOKEN from the environment, else from the repo root .env.
func e2eToken() string {
	if v := strings.TrimSpace(os.Getenv("RAMUS_API_TOKEN")); v != "" {
		return v
	}
	env, err := godotenv.Read(filepath.Join("..", "..", ".env"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(env["RAMUS_API_TOKEN"])
}

// idString is String(v) for an asset id (RAMUS may send numbers).
func idString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

// remainingQuota reads remaining_quota from GET /client/usage (NaN when missing).
func remainingQuota(ctx context.Context, t *testing.T, c *ramus.Client) float64 {
	t.Helper()
	u, err := c.Usage(ctx, "", "")
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	m, _ := u.(map[string]any)
	switch v := m["remaining_quota"].(type) {
	case float64:
		return v
	case string:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return math.NaN()
}

func TestRamusE2E(t *testing.T) {
	token := e2eToken()
	dsn := os.Getenv("RAMUS_E2E_DATABASE_URL")
	if token == "" || dsn == "" {
		t.Skip("RAMUS_API_TOKEN and RAMUS_E2E_DATABASE_URL must both be set")
	}
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("RAMUS_E2E_DATABASE_URL: %v", err)
	}
	if name := strings.ToLower(pc.ConnConfig.Database); !strings.Contains(name, "test") && !strings.Contains(name, "e2e") {
		t.Fatalf("refusing database %q: its name must contain \"test\" or \"e2e\" (the test truncates ramus tables)", pc.ConnConfig.Database)
	}
	backfill := 1.0
	if v := os.Getenv("RAMUS_E2E_BACKFILL_HOURS"); v != "" {
		if backfill, err = strconv.ParseFloat(v, 64); err != nil || backfill <= 0 {
			t.Fatalf("RAMUS_E2E_BACKFILL_HOURS: %q", v)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	db, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := handlers.Migrate(ctx, db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := db.Exec(ctx, `TRUNCATE ramus_assets, ramus_devices, ramus_readings, ramus_sync_state, ramus_runs`); err != nil {
		t.Fatal(err)
	}

	// Config: the environment, then the e2e overrides (token, one asset, short backfill).
	cfg := config.Load()
	defer func() { config.C = nil }()
	cfg.Ramus.Token = token
	cfg.Ramus.BackfillHours = backfill
	cfg.Ramus.MaxDaysPerRun = 1
	cfg.Ramus.RetentionDays = 0
	c := &ramus.Client{BaseURL: cfg.Ramus.APIURL, Token: token}
	startReq := ramus.RequestCount()
	t.Logf("RAMUS API %s, quota reserve %v", cfg.Ramus.APIURL, cfg.Ramus.QuotaReserve)

	// 1. Auth, quota, asset list.
	if _, err := c.Auth(ctx); err != nil {
		t.Fatalf("auth: %v", err)
	}
	quotaStart := remainingQuota(ctx, t, c)
	t.Logf("remaining quota at start: %v", quotaStart)
	if math.IsNaN(quotaStart) {
		t.Fatalf("usage reply has no numeric remaining_quota")
	}
	if quotaStart < cfg.Ramus.QuotaReserve+30 {
		t.Skipf("remaining quota %v < reserve %v + 30: not spending it on a test", quotaStart, cfg.Ramus.QuotaReserve)
	}
	assetID := strings.TrimSpace(os.Getenv("RAMUS_E2E_ASSET_ID"))
	if assetID == "" {
		active, err := c.Assets(ctx, "active")
		if err != nil {
			t.Fatalf("assets: %v", err)
		}
		if len(active) == 0 {
			t.Fatal("no active RAMUS asset: set RAMUS_E2E_ASSET_ID")
		}
		t.Logf("%d active asset(s)", len(active))
		m, _ := active[0].(map[string]any)
		assetID = idString(m["assetId"])
		if assetID == "" {
			t.Fatalf("first asset has no assetId")
		}
	}
	cfg.Ramus.AssetIDs = []string{assetID}
	t.Logf("asset %s, backfill %v h", assetID, backfill)

	// 2. First run (what POST /ramus/sync starts in the background: a forced run).
	r1 := ramus.Ingest(ctx, db, true)
	t.Logf("run 1: %+v", r1)
	if r1.Status != "ok" {
		t.Fatalf("run 1 status %q: %s %v", r1.Status, r1.Message, r1.Errors)
	}

	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	if n := count(`SELECT count(*)::int FROM ramus_assets`); n == 0 {
		t.Fatal("ramus_assets is empty")
	}
	rows1 := count(`SELECT count(*)::int FROM ramus_readings WHERE asset_id = $1`, assetID)
	t.Logf("readings after run 1: %d", rows1)
	if rows1 == 0 {
		t.Fatalf("no readings for asset %s in the last %v h (pick another with RAMUS_E2E_ASSET_ID or raise RAMUS_E2E_BACKFILL_HOURS)", assetID, backfill)
	}
	var status string
	var runErr *string
	if err := db.QueryRow(ctx, `SELECT status, error FROM ramus_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &runErr); err != nil {
		t.Fatal(err)
	}
	if status != "ok" || runErr != nil {
		t.Fatalf("latest ramus_runs: status %q, error %v", status, runErr)
	}
	var cursor *time.Time
	var lastStatus *string
	if err := db.QueryRow(ctx, `SELECT last_time, last_status FROM ramus_sync_state WHERE asset_id = $1`, assetID).Scan(&cursor, &lastStatus); err != nil {
		t.Fatalf("ramus_sync_state for %s: %v", assetID, err)
	}
	if cursor == nil || lastStatus == nil || *lastStatus != "ok" {
		t.Fatalf("sync state: cursor %v, status %v", cursor, lastStatus)
	}
	t.Logf("cursor %s", cursor.UTC().Format(time.RFC3339))

	// 3. Second run: picks up from the cursor (15 min overlap); upserts, never duplicates.
	r2 := ramus.Ingest(ctx, db, false)
	t.Logf("run 2: %+v", r2)
	if r2.Status != "ok" {
		t.Fatalf("run 2 status %q: %s %v", r2.Status, r2.Message, r2.Errors)
	}
	if dup := count(`SELECT count(*)::int FROM (SELECT 1 FROM ramus_readings GROUP BY asset_id, section, time HAVING count(*) > 1) d`); dup != 0 {
		t.Fatalf("%d duplicate (asset_id, section, time) key(s)", dup)
	}
	rows2 := count(`SELECT count(*)::int FROM ramus_readings WHERE asset_id = $1`, assetID)
	t.Logf("readings after run 2: %d", rows2)
	if rows2 < rows1 {
		t.Fatalf("readings dropped from %d to %d", rows1, rows2)
	}
	quotaEnd := remainingQuota(ctx, t, c)
	t.Logf("quota: %d request(s) by the two runs (run 1 %d, run 2 %d), %d by the whole test; remaining %v → %v",
		r1.Requests+r2.Requests, r1.Requests, r2.Requests, ramus.RequestCount()-startReq, quotaStart, quotaEnd)

	// 4. Read API queries (readstore, what GET /read/ramus/* serves) for the asset.
	store := readstore.New(db)
	now := time.Now()
	pos, err := store.RamusPositions(ctx, now)
	if err != nil {
		t.Fatalf("RamusPositions: %v", err)
	}
	var found readstore.Row
	for _, p := range pos {
		if idString(p["asset_id"]) == assetID {
			found = p
		}
	}
	if found == nil {
		t.Fatalf("RamusPositions: asset %s missing (%d rows)", assetID, len(pos))
	}
	if found["fixes"] == nil {
		t.Errorf("RamusPositions: asset %s has no GPS fix", assetID)
	}
	track, err := store.RamusTrack(ctx, assetID, now.Add(-time.Duration((backfill+1)*float64(time.Hour))), now)
	if err != nil {
		t.Fatalf("RamusTrack: %v", err)
	}
	t.Logf("track: %d point(s)", len(track))
	if len(track) == 0 {
		t.Errorf("RamusTrack: no GPS points for asset %s", assetID)
	}
	st, err := store.RamusStatus(ctx)
	if err != nil {
		t.Fatalf("RamusStatus: %v", err)
	}
	if len(st.Runs) < 2 {
		t.Errorf("RamusStatus: %d run(s), want 2", len(st.Runs))
	}
}

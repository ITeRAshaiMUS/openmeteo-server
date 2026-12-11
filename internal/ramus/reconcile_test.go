// Tests of the nightly reconcile and the positions it builds, against a real database and a fake
// RAMUS API. They run only with RAMUS_TEST_DATABASE_URL set (a disposable database).
package ramus_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/positions"
	"openmeteo-server/internal/ramus"
)

func reconcileDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("RAMUS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("RAMUS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pc.ConnConfig.Database, "test") && !strings.Contains(pc.ConnConfig.Database, "e2e") {
		t.Fatalf("refusing database %q: its name must contain \"test\" or \"e2e\"", pc.ConnConfig.Database)
	}
	db, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	for range 2 { // the migration must be repeatable
		if err := handlers.Migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	clean := func() {
		for _, table := range []string{"ramus_assets", "ramus_readings", "ramus_sync_state", "collection.positions", "collection.dead_letters"} {
			if _, err := db.Exec(ctx, `DELETE FROM `+table+` WHERE asset_id LIKE 'rec-%'`); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	return db
}

func count(t *testing.T, db *pgxpool.Pool, sql string) (n int) {
	t.Helper()
	if err := db.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReconcile(t *testing.T) {
	db := reconcileDB(t)
	ctx := context.Background()
	now := time.Now()
	var windows []string
	quota := 100000
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/client/usage" {
			json.NewEncoder(w).Encode(map[string]any{"remaining_quota": quota})
			return
		}
		q := r.URL.Query()
		windows = append(windows, q.Get("startAt")+"-"+q.Get("endAt"))
		start, _ := strconv.Atoi(q.Get("startAt"))
		json.NewEncoder(w).Encode(map[string]any{"count": 1, "limit": 100,
			"gps": map[string]any{strconv.Itoa(start + 3600): map[string]any{"latitude": -1.5, "longitude": 120.5, "speed": 3}}})
	}))
	defer srv.Close()
	config.C = &config.Config{Ramus: config.Ramus{APIURL: srv.URL, Token: "x", IntervalMinutes: 10, PageSize: 100,
		Resolution: "minute", Timezone: 7, QuotaReserve: 20, AssetIDs: []string{"rec-a"}, ReconcileDays: []int{1, 7}}}
	defer func() { config.C = nil }()

	if _, err := db.Exec(ctx, `INSERT INTO ramus_assets (asset_id, active) VALUES ('rec-a', true)`); err != nil {
		t.Fatal(err)
	}
	cursor := now.Truncate(time.Second).UTC()
	if _, err := db.Exec(ctx, `INSERT INTO ramus_sync_state (asset_id, last_time) VALUES ('rec-a', $1)`, cursor); err != nil {
		t.Fatal(err)
	}

	r, err := ramus.Reconcile(ctx, db, now)
	if err != nil || r.Windows != 2 || r.Rows != 2 || r.Skipped != "" {
		t.Fatalf("%+v %v", r, err)
	}
	day := ramus.DayStart(float64(now.Unix()), 7)
	for i, ago := range []int{1, 7} {
		from := int(day) - ago*86400
		if w := strconv.Itoa(from) + "-" + strconv.Itoa(from+86399); windows[i] != w {
			t.Errorf("window %d = %s, want %s", i, windows[i], w)
		}
	}
	if n := count(t, db, `SELECT count(*)::int FROM collection.positions WHERE asset_id = 'rec-a'`); n != 2 {
		t.Errorf("%d positions, want 2", n)
	}
	var after time.Time
	if err := db.QueryRow(ctx, `SELECT last_time FROM ramus_sync_state WHERE asset_id = 'rec-a'`).Scan(&after); err != nil || !after.Equal(cursor) {
		t.Errorf("cursor moved from %v to %v (%v)", cursor, after, err)
	}

	// Not enough quota for a day of normal ingest (144 + reserve 20): nothing is fetched.
	quota, windows = 150, nil
	if r, err := ramus.Reconcile(ctx, db, now); err != nil || r.Skipped == "" || len(windows) != 0 {
		t.Errorf("low quota: %+v %v, %d request(s)", r, err, len(windows))
	}
}

func TestRebuild(t *testing.T) {
	db := reconcileDB(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour)
	put := func(min int, section, data string) {
		t.Helper()
		if _, err := db.Exec(ctx, `INSERT INTO ramus_readings (asset_id, section, time, data) VALUES ('rec-b', $1, $2, $3::text::jsonb)`,
			section, start.Add(time.Duration(min)*time.Minute), data); err != nil {
			t.Fatal(err)
		}
	}
	gps := func(min int, lon string) { put(min, "gps", `{"latitude":-1,"longitude":`+lon+`,"speed":5}`) }
	gps(0, "120")
	gps(1, "120.001")
	gps(3, "121") // unreachable
	gps(4, "120.004")
	put(5, "gps", `{"speed":0}`)
	put(1, "rpm", `{"port":{"rpm":900}}`)
	put(1, "flowmeter", `{"portIn":{"volumeFlowrate":12.5}}`)
	put(2, "rpm", `{"port":{"rpm":1}}`) // no gps at this minute

	var snap [2]string
	for i := range snap {
		n, err := positions.Rebuild(ctx, db, "rec-b", start, start.Add(5*time.Minute))
		if err != nil || n != 4 {
			t.Fatalf("n = %d, %v", n, err)
		}
		if err := db.QueryRow(ctx, `SELECT json_agg(x ORDER BY ts)::text FROM (SELECT ts, lon, sog, rpm, fuel_rate, qc_flags FROM collection.positions WHERE asset_id = 'rec-b') x`).Scan(&snap[i]); err != nil {
			t.Fatal(err)
		}
	}
	if snap[0] != snap[1] {
		t.Errorf("a repeat changed the rows:\n%s\n%s", snap[0], snap[1])
	}
	if n := count(t, db, `SELECT count(*)::int FROM collection.positions WHERE asset_id = 'rec-b' AND qc_flags = 2 AND lon = 121`); n != 1 {
		t.Errorf("jump not flagged: %s", snap[0])
	}
	if n := count(t, db, `SELECT count(*)::int FROM collection.positions WHERE asset_id = 'rec-b' AND rpm = 900 AND fuel_rate = 12.5`); n != 1 {
		t.Errorf("rpm / fuel missing: %s", snap[0])
	}
	if n := count(t, db, `SELECT count(*)::int FROM collection.dead_letters WHERE asset_id = 'rec-b'`); n != 1 {
		t.Errorf("%d dead letters, want 1", n)
	}

	// Late data: the ship really was at 121 (two more fixes there, then nothing back at 120).
	if _, err := db.Exec(ctx, `UPDATE ramus_readings SET data = '{"latitude":-1,"longitude":121.001,"speed":5}' WHERE asset_id = 'rec-b' AND section = 'gps' AND time IN ($1, $2)`,
		start.Add(4*time.Minute), start.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := positions.Rebuild(ctx, db, "rec-b", start.Add(4*time.Minute), start.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Minutes 3-5 now agree, so 121 is accepted (minute 3 too) and the dead letter is gone.
	if n := count(t, db, `SELECT count(*)::int FROM collection.positions WHERE asset_id = 'rec-b' AND lon >= 121 AND qc_flags = 0`); n != 3 {
		t.Errorf("%d good points at 121, want 3", n)
	}
	if n := count(t, db, `SELECT count(*)::int FROM collection.dead_letters WHERE asset_id = 'rec-b'`); n != 0 {
		t.Errorf("%d dead letters, want 0", n)
	}
}

// Database tests of the routes and training points. They run only with VOYAGE_TEST_DATABASE_URL
// set (a disposable database).
package voyage_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/voyage"
)

var featT0 = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

func featuresDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("VOYAGE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("VOYAGE_TEST_DATABASE_URL not set")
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
	if err := handlers.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	clean := func() {
		for _, sql := range []string{
			`DELETE FROM collection.voyages WHERE asset_id LIKE 'feat-%'`, // and its points
			`DELETE FROM collection.port_calls WHERE asset_id LIKE 'feat-%'`,
			`DELETE FROM collection.positions WHERE asset_id LIKE 'feat-%'`,
			`DELETE FROM collection.routes WHERE from_key LIKE 'feat-%'`,
			`DELETE FROM asset_weather WHERE asset_id LIKE 'feat-%'`,
			`DELETE FROM collection.weather_snapshots WHERE valid_ts BETWEEN '2026-02-28' AND '2026-03-05'`,
		} {
			if _, err := db.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	voyage.FeaturesForgetFailures()
	return db
}

func featExec(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// addVoyage stores an arrived voyage, 2 hours east along the latitude lat at 10 kn, and its
// positions.
func addVoyage(t *testing.T, db *pgxpool.Pool, asset string, depart time.Time, lat, distance float64) (id int64) {
	t.Helper()
	ctx := context.Background()
	arrive := depart.Add(2 * time.Hour)
	call := func(key string, at time.Time) (call int64) {
		if err := db.QueryRow(ctx, `INSERT INTO collection.port_calls (asset_id, kind, port_key, lat, lon, entered_ts, arrived_ts)
			VALUES ($1, 'port', $2, 0, 120, $3, $3) RETURNING id`, asset, key, at).Scan(&call); err != nil {
			t.Fatal(err)
		}
		return call
	}
	from, to := call("feat-A", depart.Add(-time.Hour)), call("feat-B", arrive)
	if err := db.QueryRow(ctx, `INSERT INTO collection.voyages (asset_id, from_call_id, to_call_id, depart_ts, arrive_ts, distance_nm, status, usable)
		VALUES ($1, $2, $3, $4, $5, $6, 'arrived', true) RETURNING id`, asset, from, to, depart, arrive, distance).Scan(&id); err != nil {
		t.Fatal(err)
	}
	featExec(t, db, `INSERT INTO collection.positions (asset_id, ts, received_ts, lat, lon, sog, rpm)
		SELECT $1, $2::timestamptz + i * interval '1 minute', now(), $3, 120.1 + i / 360.0, 10, 900 FROM generate_series(0, 120) i`,
		asset, depart, lat)
	return id
}

func straightRoute(_ context.Context, from, to geo.XY, _ float64) (*eta.Plan, error) {
	return &eta.Plan{Path: []geo.XY{from, to}}, nil
}

func TestWriteVoyagePoints(t *testing.T) {
	db := featuresDB(t)
	ctx := context.Background()
	id := addVoyage(t, db, "feat-a", featT0, -1.25, 20)
	// 00:00 in knots; 01:00 only on the grid, in km/h; 02:00 nowhere (00:30 rounds to 01:00, 01:30 to 02:00).
	featExec(t, db, `INSERT INTO asset_weather (asset_id, time, latitude, longitude, wind_speed_10m, wind_direction_10m, wave_height)
		VALUES ('feat-a', $1, 0, 0, 12, 90, 1)`, featT0)
	for _, lat := range []float64{-1.5, -1} {
		for _, lon := range []float64{120, 120.5} {
			featExec(t, db, `INSERT INTO collection.weather_snapshots (lat, lon, valid_ts, fetched_ts, wind_speed, wind_dir, wind_gust)
				VALUES ($1, $2, $3, now(), 18.52, 270, 37.04)`, lat, lon, featT0.Add(time.Hour))
		}
	}
	// A grid row with nulls after one without: nothing may carry over.
	featExec(t, db, `INSERT INTO collection.weather_snapshots (lat, lon, valid_ts, fetched_ts, wave_height, wave_dir)
		VALUES (-1.5, 120, $1, now(), 2, 270)`, featT0.Add(2*time.Hour))

	arrive := featT0.Add(2 * time.Hour)
	v := voyage.Voyage{ID: id, AssetID: "feat-a", From: voyage.Call{PortKey: "feat-A"}, To: &voyage.Call{PortKey: "feat-B"}, Depart: featT0, Arrive: &arrive}
	write := func() {
		t.Helper()
		if err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return voyage.FeaturesWrite(ctx, tx, v, v.Depart, *v.Arrive) }); err != nil {
			t.Fatal(err)
		}
	}
	// point is the row at a minute: distance, time to go, and the features as text.
	point := func(min int) (dist *float64, toGo float64, f map[string]any) {
		t.Helper()
		if err := db.QueryRow(ctx, `SELECT dist_to_go_nm, time_to_go_min, features FROM collection.voyage_points WHERE voyage_id = $1 AND ts = $2`,
			id, featT0.Add(time.Duration(min)*time.Minute)).Scan(&dist, &toGo, &f); err != nil {
			t.Fatal(err)
		}
		return
	}
	for range 2 { // a repeat replaces the rows
		write()
	}
	var n int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM collection.voyage_points WHERE voyage_id = $1`, id).Scan(&n); err != nil || n != 121 {
		t.Fatalf("%d points (%v), want 121", n, err)
	}
	dist, toGo, f := point(20)
	if dist != nil || toGo != 100 {
		t.Errorf("dist %v, time to go %v", dist, toGo)
	}
	want := map[string]any{"sog": 10.0, "sog_15": 10.0, "sog_60": 10.0, "rpm": 900.0, "wind_kn": 12.0, "wave_m": 1.0,
		"gust_kn": nil, "wave_head_m": nil, "hour_local": 8.0, "asset_id": "feat-a", "route": "feat-A>feat-B"}
	check := func(f, want map[string]any) {
		t.Helper()
		for k, v := range want {
			if got, ok := f[k]; !ok || fmt.Sprint(got) != fmt.Sprint(v) {
				t.Errorf("%s = %v, want %v", k, f[k], v)
			}
		}
		if len(f) != 13 {
			t.Errorf("%d keys: %v", len(f), f)
		}
	}
	check(f, want)
	if h, ok := f["wind_head_kn"].(float64); !ok || math.Abs(h-12) > 0.01 {
		t.Errorf("head wind %v, want 12", f["wind_head_kn"])
	}
	_, _, f = point(60)
	check(f, map[string]any{"wind_kn": 10.0, "gust_kn": 20.0, "wave_m": nil})
	if h, ok := f["wind_head_kn"].(float64); !ok || math.Abs(h+10) > 0.01 {
		t.Errorf("tail wind %v, want -10", f["wind_head_kn"])
	}
	_, _, f = point(119)
	check(f, map[string]any{"wind_kn": nil, "gust_kn": nil, "wave_m": 2.0})

	// Unknown departure port, and a route that would be wrong to use.
	featExec(t, db, `INSERT INTO collection.routes (from_key, to_key, points, length_nm, source) VALUES ('feat-A', 'feat-B', '[[120.1,-1.25],[120.4333333,-1.25]]', 20, 'router')`)
	write()
	if dist, _, _ := point(60); dist == nil || math.Abs(*dist-10) > 0.1 {
		t.Errorf("distance half way: %v, want 10", dist)
	}
	v.From.PortKey = ""
	write()
	dist, _, f = point(60)
	if dist != nil || f["route"] != nil {
		t.Errorf("unknown port: dist %v, route %v", dist, f["route"])
	}

	v.To = nil
	if err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return voyage.FeaturesWrite(ctx, tx, v, v.Depart, arrive) }); err == nil {
		t.Error("a voyage without arrival was written")
	}
}

func TestPlanRoutes(t *testing.T) {
	db := featuresDB(t)
	ctx := context.Background()
	first := addVoyage(t, db, "feat-a", featT0, -1.25, 20)
	plan := func(want int) {
		t.Helper()
		if n, err := voyage.PlanRoutes(ctx, db, 2); err != nil || n != want {
			t.Fatalf("PlanRoutes = %d, %v, want %d", n, err, want)
		}
	}
	route := func() (source string, lat float64) {
		t.Helper()
		if err := db.QueryRow(ctx, `SELECT source, (points->0->>1)::float8 FROM collection.routes WHERE from_key = 'feat-A' AND to_key = 'feat-B'`).Scan(&source, &lat); err != nil {
			t.Fatal(err)
		}
		return
	}

	calls := 0
	restore := voyage.FeaturesSetRouter(func(ctx context.Context, from, to geo.XY, d float64) (*eta.Plan, error) {
		if calls++; calls == 1 {
			return nil, errors.New("no way through")
		}
		return straightRoute(ctx, from, to, d)
	})
	defer restore()
	plan(0)
	plan(0) // waits a day
	if calls != 1 {
		t.Fatalf("%d calls, want 1", calls)
	}
	voyage.FeaturesForgetFailures()
	plan(1)
	plan(0)
	if calls != 2 {
		t.Fatalf("%d calls, want 2", calls)
	}
	if s, lat := route(); s != "router" || lat != -1.25 {
		t.Errorf("route: %s %v", s, lat)
	}
	var n int
	if err := db.QueryRow(ctx, `SELECT count(dist_to_go_nm) FROM collection.voyage_points WHERE voyage_id = $1`, first).Scan(&n); err != nil || n != 121 {
		t.Errorf("%d points with a distance (%v), want 121", n, err)
	}

	// Five voyages: the track of the one of median length, at -1.23, replaces it.
	for i, d := range []float64{50, 30, 25, 10} {
		addVoyage(t, db, fmt.Sprintf("feat-%d", i), featT0.Add(time.Duration(i+1)*time.Hour), -1.21-0.01*float64(i), d)
	}
	plan(1)
	plan(0)
	if calls != 2 {
		t.Errorf("the router was asked again")
	}
	if s, lat := route(); s != "track" || lat != -1.23 {
		t.Errorf("route: %s %v", s, lat)
	}
	if err := db.QueryRow(ctx, `SELECT count(DISTINCT voyage_id) FROM collection.voyage_points WHERE features->>'route' = 'feat-A>feat-B' AND dist_to_go_nm IS NOT NULL`).Scan(&n); err != nil || n != 5 {
		t.Errorf("%d voyages with points (%v), want 5", n, err)
	}
}

func TestPlanRoutesSkips(t *testing.T) {
	db := featuresDB(t)
	addVoyage(t, db, "feat-a", featT0, -1.25, 20)
	defer voyage.FeaturesSetRouter(func(context.Context, geo.XY, geo.XY, float64) (*eta.Plan, error) {
		t.Error("the router was asked")
		return nil, errors.New("no")
	})()
	for _, sql := range []string{
		`UPDATE collection.voyages SET usable = false WHERE asset_id = 'feat-a'`,
		`UPDATE collection.voyages SET usable = true, status = 'underway' WHERE asset_id = 'feat-a'`,
		`UPDATE collection.voyages SET status = 'arrived' WHERE asset_id = 'feat-a'`,
	} {
		featExec(t, db, sql)
		if strings.Contains(sql, "'arrived'") { // only the port is missing now
			featExec(t, db, `UPDATE collection.port_calls SET port_key = NULL WHERE asset_id = 'feat-a' AND port_key = 'feat-B'`)
		}
		if n, err := voyage.PlanRoutes(context.Background(), db, 2); n != 0 || err != nil {
			t.Errorf("%s: %d, %v", sql, n, err)
		}
	}
	// Nothing is done past the limit.
	featExec(t, db, `UPDATE collection.port_calls SET port_key = 'feat-B' WHERE asset_id = 'feat-a' AND port_key IS NULL`)
	if n, err := voyage.PlanRoutes(context.Background(), db, 0); n != 0 || err != nil {
		t.Errorf("limit 0: %d, %v", n, err)
	}
}

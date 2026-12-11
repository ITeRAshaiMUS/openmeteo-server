// Database tests of training, predicting and scoring. They run only with VOYAGE_TEST_DATABASE_URL
// set (a disposable database: Rebuild replaces the whole eta_speeds and port_waits tables).
package etalearn_test

import (
	"context"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/etalearn"
)

var dbT0 = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

func testDB(t *testing.T) *pgxpool.Pool {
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
			`DELETE FROM collection.voyages WHERE asset_id LIKE 'etl-%'`, // and its points and predictions
			`DELETE FROM collection.port_calls WHERE asset_id LIKE 'etl-%'`,
			`DELETE FROM collection.positions WHERE asset_id LIKE 'etl-%'`,
			`DELETE FROM collection.routes WHERE from_key LIKE 'etl-%'`,
			`DELETE FROM collection.voyage_plans WHERE asset_id LIKE 'etl-%'`,
			`DELETE FROM collection.vessel_links WHERE asset_id LIKE 'etl-%'`,
			`DELETE FROM collection.ais_vessels WHERE mmsi BETWEEN 999000000 AND 999000099`,
		} {
			if _, err := db.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	return db
}

func exec(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func addCall(t *testing.T, db *pgxpool.Pool, asset, key string, lon float64, arrived time.Time, berthed *time.Time) (id int64) {
	t.Helper()
	if err := db.QueryRow(context.Background(),
		`INSERT INTO collection.port_calls (asset_id, kind, port_key, lat, lon, entered_ts, arrived_ts, berthed_ts, departed_ts)
		 VALUES ($1, 'port', $2, 0, $3, $4, $4, $5, $4::timestamptz + interval '1 day') RETURNING id`,
		asset, key, lon, arrived, berthed).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// addPastVoyage is an arrived voyage etl-A > etl-B at 10 kn along the 60 nm route, points every 10
// minutes, and a berth an hour after arriving.
func addPastVoyage(t *testing.T, db *pgxpool.Pool, asset string, depart time.Time) {
	t.Helper()
	arrive := depart.Add(6 * time.Hour)
	berth := arrive.Add(time.Hour)
	from := addCall(t, db, asset, "etl-A", 120, depart.Add(-12*time.Hour), nil)
	to := addCall(t, db, asset, "etl-B", 121, arrive, &berth)
	var id int64
	if err := db.QueryRow(context.Background(),
		`INSERT INTO collection.voyages (asset_id, from_call_id, to_call_id, depart_ts, arrive_ts, distance_nm, status, usable)
		 VALUES ($1, $2, $3, $4, $5, 60, 'arrived', true) RETURNING id`, asset, from, to, depart, arrive).Scan(&id); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO collection.voyage_points (voyage_id, ts, dist_to_go_nm, time_to_go_min, features)
		SELECT $1, $2::timestamptz + i * interval '10 minutes', 60 - i * 10 / 6.0, 360 - i * 10,
		       jsonb_build_object('route', 'etl-A>etl-B', 'sog', 10, 'asset_id', $3::text)
		FROM generate_series(0, 36) i`, id, depart, asset)
}

// addUnderway is a voyage of asset from etl-A started at depart, with an hour of positions east
// along the route at 10 kn.
func addUnderway(t *testing.T, db *pgxpool.Pool, asset string, depart time.Time) (voyageID int64) {
	t.Helper()
	from := addCall(t, db, asset, "etl-A", 120, depart.Add(-12*time.Hour), nil)
	if err := db.QueryRow(context.Background(),
		`INSERT INTO collection.voyages (asset_id, from_call_id, depart_ts, status)
		 VALUES ($1, $2, $3, 'underway') RETURNING id`, asset, from, depart).Scan(&voyageID); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO collection.positions (asset_id, ts, received_ts, lat, lon, sog)
		SELECT $1, $2::timestamptz + i * interval '1 minute', now(), 0, 120 + i / 360.0, 10 FROM generate_series(0, 60) i`,
		asset, depart)
	return voyageID
}

func arrive(t *testing.T, db *pgxpool.Pool, voyageID int64, asset, key string, at time.Time) {
	t.Helper()
	call := addCall(t, db, asset, key, 121, at, nil)
	exec(t, db, `UPDATE collection.voyages SET to_call_id = $2, arrive_ts = $3, status = 'arrived' WHERE id = $1`,
		voyageID, call, at)
}

type predRow struct {
	model       string
	eta         time.Time
	dist, speed *float64
	wait        *float64
	actual      *time.Time
	errMin      *float64
}

func predictions(t *testing.T, db *pgxpool.Pool, voyageID int64) map[string]predRow {
	t.Helper()
	rows, err := db.Query(context.Background(),
		`SELECT model, eta_ts, dist_to_go_nm::float8, speed_kn::float8, wait_min::float8, actual_ts, error_min::float8
		 FROM collection.eta_predictions WHERE voyage_id = $1`, voyageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]predRow{}
	for rows.Next() {
		var r predRow
		if err := rows.Scan(&r.model, &r.eta, &r.dist, &r.speed, &r.wait, &r.actual, &r.errMin); err != nil {
			t.Fatal(err)
		}
		if _, dup := out[r.model]; dup {
			t.Errorf("two %s predictions", r.model)
		}
		out[r.model] = r
	}
	return out
}

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestRebuildPredictScore(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	exec(t, db, `INSERT INTO collection.routes (from_key, to_key, points, length_nm, source)
		VALUES ('etl-A', 'etl-B', '[[120, 0], [121, 0]]', 60, 'track')`)
	for i := range 3 {
		addPastVoyage(t, db, "etl-a", dbT0.AddDate(0, 0, -10+3*i))
	}

	// Training.
	vs, err := etalearn.LoadTraining(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	mine := 0
	for _, v := range vs {
		if v.AssetID != "etl-a" {
			continue
		}
		mine++
		if v.Route != "etl-A>etl-B" || v.ToPortKey != "etl-B" || len(v.Points) != 37 || len(v.SOG) != 37 ||
			len(v.SOG60) != 37 || len(v.TimeToGoMin) != 37 || *v.SOG[0] != 10 || v.SOG60[0] != nil || v.TimeToGoMin[0] != 360 {
			t.Errorf("training voyage = %+v", v)
		}
	}
	if mine != 3 {
		t.Fatalf("training voyages = %d, want 3", mine)
	}
	speeds, waits, err := etalearn.Rebuild(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if speeds == 0 || waits == 0 {
		t.Fatalf("rebuild: %d speeds, %d waits", speeds, waits)
	}
	tables, err := etalearn.LoadTables(ctx, db, "etl-A>etl-B", "etl-a", "etl-B")
	if err != nil {
		t.Fatal(err)
	}
	var routeVessel *etalearn.SpeedRow
	for i, r := range tables.Speeds {
		if r.Route == "etl-A>etl-B" && r.AssetID == "etl-a" && r.WaveBin == etalearn.AnyBin {
			routeVessel = &tables.Speeds[i]
		}
	}
	if routeVessel == nil || !near(routeVessel.MedianKn, 10, 0.01) || routeVessel.Voyages != 3 || routeVessel.Samples != 36 {
		t.Errorf("route-vessel speed = %+v", routeVessel)
	}
	if len(tables.Waits) != 2 || tables.Waits[0].MedianMin != 60 || tables.Waits[0].Samples != 3 {
		t.Errorf("waits = %+v", tables.Waits)
	}

	// Predicting: etl-a is planned to etl-B and linked to AIS; etl-b is planned to etl-B but will
	// stop at etl-C; etl-c has no plan.
	depart := dbT0
	va := addUnderway(t, db, "etl-a", depart)
	vb := addUnderway(t, db, "etl-b", depart)
	vc := addUnderway(t, db, "etl-c", depart)
	for _, a := range []string{"etl-a", "etl-b"} {
		exec(t, db, `INSERT INTO collection.voyage_plans (asset_id, to_port_key, to_name, to_lat, to_lon, created_at)
			VALUES ($1, 'etl-B', 'B', 0, 121, $2)`, a, depart.Add(-2*time.Hour))
	}
	runTS := depart.Add(time.Hour)
	reported := runTS.Add(5 * time.Hour).UTC()
	exec(t, db, `INSERT INTO collection.vessel_links (asset_id, mmsi) VALUES ('etl-a', 999000001)`)
	exec(t, db, `INSERT INTO collection.ais_vessels (mmsi, reported_eta, destination) VALUES (999000001, $1, 'B')`,
		reported.Format("01-02 15:04"))

	n, err := etalearn.RunOnce(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Errorf("predictions written = %d, want 5", n)
	}
	pa := predictions(t, db, va)
	base, learned, ais := pa[etalearn.ModelBaseline], pa[etalearn.ModelLearned], pa[etalearn.ModelAIS]
	if base.dist == nil || !near(*base.dist, 50, 0.5) || base.speed == nil || *base.speed != 10 ||
		!near(base.eta.Sub(runTS).Hours(), 5, 0.05) {
		t.Errorf("baseline = %+v", base)
	}
	if learned.speed == nil || !near(*learned.speed, 10, 0.01) || learned.wait == nil || *learned.wait != 60 ||
		!near(learned.eta.Sub(runTS).Hours(), 5, 0.05) {
		t.Errorf("learned = %+v", learned)
	}
	if !ais.eta.Equal(reported) || ais.speed != nil {
		t.Errorf("ais = %+v", ais)
	}
	if len(predictions(t, db, vc)) != 0 {
		t.Error("a voyage without a plan must not be predicted")
	}
	if n, err := etalearn.RunOnce(ctx, db); err != nil || n != 0 {
		t.Errorf("second run within 30 minutes wrote %d (%v)", n, err)
	}

	// Scoring: etl-a arrives at the plan's port, etl-b elsewhere.
	arrivedAt := runTS.Add(5*time.Hour + 30*time.Minute)
	arrive(t, db, va, "etl-a", "etl-B", arrivedAt)
	arrive(t, db, vb, "etl-b", "etl-C", arrivedAt)
	scored, err := etalearn.Score(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if scored != 3 {
		t.Errorf("scored = %d, want 3", scored)
	}
	pa = predictions(t, db, va)
	for m, r := range pa {
		want := r.eta.Sub(arrivedAt).Minutes()
		if r.actual == nil || !r.actual.Equal(arrivedAt) || r.errMin == nil || !near(*r.errMin, want, 0.01) {
			t.Errorf("%s scored = %+v", m, r)
		}
	}
	if pb := predictions(t, db, vb); len(pb) != 0 {
		t.Errorf("predictions of a voyage that went elsewhere: %+v", pb)
	}
	closed := map[string]*time.Time{}
	rows, err := db.Query(ctx, `SELECT asset_id, closed_at FROM collection.voyage_plans WHERE asset_id LIKE 'etl-%'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var a string
		var c *time.Time
		if err := rows.Scan(&a, &c); err != nil {
			t.Fatal(err)
		}
		closed[a] = c
	}
	if c := closed["etl-a"]; c == nil || !c.Equal(arrivedAt) {
		t.Errorf("etl-a plan closed_at = %v, want %v", c, arrivedAt)
	}
	if c := closed["etl-b"]; c != nil {
		t.Errorf("etl-b plan closed at %v, but it never reached etl-B", c)
	}
}

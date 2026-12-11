package readstore_test

// The learned-ETA, accuracy and voyage plan SQL on a real database. Opt-in, like
// internal/voyage: VOYAGE_TEST_DATABASE_URL=<a database whose name contains "test">.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/readstore"
)

func etaTestDB(t *testing.T) *pgxpool.Pool {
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
			`DELETE FROM collection.voyages WHERE asset_id LIKE 'rsl-%'`, // and its predictions
			`DELETE FROM collection.port_calls WHERE asset_id LIKE 'rsl-%'`,
			`DELETE FROM collection.voyage_plans WHERE asset_id LIKE 'rsl-%'`,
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

func TestEtaAccuracyAndLearnedDB(t *testing.T) {
	db := etaTestDB(t)
	ctx := context.Background()
	s := readstore.New(db)
	t0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	arrive := t0.Add(30 * time.Hour)
	var from, to, voyageID int64
	if err := db.QueryRow(ctx, `INSERT INTO collection.port_calls (asset_id, kind, port_key, port_name, lat, lon, entered_ts, arrived_ts, departed_ts)
		VALUES ('rsl-a', 'port', 'rsl-A', 'A', 0, 0, $1, $1, $1) RETURNING id`, t0).Scan(&from); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO collection.port_calls (asset_id, kind, port_key, port_name, lat, lon, entered_ts, arrived_ts)
		VALUES ('rsl-a', 'port', 'rsl-B', 'B', 1, 1, $1, $1) RETURNING id`, arrive).Scan(&to); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO collection.voyages (asset_id, from_call_id, to_call_id, depart_ts, arrive_ts, status)
		VALUES ('rsl-a', $1, $2, $3, $4, 'arrived') RETURNING id`, from, to, t0, arrive).Scan(&voyageID); err != nil {
		t.Fatal(err)
	}
	// Run 2 h before arrival, 30 min late; 12 h before, 60 min early; 28 h before, 10 min late;
	// one not scored.
	for _, p := range []struct {
		before, errMin float64
		scored         bool
	}{{2, 30, true}, {12, -60, true}, {28, 10, true}, {1, 0, false}} {
		run := arrive.Add(-time.Duration(p.before * float64(time.Hour)))
		etaTs := arrive.Add(time.Duration(p.errMin * float64(time.Minute)))
		var actual *time.Time
		if p.scored {
			actual = &arrive
		}
		if _, err := db.Exec(ctx, `INSERT INTO collection.eta_predictions (asset_id, voyage_id, run_ts, model, eta_ts, actual_ts)
			VALUES ('rsl-a', $1, $2, 'learned-v1', $3, $4)`, voyageID, run, etaTs, actual); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.EtaAccuracy(ctx, "rsl-A>rsl-B", "rsl-a", time.Time{})
	if err != nil || len(got) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	a := got[0]
	if a.Model != "learned-v1" || a.Count != 3 || a.MAEMin != 33.3 || a.MedianAbsMin != 30 || a.BiasMin != -6.7 ||
		a.ByHorizon[0].Count != 1 || *a.ByHorizon[0].MAEMin != 30 || a.ByHorizon[1].Count != 1 || *a.ByHorizon[1].MAEMin != 60 ||
		a.ByHorizon[2].Count != 1 || *a.ByHorizon[2].MAEMin != 10 {
		t.Fatalf("%+v", a)
	}
	if got, err := s.EtaAccuracy(ctx, "rsl-B>rsl-A", "", time.Time{}); err != nil || len(got) != 0 {
		t.Fatalf("other route: %+v %v", got, err)
	}
	if got, err := s.EtaAccuracy(ctx, "", "rsl-a", arrive.Add(-5*time.Hour)); err != nil || len(got) != 1 || got[0].Count != 1 {
		t.Fatalf("since: %+v %v", got, err)
	}

	l, err := s.EtaLearned(ctx, "rsl-a", 0, 0)
	if err != nil || l == nil || l.Underway != nil || l.Speeds == nil || l.Waits == nil {
		t.Fatalf("learned: %+v %v", l, err)
	}
}

func TestVoyagePlansDB(t *testing.T) {
	db := etaTestDB(t)
	ctx := context.Background()
	key, draft := "rsl-B", 6.5
	depart := time.Date(2026, 3, 2, 1, 0, 0, 0, time.UTC)
	p1, err := readstore.CreateVoyagePlan(ctx, db, readstore.NewVoyagePlan{AssetID: "rsl-a", ToPortKey: &key, ToLat: 1, ToLon: 2, PlannedDepart: &depart, DraftM: &draft})
	if err != nil || p1.ClosedAt != nil || *p1.ToPortKey != key || *p1.DraftM != 6.5 || *p1.PlannedDepartTs != "2026-03-02T01:00:00.000Z" {
		t.Fatalf("create: %+v %v", p1, err)
	}
	p2, err := readstore.CreateVoyagePlan(ctx, db, readstore.NewVoyagePlan{AssetID: "rsl-a", ToLat: 3, ToLon: 4})
	if err != nil || p2.ToPortKey != nil {
		t.Fatalf("second: %+v %v", p2, err)
	}
	open, err := readstore.VoyagePlans(ctx, db, "rsl-a", true)
	if err != nil || len(open) != 1 || open[0].ID != p2.ID {
		t.Fatalf("open: %+v %v", open, err)
	}
	all, err := readstore.VoyagePlans(ctx, db, "rsl-a", false)
	if err != nil || len(all) != 2 || all[1].ID != p1.ID || all[1].ClosedAt == nil {
		t.Fatalf("all: %+v %v", all, err)
	}
	c, err := readstore.CloseVoyagePlan(ctx, db, p2.ID)
	if err != nil || c == nil || c.ClosedAt == nil {
		t.Fatalf("close: %+v %v", c, err)
	}
	if c, err := readstore.CloseVoyagePlan(ctx, db, -1); err != nil || c != nil {
		t.Fatalf("unknown: %+v %v", c, err)
	}
}

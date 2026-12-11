package notify_test

// CheckVoyages against a real PostgreSQL. Runs only with NOTIFY_TEST_DATABASE_URL set (a
// disposable database: it truncates tables).

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/alertsrc"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/notify"
	"openmeteo-server/internal/readstore"
)

// noEvents is an older collector, without the voyage events route.
type noEvents struct{ readstore.AlertReader }

func (noEvents) VoyageEvents(context.Context, time.Time) ([]readstore.VoyageEvent, error) {
	return nil, errors.New("HTTP 404")
}

func TestCheckVoyages(t *testing.T) {
	dsn := os.Getenv("NOTIFY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("NOTIFY_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := handlers.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	count := func(sql string) (n int) {
		t.Helper()
		if err := db.QueryRow(ctx, sql).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec(`TRUNCATE notifications, alert_rules, notify_seen, geofences, locations, ramus_assets, collection.port_calls,
		collection.voyages, collection.voyage_points, collection.voyage_events RESTART IDENTITY CASCADE`)
	old := config.C
	config.C = &config.Config{Ramus: config.Ramus{Timezone: 7}}
	defer func() { config.C = old }()

	now := time.Now().UTC().Truncate(time.Minute)
	arrive, depart := now.Add(-time.Hour), now.Add(-13*time.Hour)
	exec(`INSERT INTO ramus_assets (asset_id, name, active) VALUES ('v1', 'KM Voyage', true)`)
	exec(`INSERT INTO collection.port_calls (id, asset_id, kind, port_key, port_name, lat, lon, entered_ts, arrived_ts) OVERRIDING SYSTEM VALUE VALUES
		(1, 'v1', 'port', 'k1', 'Balikpapan', -1.2, 116.8, $1, $1), (2, 'v1', 'unknown', NULL, NULL, -0.5, 117.1, $2, $2)`, depart.Add(-time.Hour), arrive)
	exec(`INSERT INTO collection.voyages (id, asset_id, from_call_id, to_call_id, depart_ts, arrive_ts, distance_nm, status) OVERRIDING SYSTEM VALUE VALUES
		(1, 'v1', 1, 2, $1, $2, 85.2, 'arrived')`, depart, arrive)
	exec(`INSERT INTO collection.voyage_events (kind, asset_id, voyage_id, ts) VALUES
		('departed', 'v1', 1, $1), ('gap', 'v1', 1, $2), ('arrived', 'v1', 1, $3)`, depart, depart.Add(time.Hour), arrive)
	// Too old to announce.
	exec(`INSERT INTO collection.voyages (id, asset_id, from_call_id, depart_ts, status) OVERRIDING SYSTEM VALUE VALUES (2, 'v1', 2, $1, 'underway')`, now.Add(-25*time.Hour))
	exec(`INSERT INTO collection.voyage_events (kind, asset_id, voyage_id, ts) VALUES ('departed', 'v1', 2, $1)`, now.Add(-25*time.Hour))

	// A failed insert must not leave the event marked as announced.
	exec(`ALTER TABLE notifications ADD CONSTRAINT no_voyages CHECK (kind NOT LIKE 'voyage-%')`)
	dropped := false
	drop := func() {
		if !dropped {
			dropped = true
			exec(`ALTER TABLE notifications DROP CONSTRAINT no_voyages`)
		}
	}
	defer drop()
	if n, err := notify.CheckVoyages(ctx, db); err == nil || n != 0 {
		t.Fatalf("failing insert: %d %v", n, err)
	}
	if n := count(`SELECT count(*) FROM notify_seen`); n != 0 {
		t.Fatalf("%d events lost", n)
	}
	// ...and must not stop the rest of CheckAll.
	if n, err := notify.CheckAll(ctx, db); err != nil || n != 0 {
		t.Fatalf("CheckAll with failing voyages: %d %v", n, err)
	}
	drop()

	// Concurrent checks announce each event once.
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := notify.CheckVoyages(ctx, db)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	if n := count(`SELECT count(*) FROM notifications`); total != 2 || n != 2 {
		t.Fatalf("announced %d, stored %d, want 2", total, n)
	}
	if n, err := notify.CheckVoyages(ctx, db); err != nil || n != 0 {
		t.Fatalf("again: %d %v", n, err)
	}
	var title, body string
	var lat, lon float64
	if err := db.QueryRow(ctx, `SELECT title, body, lat, lon FROM notifications WHERE kind = 'voyage-arrived'`).Scan(&title, &body, &lat, &lon); err != nil {
		t.Fatal(err)
	}
	wantBody := "Arrived at " + arrive.Add(7*time.Hour).Format("2006-01-02 15:04") + " (UTC+7) · from Balikpapan · 12 h 0 min · 85.2 nm"
	if title != "KM Voyage arrived at an unknown place" || body != wantBody || lat != -0.5 || lon != 117.1 {
		t.Fatalf("arrived: %q %q %v %v", title, body, lat, lon)
	}
	if err := db.QueryRow(ctx, `SELECT title, lat FROM notifications WHERE kind = 'voyage-departed'`).Scan(&title, &lat); err != nil {
		t.Fatal(err)
	}
	if title != "KM Voyage departed from Balikpapan" || lat != -1.2 {
		t.Fatalf("departed: %q %v", title, lat)
	}

	// CheckAll is the fallback poll, and survives a collector without the route.
	exec(`DELETE FROM notify_seen`)
	alertsrc.Set(noEvents{readstore.New(db)})
	n, err := notify.CheckAll(ctx, db)
	alertsrc.Set(nil)
	if err != nil || n != 0 {
		t.Fatalf("old collector: %d %v", n, err)
	}
	if n, err := notify.CheckAll(ctx, db); err != nil || n != 2 {
		t.Fatalf("fallback poll: %d %v", n, err)
	}
	exec(`TRUNCATE collection.voyages, collection.port_calls CASCADE`)
}

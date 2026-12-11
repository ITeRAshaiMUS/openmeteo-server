package app

// Parity of the alert service's reads: readstore.Store (MODE=all) and the collector's Read API
// through svcclient (MODE=alerts) must return the same values. Runs only with
// JOBS_TEST_DATABASE_URL set (a disposable database: it inserts fixture rows).

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/readapi"
	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/svcclient"
)

func TestAlertReaderParity(t *testing.T) {
	dsn := os.Getenv("JOBS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("JOBS_TEST_DATABASE_URL not set")
	}
	// Times from the database come back in time.Local; make them format like the Read API's "Z".
	defer func(l *time.Location) { time.Local = l }(time.Local)
	time.Local = time.UTC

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
	now := time.Now().UTC()
	hour := now.Truncate(time.Hour)
	// Other DB tests insert locations with explicit ids, leaving the sequence behind.
	exec(`SELECT setval(pg_get_serial_sequence('locations', 'id'), GREATEST((SELECT MAX(id) FROM locations), 1))`)
	var loc int
	if err := db.QueryRow(ctx, `INSERT INTO locations (name, latitude, longitude, timezone) VALUES ('Parity', -89.123, 179.456, 'Asia/Jakarta')
		ON CONFLICT (latitude, longitude) DO UPDATE SET name = EXCLUDED.name RETURNING id`).Scan(&loc); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM weather_readings WHERE location_id = $1`, loc)
	for h, w := range []float64{12, 45.5, 60.25, 30} {
		code := 3
		if h == 2 {
			code = 96
		}
		exec(`INSERT INTO weather_readings (location_id, time, wind_speed_10m, temperature_2m, weather_code) VALUES ($1, $2, $3, $4, $5)`,
			loc, hour.Add(time.Duration(h)*time.Hour), w, 20-float64(h), code)
	}
	exec(`DELETE FROM ramus_readings WHERE asset_id LIKE 'parity-%'`)
	exec(`DELETE FROM asset_weather WHERE asset_id LIKE 'parity-%'`)
	exec(`INSERT INTO ramus_assets (asset_id, name, active) VALUES ('parity-1', 'Parity One', true), ('parity-2', NULL, true)
		ON CONFLICT (asset_id) DO UPDATE SET name = EXCLUDED.name, active = true`)
	exec(`INSERT INTO ramus_readings (asset_id, section, time, data) VALUES
		('parity-1', 'gps', $1, '{"latitude": 1.5, "longitude": 104.1, "speed": 12.34, "heading": 90}'),
		('parity-1', 'gps', $2, '{"latitude": 1.6, "longitude": 104.2, "speed": 3}'),
		('parity-1', 'gps', $3, '{"speed": 3}'),
		('parity-1', 'rpm', $2, '{"port": {"rpm": 900}, "starboard": {"rpm": 950}}')`,
		now.Add(-2*time.Hour).Add(123456*time.Nanosecond), now.Add(-30*time.Minute), now.Add(-10*time.Minute))
	exec(`INSERT INTO asset_weather (asset_id, time, latitude, longitude, wave_height, wind_speed_10m) VALUES ('parity-1', $1, 1, 1, 1.3, 22.2)`, hour)

	exec(`DELETE FROM collection.voyages WHERE asset_id = 'parity-1'`)
	exec(`DELETE FROM collection.port_calls WHERE asset_id = 'parity-1'`)
	var from, to, voy int64
	callSQL := `INSERT INTO collection.port_calls (asset_id, kind, port_key, port_name, lat, lon, entered_ts, arrived_ts)
		VALUES ('parity-1', $1, $2, $2, 1.25, 104.5, $3, $3) RETURNING id`
	depart, arrive := now.Add(-5*time.Hour), now.Add(-time.Hour)
	if err := db.QueryRow(ctx, callSQL, "port", "Port A", depart.Add(-time.Hour)).Scan(&from); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, callSQL, "unknown", nil, arrive).Scan(&to); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO collection.voyages (asset_id, from_call_id, to_call_id, depart_ts, arrive_ts, distance_nm, status)
		VALUES ('parity-1', $1, $2, $3, $4, 12.3, 'arrived') RETURNING id`, from, to, depart, arrive).Scan(&voy); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO collection.voyage_events (kind, asset_id, voyage_id, ts) VALUES ('departed', 'parity-1', $1, $2),
		('gap', 'parity-1', $1, $3), ('arrived', 'parity-1', $1, $4)`, voy, depart, depart.Add(time.Hour), arrive)
	defer exec(`DELETE FROM collection.voyages WHERE asset_id = 'parity-1'`)

	local := readstore.New(db)
	srv := httptest.NewServer(readapi.New(local))
	defer srv.Close()
	remote := svcclient.NewCollector(srv.URL, nil)

	same := func(name string, a, b any, errA, errB error) {
		t.Helper()
		if errA != nil || errB != nil {
			t.Fatalf("%s: local %v, remote %v", name, errA, errB)
		}
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if string(ja) != string(jb) {
			t.Errorf("%s differs:\nlocal  %s\nremote %s", name, ja, jb)
		}
	}
	for _, q := range []readstore.PeakQuery{
		{Metric: "wind_speed_10m", Op: ">=", Threshold: 40},
		{Metric: "temperature_2m", Op: "<=", Threshold: 18.5},
		{Metric: "thunderstorm", Op: ">="},
		{Metric: "precipitation", Op: ">=", Threshold: 1},
	} {
		q.LocationIDs, q.From, q.To = []int{loc, -1}, now.Truncate(time.Hour), now.Add(24*time.Hour)
		a, errA := local.WeatherPeaks(ctx, q)
		b, errB := remote.WeatherPeaks(ctx, q)
		same("peaks "+q.Metric, a, b, errA, errB)
		if q.Metric == "wind_speed_10m" && (len(a) != 2 || a[0].Peak == nil || *a[0].Peak != 60.25 || a[1].First != nil) {
			t.Errorf("wind peaks %s", must(json.Marshal(a)))
		}
	}
	p1 := "parity-1"
	for _, m := range []string{"asset_speed", "asset_rpm", "asset_wind", "asset_gust", "asset_wave", "nope"} {
		a, errA := local.AssetMetricValues(ctx, m, &p1)
		b, errB := remote.AssetMetricValues(ctx, m, &p1)
		same("values "+m, a, b, errA, errB)
	}
	a, errA := local.AssetIdentities(ctx)
	b, errB := remote.AssetIdentities(ctx)
	same("identities", a, b, errA, errB)
	since := now.Add(-3 * time.Hour).Truncate(time.Millisecond)
	for _, s := range []*time.Time{nil, &since} {
		a, errA := local.GPSFixes(ctx, "parity-1", s)
		b, errB := remote.GPSFixes(ctx, "parity-1", s)
		same("fixes", a, b, errA, errB)
	}
	for _, since := range []time.Time{depart.Add(-time.Minute), depart.Add(time.Minute)} {
		a, errA := local.VoyageEvents(ctx, since)
		b, errB := remote.VoyageEvents(ctx, since)
		same("voyage events", a, b, errA, errB)
	}
	events, err := local.VoyageEvents(ctx, depart.Add(-time.Minute))
	if err != nil || len(events) != 3 || events[0].Kind != "departed" || *events[0].FromName != "Port A" || *events[0].Lat != 1.25 ||
		events[1].Lat != nil || events[2].ToName != nil || *events[2].DurationMin != 240 || *events[2].DistanceNm != 12.3 {
		t.Errorf("events %s %v", must(json.Marshal(events)), err)
	}
}

func must(b []byte, _ error) string { return string(b) }

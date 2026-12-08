package handlers

// Integration test of the ship-alert sync + routes and the asset weather run against a real
// PostgreSQL. Runs only with RAMUS_TEST_DATABASE_URL set (an empty, disposable database).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/notify/store"
	"openmeteo-server/internal/ramus"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestShipAlertsWhere(t *testing.T) {
	q, _ := url.ParseQuery("status=all&asset=7&mine=1&level=critical,%20warning,&key=A&key=B&ship=&from=2026-01-01&to=garbage&q=" + strings.Repeat("x", 90))
	status, where, params := shipAlertsWhere(q)
	want := "WHERE s.asset_id = $1 AND s.asset_id IS NOT NULL AND s.level = ANY($2::text[]) AND s.alert_key = ANY($3::text[]) AND COALESCE(s.resolved_at, now()) >= $4 AND (s.message ILIKE $5 OR s.alert_key ILIKE $6 OR s.client_id ILIKE $7)"
	if status != "all" || where != want {
		t.Fatalf("%s\n%s", status, where)
	}
	if len(params) != 7 || strings.Join(params[1].([]string), "|") != "CRITICAL|WARNING" || strings.Join(params[2].([]string), "|") != "A|B" ||
		!params[3].(time.Time).Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) || len(params[4].(string)) != 82 {
		t.Fatalf("%v", params)
	}
	status, where, params = shipAlertsWhere(url.Values{})
	if status != "firing" || where != "WHERE s.status = $1" || params[0] != "firing" {
		t.Fatalf("%s %s %v", status, where, params)
	}
}

func TestShipAlertsAndAssetWeather(t *testing.T) {
	dsn := os.Getenv("RAMUS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("RAMUS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"ramus_assets", "ramus_readings", "ship_alerts", "notifications", "asset_weather", "field_points", "ramus_renames"} {
		if _, err := db.Exec(ctx, "TRUNCATE "+tbl+" CASCADE"); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	iso := func(t time.Time) string { return t.Format(time.RFC3339) }
	mustExec := func(sql string, args ...any) {
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO ramus_assets (asset_id, name, active) VALUES ('7', 'Citra 55', true), ('8', 'Other', true)`)
	mustExec(`INSERT INTO ramus_readings (asset_id, section, time, data) VALUES
	  ('7', 'gps', $1, '{"latitude": 1.2, "longitude": 103.7}'), ('7', 'gps', $2, '{"latitude": 1.3, "longitude": 103.8}')`,
		now.Add(-2*time.Hour), now.Add(-10*time.Minute))

	alert := func(id int, client, level, status string, first time.Time) map[string]any {
		a := map[string]any{"id": id, "alertKey": "ONAC_OFF", "clientId": client, "level": level, "message": "Engine off " + client,
			"status": status, "firstFiredAt": iso(first), "lastFiredAt": iso(first.Add(time.Minute)), "resolvedAt": nil}
		if status == "resolved" {
			a["resolvedAt"] = iso(first.Add(2 * time.Minute))
			a["source"] = "mqtt"
		}
		return a
	}
	var pages []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		pages = append(pages, r.URL.RawQuery)
		var data []any
		switch {
		case q.Get("status") == "firing":
			data = []any{alert(1, "citra55", "critical", "firing", now.Add(-time.Hour)), alert(4, "megawati114", "WARNING", "firing", now.Add(-time.Hour))}
		case q.Get("page") == "1":
			data = []any{alert(1, "citra55", "critical", "firing", now.Add(-time.Hour)), alert(2, "Citra-55", "INFO", "firing", now.Add(-time.Hour)),
				alert(3, "unknown9", "WARNING", "firing", now.Add(-10*time.Hour))}
		case q.Get("page") == "2":
			data = []any{alert(5, "citra55", "CRITICAL", "firing", now.Add(-30*time.Minute)), alert(6, "old", "INFO", "resolved", now.Add(-48*time.Hour))}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer fake.Close()
	config.C = &config.Config{
		ShipAlerts:   config.ShipAlerts{URL: fake.URL + "/api/alerts", IntervalSeconds: 60, ClientMap: []config.Rename{{From: "megawati114", To: "other"}}},
		AssetWeather: config.AssetWeather{IntervalMinutes: 30, LookbackHours: 48},
	}
	defer func() { config.C = nil }()

	f := store.ShipAlertFilter{MinLevel: "WARNING", Ships: store.ShipSelection{Mode: "all"}, MutedKeys: []string{}}
	n, err := ramus.SyncShipAlerts(ctx, db, f)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("requests %v", pages)
	// 1 (critical, matched) and 4 (warning, mapped) announce; 2 is INFO, 3 too old, 5 and 6 backfill history.
	if n != 2 {
		t.Fatalf("made %d", n)
	}
	rows, _ := queryMaps(ctx, db, `SELECT title, body, severity, color, lat, lon FROM notifications ORDER BY id`)
	b, _ := json.Marshal(rows)
	t.Logf("notifications %s", b)
	if string(b) != `[{"body":"CRITICAL · onac off · sent by the ship","color":"#dc2626","lat":1.3,"lon":103.8,"severity":"CRITICAL","title":"Citra 55: Engine off citra55"},`+
		`{"body":"WARNING · onac off · sent by the ship","color":"#f59e0b","lat":null,"lon":null,"severity":"WARNING","title":"Other: Engine off megawati114"}]` {
		t.Fatalf("notifications %s", b)
	}
	if n, err := ramus.SyncShipAlerts(ctx, db, f); err != nil || n != 0 {
		t.Fatalf("second sync %d %v", n, err)
	}

	mux := http.NewServeMux()
	RegisterShipAlerts(mux, db)
	get := func(path string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		var out map[string]any
		json.Unmarshal(rec.Body.Bytes(), &out)
		t.Logf("%s → %d %s", path, rec.Code, rec.Body.String())
		return rec.Code, out
	}
	code, out := get("/ship-alerts")
	items := out["items"].([]any)
	if code != 200 || out["total"].(float64) != 5 || len(items) != 5 || items[0].(map[string]any)["id"] != "5" ||
		items[0].(map[string]any)["ship_name"] != "Citra 55" || out["lastError"] != nil || out["lastSync"] == nil || out["source"] != fake.URL+"/api/alerts" {
		t.Fatalf("list %v", out)
	}
	if _, out = get("/ship-alerts?status=all&mine=1&level=critical&limit=1"); out["total"].(float64) != 2 || len(out["items"].([]any)) != 1 {
		t.Fatalf("filtered %v", out)
	}
	if _, out = get("/ship-alerts?status=resolved&q=old&from=" + url.QueryEscape(now.Add(-72*time.Hour).Format(time.RFC3339))); out["total"].(float64) != 1 {
		t.Fatalf("resolved %v", out)
	}
	if code, out = get("/ship-alerts/facets"); code != 200 || len(out["ships"].([]any)) != 5 || len(out["keys"].([]any)) != 1 {
		t.Fatalf("facets %v", out)
	}

	// Asset weather: the 4 grid points around (1.3, 103.8) for every series type.
	hour := now.Add(-10 * time.Minute).Truncate(time.Hour)
	for _, typ := range []string{"temperature_2m", "apparent_temperature", "relative_humidity_2m", "precipitation", "cloud_cover",
		"pressure_msl", "visibility", "wind_gusts_10m", "sea_level", "wind", "waves", "weather_code"} {
		for _, p := range [][2]float64{{1, 103.5}, {1, 104}, {1.5, 103.5}, {1.5, 104}, {1, 103}, {1.5, 103}} {
			mustExec(`INSERT INTO field_points (type, lat, lon, start_time, mag, dir, has_data) VALUES ($1, $2, $3, $4, $5::real[], $6::smallint[], true)`,
				typ, p[0], p[1], float64(hour.Add(-3*time.Hour).Unix()), "{10,11,12,13,14,15}", "{350,350,350,10,10,10}")
		}
	}
	stored, err := ramus.CollectAssetWeather(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if stored != 2 {
		t.Fatalf("stored %d", stored)
	}
	w, _ := queryMap(ctx, db, `SELECT * FROM asset_weather WHERE time = $1`, hour)
	b, _ = json.Marshal(w)
	t.Logf("asset_weather %s", b)
	if w == nil || w["weather_code"] != int16(13) || w["wind_direction_10m"] != float32(10) || w["temperature_2m"] != float32(13) {
		t.Fatalf("weather %s", b)
	}
	if stored, err = ramus.CollectAssetWeather(ctx, db); err != nil || stored != 0 {
		t.Fatalf("second run %d %v", stored, err)
	}
}

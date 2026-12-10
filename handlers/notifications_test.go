package handlers

// Integration test of the notifications API, the rule checker and the asset fence watcher against a
// real PostgreSQL. Runs only with NOTIFY_TEST_DATABASE_URL set (an empty, disposable database).

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/notify"
	"openmeteo-server/internal/ramus"
	"openmeteo-server/internal/readstore"
)

func TestNotificationsIntegration(t *testing.T) {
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
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`TRUNCATE notifications, alert_rules, notify_seen, geofences, locations, ramus_assets, ramus_readings,
		asset_fence_state, asset_weather, app_settings RESTART IDENTITY CASCADE`)
	config.C = &config.Config{Ramus: config.Ramus{Timezone: 7}}

	mux := http.NewServeMux()
	RegisterNotifications(mux, db)
	call := func(method, path string, body any) (int, any) {
		t.Helper()
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		var out any
		if w.Body.Len() > 0 {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("%s %s: bad JSON %q", method, path, w.Body.String())
			}
		}
		return w.Code, out
	}
	expect := func(method, path string, body any, status int) any {
		t.Helper()
		code, out := call(method, path, body)
		if code != status {
			t.Fatalf("%s %s: status %d, want %d (%v)", method, path, code, status, out)
		}
		return out
	}
	errOf := func(v any) string { return v.(map[string]any)["error"].(string) }

	// --- History ---
	list := expect("GET", "/notifications", nil, 200).(map[string]any)
	if len(list["items"].([]any)) != 0 || list["unread"].(float64) != 0 || list["latestId"].(float64) != 0 {
		t.Fatalf("empty list %v", list)
	}
	if e := errOf(expect("POST", "/notifications/", map[string]any{"kind": "x"}, 400)); e != "Only geofence notifications can be posted" {
		t.Fatal(e)
	}
	expect("POST", "/notifications/", map[string]any{"kind": "geofence", "title": "  "}, 400)
	expect("POST", "/notifications/", map[string]any{"kind": "geofence", "title": "Entered A", "body": "b", "color": "#ABCDEF",
		"lat": 1.5, "lon": "2", "fence_id": 3}, 201)
	expect("POST", "/notifications/", map[string]any{"kind": "geofence", "title": "Left A", "color": "red", "fence_id": 3.5}, 201)
	list = expect("GET", "/notifications?limit=1", nil, 200).(map[string]any)
	items := list["items"].([]any)
	if len(items) != 1 || list["unread"].(float64) != 2 || list["latestId"].(float64) != 2 {
		t.Fatalf("list %v", list)
	}
	n2 := items[0].(map[string]any)
	if n2["title"] != "Left A" || n2["color"] != nil || n2["fence_id"] != nil || n2["read_at"] != nil {
		t.Fatalf("item %v", n2)
	}
	if s, _ := n2["created_at"].(string); !strings.HasSuffix(s, "Z") || len(s) != 24 {
		t.Fatalf("created_at %v", n2["created_at"])
	}
	items = expect("GET", "/notifications?after=1", nil, 200).(map[string]any)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("after: %v", items)
	}
	items = expect("GET", "/notifications?limit=abc", nil, 200).(map[string]any)["items"].([]any)
	n1 := items[1].(map[string]any)
	if n1["color"] != "#ABCDEF" || n1["lat"] != 1.5 || n1["lon"] != nil || n1["fence_id"] != 3.0 || n1["body"] != "b" {
		t.Fatalf("item 1 %v", n1)
	}
	expect("POST", "/notifications/1/read", nil, 204)
	expect("POST", "/notifications/abc/read", nil, 400)
	if u := expect("POST", "/notifications/read-all", nil, 200).(map[string]any)["updated"]; u != 1.0 {
		t.Fatalf("read-all %v", u)
	}
	expect("DELETE", "/notifications/2", nil, 204)
	if e := errOf(expect("DELETE", "/notifications/settings", nil, 400)); e != "Invalid id" {
		t.Fatal(e)
	}
	if d := expect("DELETE", "/notifications", nil, 200).(map[string]any)["deleted"]; d != 1.0 {
		t.Fatalf("deleted %v", d)
	}

	// --- Settings ---
	s := expect("GET", "/notifications/settings", nil, 200).(map[string]any)
	if s["capCities"] != true || s["capMinSeverity"] != "Severe" || s["shipAlertShips"] != "all" || len(s["shipAlertMutedKeys"].([]any)) != 0 {
		t.Fatalf("settings %v", s)
	}
	expect("PUT", "/notifications/settings", map[string]any{"shipAlertShips": []any{"a", 1}}, 400)
	expect("PUT", "/notifications/settings", map[string]any{"capMinSeverity": "Huge"}, 400)
	expect("PUT", "/notifications/settings", map[string]any{"shipAlertMinLevel": nil}, 400)
	s = expect("PUT", "/notifications/settings", map[string]any{"capCities": 0, "shipAlertShips": []any{"s1"}, "shipAlertMinLevel": "off",
		"capMinSeverity": "Minor", "shipAlertMutedKeys": []any{"k"}}, 200).(map[string]any)
	s2 := expect("GET", "/notifications/settings", nil, 200).(map[string]any)
	if b1, _ := json.Marshal(s); string(b1) != func() string { b2, _ := json.Marshal(s2); return string(b2) }() || s2["capCities"] != false {
		t.Fatalf("settings round trip %v / %v", s, s2)
	}
	expect("PUT", "/notifications/settings", map[string]any{"capCities": true}, 200)

	// --- Rules ---
	if e := errOf(expect("POST", "/notifications/rules", map[string]any{"name": "x", "metric": "wave_height"}, 400)); e !=
		"metric for cities must be one of temperature_2m, apparent_temperature, wind_speed_10m, precipitation, relative_humidity_2m, thunderstorm" {
		t.Fatal(e)
	}
	expect("POST", "/notifications/rules", map[string]any{"name": "x", "metric": "wind_speed_10m", "hours_ahead": 0}, 400)
	expect("POST", "/notifications/rules", map[string]any{"name": "x", "metric": "wind_speed_10m", "scope": nil}, 400)
	exec(`INSERT INTO locations (id, name, latitude, longitude, timezone) VALUES (1, 'Jakarta', -6.2, 106.8, 'Asia/Jakarta')`)
	rule := expect("POST", "/notifications/rules", map[string]any{"name": " Windy ", "metric": "wind_speed_10m", "threshold": "30",
		"location_id": 1, "fence_id": 9, "hours_ahead": "48"}, 201).(map[string]any)
	if rule["name"] != "Windy" || rule["threshold"] != 30.0 || rule["location_id"] != 1.0 || rule["fence_id"] != nil ||
		rule["hours_ahead"] != 48.0 || rule["op"] != ">=" || rule["scope"] != "cities" || rule["enabled"] != true {
		t.Fatalf("rule %v", rule)
	}
	if e := errOf(expect("PATCH", "/notifications/rules/1", map[string]any{"metric": "nope"}, 400)); !strings.HasPrefix(e,
		"metric for this rule must be one of temperature_2m, apparent_temperature, wind_speed_10m, precipitation, relative_humidity_2m, thunderstorm, wave_height, sea_level, asset_speed") {
		t.Fatal(e)
	}
	expect("PATCH", "/notifications/rules/1", map[string]any{}, 400)
	expect("PATCH", "/notifications/rules/99", map[string]any{"enabled": true}, 404)
	rules := expect("GET", "/notifications/rules", nil, 200).([]any)
	if len(rules) != 1 || rules[0].(map[string]any)["location_name"] != "Jakarta" {
		t.Fatalf("rules %v", rules)
	}

	// City rule: wind >= 30 in the next 48 h.
	hour := time.Now().UTC().Truncate(time.Hour)
	exec(`INSERT INTO weather_readings (location_id, time, wind_speed_10m) VALUES (1, $1, 20), (1, $2, 35.26), (1, $3, 41.04), (1, $4, 31)`,
		hour, hour.Add(2*time.Hour), hour.Add(5*time.Hour), hour.Add(6*time.Hour))
	n, err := notify.CheckAll(ctx, db)
	if err != nil || n != 1 {
		t.Fatalf("check: %d %v", n, err)
	}
	jkt, _ := time.LoadLocation("Asia/Jakarta")
	wantBody := "Wind ≥ 30 km/h from " + hour.Add(2*time.Hour).In(jkt).Format("Mon 15:04") + " · peak 41 km/h at " + hour.Add(5*time.Hour).In(jkt).Format("Mon 15:04")
	var title, body string
	if err := db.QueryRow(ctx, `SELECT title, body FROM notifications ORDER BY id DESC LIMIT 1`).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if title != "Windy: Jakarta" || body != wantBody {
		t.Fatalf("city notification %q / %q (want %q)", title, body, wantBody)
	}
	if c := expect("POST", "/notifications/check", nil, 200).(map[string]any)["created"]; c != 0.0 {
		t.Fatalf("second check created %v", c)
	}
	// No longer met: re-armed, then announced again.
	exec(`DELETE FROM weather_readings`)
	if n, err := notify.CheckAll(ctx, db); err != nil || n != 0 {
		t.Fatalf("rearm check: %d %v", n, err)
	}
	var seen int
	db.QueryRow(ctx, `SELECT count(*) FROM notify_seen`).Scan(&seen)
	if seen != 0 {
		t.Fatalf("not re-armed: %d", seen)
	}
	exec(`INSERT INTO weather_readings (location_id, time, wind_speed_10m) VALUES (1, $1, 50)`, hour.Add(time.Hour))
	if n, _ := notify.CheckAll(ctx, db); n != 1 {
		t.Fatalf("re-announce: %d", n)
	}
	// PATCH clears the markers.
	upd := expect("PATCH", "/notifications/rules/1", map[string]any{"op": "<=", "threshold": 5, "enabled": 0}, 200).(map[string]any)
	if upd["op"] != "<=" || upd["enabled"] != false || upd["threshold"] != 5.0 {
		t.Fatalf("patched %v", upd)
	}
	db.QueryRow(ctx, `SELECT count(*) FROM notify_seen`).Scan(&seen)
	if seen != 0 {
		t.Fatalf("PATCH kept markers: %d", seen)
	}

	// Asset rules.
	exec(`INSERT INTO ramus_assets (asset_id, name, active) VALUES ('7', 'Ship A', true), ('8', NULL, true), ('9', 'Off', false)`)
	now := time.Now().UTC()
	exec(`INSERT INTO ramus_readings (asset_id, section, time, data) VALUES
		('7', 'gps', $1, '{"latitude": 1.5, "longitude": 104.1, "speed": 12.34}'),
		('7', 'gps', $2, '{"latitude": 1.6, "longitude": 104.2, "speed": 3}'),
		('8', 'gps', $1, '{"latitude": 2, "longitude": 105}')`, now.Add(-2*time.Hour), now.Add(-30*time.Minute))
	exec(`INSERT INTO asset_weather (asset_id, time, latitude, longitude, wave_height) VALUES ('7', $1, 1, 1, 1.3), ('8', $1, 1, 1, 0.7)`, hour)
	vals, err := readstore.New(db).AssetMetricValues(ctx, "asset_offline", nil)
	if err != nil || len(vals) != 2 {
		t.Fatalf("offline values %v %v", vals, err)
	}
	for _, v := range vals {
		if v.Value == nil || *v.Value < 29 || (v.AssetID == "8" && *v.Value < 119) {
			t.Fatalf("offline %+v", v)
		}
	}
	waves, err := readstore.New(db).AssetMetricValues(ctx, "asset_wave", nil)
	if err != nil || len(waves) != 2 {
		t.Fatalf("waves %v %v", waves, err)
	}
	for _, v := range waves {
		if v.AssetID == "7" && *v.Value != 1.3 || v.AssetID == "8" && (*v.Value != 0.7 || v.Name != "8") {
			t.Fatalf("wave value %+v", v)
		}
	}
	expect("POST", "/notifications/rules", map[string]any{"name": "Big waves", "scope": "assets", "metric": "asset_wave", "threshold": 1.3,
		"location_id": 1, "asset_id": nil}, 201)
	if n, err := notify.CheckAll(ctx, db); err != nil || n != 1 {
		t.Fatalf("asset check: %d %v", n, err)
	}
	if err := db.QueryRow(ctx, `SELECT title, body FROM notifications ORDER BY id DESC LIMIT 1`).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if title != "Big waves: Ship A" || body != "Waves at the ship 1.30 m (limit ≥ 1.3 m)" {
		t.Fatalf("asset notification %q / %q", title, body)
	}
	rules = expect("GET", "/notifications/rules", nil, 200).([]any)
	if r := rules[1].(map[string]any); r["location_id"] != nil || r["scope"] != "assets" || r["asset_name"] != nil {
		t.Fatalf("asset rule %v", r)
	}
	expect("DELETE", "/notifications/rules/2", nil, 204)
	expect("DELETE", "/notifications/rules/2", nil, 404)

	// --- Fence watch ---
	exec(`INSERT INTO geofences (id, name, kind, points, radius_km, color, watch_assets, watch_asset_ids)
		VALUES (1, 'Zone 1', 'circle', '[[1.5, 104.1]]', 5, '#112233', true, ARRAY['7'])`)
	if n, err := ramus.CheckAssetFences(ctx, db); err != nil || n != 0 {
		t.Fatalf("first fence check: %d %v", n, err)
	}
	var inside bool
	if err := db.QueryRow(ctx, `SELECT inside FROM asset_fence_state WHERE asset_id = '7' AND fence_id = 1`).Scan(&inside); err != nil || inside {
		t.Fatalf("state after first look: %v %v", inside, err)
	}
	t1 := now.Add(-20 * time.Minute).Truncate(time.Second)
	exec(`INSERT INTO ramus_readings (asset_id, section, time, data) VALUES
		('7', 'gps', $1, '{"latitude": 1.5, "longitude": 104.1, "speed": 7.25, "heading": 90.4}'),
		('7', 'gps', $2, '{"latitude": 1.7, "longitude": 104.1}')`, t1, t1.Add(5*time.Minute))
	if n, err := ramus.CheckAssetFences(ctx, db); err != nil || n != 2 {
		t.Fatalf("fence crossings: %d %v", n, err)
	}
	rows, _ := db.Query(ctx, `SELECT title, body, color, fence_id FROM notifications WHERE kind = 'asset-fence' ORDER BY id`)
	var got []string
	for rows.Next() {
		var ti, bo, co string
		var fid int
		rows.Scan(&ti, &bo, &co, &fid)
		got = append(got, ti+"|"+bo+"|"+co)
	}
	want := []string{
		"Ship A entered Zone 1|Crossed the zone boundary at " + t1.Add(7*time.Hour).Format("2006-01-02 15:04") + " (UTC+7) · 7.3 kn, heading 90°|#112233",
		"Ship A left Zone 1|Crossed the zone boundary at " + t1.Add(5*time.Minute+7*time.Hour).Format("2006-01-02 15:04") + " (UTC+7)|#112233",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("crossings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n, err := ramus.CheckAssetFences(ctx, db); err != nil || n != 0 {
		t.Fatalf("repeat fence check: %d %v", n, err)
	}
}

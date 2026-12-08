package handlers

// Integration test of the RAMUS ingest + routes against a real PostgreSQL and a fake RAMUS API.
// Runs only with RAMUS_TEST_DATABASE_URL set (an empty, disposable database).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/ramus"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRamusIngestAndRoutes(t *testing.T) {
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
	for _, tbl := range []string{"ramus_assets", "ramus_devices", "ramus_readings", "ramus_sync_state", "ramus_runs"} {
		if _, err := db.Exec(ctx, "TRUNCATE "+tbl); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().Unix()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		wrap := func(v any) { json.NewEncoder(w).Encode(map[string]any{"code": "OK", "payload": v}) }
		switch r.URL.Path {
		case "/client/usage":
			wrap(map[string]any{"remaining_quota": 1000, "daily_limit": 2000})
		case "/client/assets":
			if q.Get("filterStatus") == "active" {
				wrap(map[string]any{"count": 1, "results": []any{map[string]any{"assetId": 7}}})
				return
			}
			wrap(map[string]any{"count": 2, "results": []any{
				map[string]any{"assetId": 7, "name": "Ship A", "status": "active", "deviceCount": 2, "metadata": map[string]any{"x": 1}, "createdAt": "2024-01-01T00:00:00Z"},
				map[string]any{"assetId": "B", "name": "Ship B", "status": "inactive", "createdAt": nil},
			}})
		case "/client/devices":
			wrap(map[string]any{"count": 1, "results": []any{map[string]any{"deviceId": 1, "assetId": 7, "name": "GPS"}}})
		case "/client/report-log":
			if q.Get("assetId") != "7" {
				t.Errorf("report-log for %s", q.Get("assetId"))
			}
			end, _ := strconv.ParseFloat(q.Get("endAt"), 64)
			gps := map[string]any{}
			for i := 0; i < 3; i++ {
				ts := int64(end) - int64(i*60)
				if ts > now-3600 {
					gps[strconv.FormatInt(ts, 10)] = map[string]any{"latitude": 1.0 + float64(i)/100, "longitude": 104.0, "speed": 8}
				}
			}
			wrap(map[string]any{"count": len(gps), "limit": 100, "gps": gps})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	config.C = &config.Config{Ramus: config.Ramus{
		APIURL: fake.URL, Token: "tok", IntervalMinutes: 10, Resolution: "minute", Timezone: 7,
		BackfillHours: 1, MaxDaysPerRun: 2, PageSize: 100, QuotaReserve: 20, RetentionDays: 90,
		RenameAssets: []config.Rename{{From: "Ship A", To: "Alpha"}},
	}}
	defer func() { config.C = nil }()
	if err := ramus.ApplyRenames(ctx, db); err != nil {
		t.Fatal(err)
	}

	res := ramus.Ingest(ctx, db, true)
	b, _ := json.Marshal(res)
	t.Logf("run: %s", b)
	if res.Status != "ok" || res.Assets != 1 || res.Rows == 0 {
		t.Fatalf("run %s", b)
	}

	mux := http.NewServeMux()
	RegisterRamus(mux, db)
	get := func(method, path string) (int, string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec.Code, rec.Body.String()
	}
	for _, p := range []string{"/ramus/status", "/ramus/assets", "/ramus/assets/7", "/ramus/assets/7/readings?section=gps", "/ramus/assets/7/track"} {
		code, body := get("GET", p)
		if code != 200 {
			t.Fatalf("%s: %d %s", p, code, body)
		}
		if len(body) > 1500 {
			body = body[:1500]
		}
		t.Logf("%s → %s", p, body)
	}
	if code, body := get("GET", "/ramus/assets/nope"); code != 404 || body != `{"error":"Asset not found"}`+"\n" {
		t.Fatalf("404: %d %s", code, body)
	}
	if code, body := get("GET", "/ramus/assets?at=garbage"); code != 400 {
		t.Fatalf("400: %d %s", code, body)
	}
	if code, body := get("POST", "/ramus/sync"); code != 202 || body != `{"started":true}`+"\n" {
		t.Fatalf("sync: %d %s", code, body)
	}
	if code, body := get("POST", "/ramus/sync"); code != 409 {
		t.Logf("second sync (may already be done): %d %s", code, body)
	} else if body != `{"error":"A RAMUS ingest run is already in progress"}`+"\n" {
		t.Fatalf("409 body %s", body)
	}
	for ramus.Running() {
		time.Sleep(20 * time.Millisecond)
	}
	var status string
	db.QueryRow(ctx, `SELECT status FROM ramus_runs ORDER BY id DESC LIMIT 1`).Scan(&status)
	if status != "ok" {
		t.Fatalf("manual run status %s", status)
	}

	// 429 on report-log: asset error with a Retry-After cooldown; 401 aborts the run.
	for _, tc := range []struct {
		status int
		want   string
	}{{429, "error"}, {401, "error"}} {
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/client/report-log" || tc.status == 401 {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(tc.status)
				w.Write([]byte(`{"code":"X","message":"nope"}`))
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"count": 0, "results": []any{}})
		}))
		config.C.Ramus.APIURL = bad.URL
		if _, err := db.Exec(ctx, `UPDATE ramus_sync_state SET cooldown_until = NULL`); err != nil {
			t.Fatal(err)
		}
		res := ramus.Ingest(ctx, db, false)
		b, _ := json.Marshal(res)
		t.Logf("%d run: %s", tc.status, b)
		if res.Status != tc.want {
			t.Fatalf("%d: %s", tc.status, b)
		}
		if tc.status == 429 {
			var secs float64
			db.QueryRow(ctx, `SELECT extract(epoch FROM cooldown_until - now()) FROM ramus_sync_state WHERE asset_id = '7'`).Scan(&secs)
			if secs < 110 || secs > 121 {
				t.Fatalf("cooldown %v s", secs)
			}
			if res.Assets != 1 || len(res.Errors) != 1 || res.Errors[0].Error != "RAMUS /client/report-log failed (429): nope" {
				t.Fatalf("429 result %s", b)
			}
		} else if res.Message != "RAMUS /client/report-log failed (401): nope" {
			t.Fatalf("401 result %s", b)
		}
		bad.Close()
	}
}

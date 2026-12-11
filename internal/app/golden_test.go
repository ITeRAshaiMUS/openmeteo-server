//go:build golden

// Golden test of the public read routes against a disposable database filled from
// testdata/golden/fixtures.sql. It pins the exact responses, so moving the reads behind the
// collector's Read API cannot change what the client gets:
//
//	GOLDEN_DATABASE_URL=postgres://postgres:postgres@localhost:5432/open_meteo_golden \
//	  go test -tags golden ./internal/app/ -run TestGolden [-update]
//
// The database name must contain "golden": the test truncates its tables.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/config"

	"github.com/jackc/pgx/v5/pgxpool"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/golden/*.json from the current code")

// goldenCases are the read routes and the volatile JSON keys masked in their answers.
var goldenCases = []struct {
	name, path string
	mask       []string
}{
	{"locations", "/api/locations", nil},
	{"location_runs", "/api/locations/1/runs", nil},
	{"location_runs_missing", "/api/locations/99/runs", nil},
	{"location_readings", "/api/locations/1/readings?from=2026-11-19T06:00:00Z&to=2026-11-19T18:00:00Z", nil},
	{"location_readings_all", "/api/locations/2/readings", nil},
	{"location_readings_bad", "/api/locations/1/readings?from=nope", nil},
	{"location_daily", "/api/locations/1/daily?days=365", nil},
	{"location_daily_utc", "/api/locations/3/daily?days=365", nil},
	{"map", "/api/map?time=2026-11-19T13:20:00Z", nil},
	{"map_outside", "/api/map?time=2025-01-01T00:00:00Z", nil},
	{"history_days", "/api/history/days?from=2026-11-18&to=2026-11-22&tz=Asia/Jakarta", nil},
	{"history_days_utc", "/api/history/days?from=2026-11-18&to=2026-11-22", nil},
	{"history_days_badtz", "/api/history/days?from=2026-11-18&to=2026-11-22&tz=Nowhere/City", nil},
	{"ramus_status", "/api/ramus/status", []string{"running", "usage", "enabled"}},
	{"ramus_assets", "/api/ramus/assets?at=2026-11-20T06:00:00Z", nil},
	{"ramus_assets_early", "/api/ramus/assets?at=2026-11-20T00:05:00Z", nil},
	{"ramus_asset", "/api/ramus/assets/a1", nil},
	{"ramus_asset_renamed", "/api/ramus/assets/a2", nil},
	{"ramus_asset_missing", "/api/ramus/assets/nope", nil},
	{"ramus_readings", "/api/ramus/assets/a1/readings?section=rpm&from=2026-11-20T00:00:00Z&to=2026-11-20T03:00:00Z", nil},
	{"ramus_readings_all", "/api/ramus/assets/a2/readings?from=2026-11-20T00:00:00Z&to=2026-11-20T12:00:00Z&limit=3", nil},
	{"ramus_track", "/api/ramus/assets/a1/track?from=2026-11-20T01:00:00Z&to=2026-11-20T02:00:00Z", nil},
	{"eta", "/api/eta?asset=a1&to=-6.0,108.0", []string{"routeCalculatedAt", "eta"}},
	{"eta_missing", "/api/eta?asset=a3&to=-6.0,108.0", nil},
	{"eta_ports", "/api/eta/ports?q=priok", nil},
	{"ports", "/api/ports", nil},
	{"port", "/api/ports/1", nil},
	{"port_anchorage", "/api/ports/3", nil},
	{"port_missing", "/api/ports/42", nil},
	{"field_stats", "/api/field/stats", nil},
	{"tides_stats", "/api/tides/stats", nil},
	{"datalog_weather_entities", "/api/datalog/weather/entities", nil},
	{"datalog_weather_rows", "/api/datalog/weather/rows?entity=1,2&from=2026-11-19T10:00:00Z&to=2026-11-19T14:00:00Z&limit=5", nil},
	{"datalog_weather_csv", "/api/datalog/weather/rows?entity=2&from=2026-11-19T10:00:00Z&to=2026-11-19T16:00:00Z&format=csv", nil},
	{"datalog_assets_entities", "/api/datalog/assets/entities", nil},
	{"datalog_assets_rows", "/api/datalog/assets/rows?entity=a1,a2&from=2026-11-20T02:50:00Z&to=2026-11-20T03:20:00Z&limit=10", nil},
	{"datalog_assets_rows_page2", "/api/datalog/assets/rows?entity=a1&from=2026-11-20T00:00:00Z&to=2026-11-20T06:00:00Z&limit=5&offset=5", nil},
	{"datalog_assets_csv", "/api/datalog/assets/rows?entity=a1&from=2026-11-20T00:00:00Z&to=2026-11-20T01:00:00Z&format=csv", nil},
	{"geofences_status", "/api/geofences/status?at=2026-11-20T06:00:00Z", nil},
	{"ship_alerts", "/api/ship-alerts?status=all", []string{"lastSync", "lastError"}},
	{"ship_alerts_firing_mine", "/api/ship-alerts?mine=1", []string{"lastSync", "lastError"}},
	{"ship_alerts_facets", "/api/ship-alerts/facets", nil},
	{"voyages", "/api/voyages", nil},
	{"voyages_filtered", "/api/voyages?asset=a1&from=2026-11-18&to=2026-11-19&status=arrived", nil},
	{"voyages_bad", "/api/voyages?from=nope", nil},
	{"voyage", "/api/voyages/2", nil},
	{"voyage_underway", "/api/voyages/3", nil},
	{"voyage_missing", "/api/voyages/99", nil},
	{"voyage_points", "/api/voyages/1/points", nil},
	{"voyage_points_missing", "/api/voyages/99/points", nil},
	{"voyage_stops", "/api/voyages/stops", nil},
	{"notification_rules", "/api/notifications/rules", nil},
}

func goldenDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("GOLDEN_DATABASE_URL")
	if dsn == "" {
		t.Skip("GOLDEN_DATABASE_URL not set")
	}
	if !strings.Contains(dsn, "golden") {
		t.Fatalf("GOLDEN_DATABASE_URL must name a database containing \"golden\" (the test truncates it)")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := handlers.Migrate(ctx, db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	fixtures, err := os.ReadFile("testdata/golden/fixtures.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, string(fixtures)); err != nil {
		t.Fatalf("fixtures: %v", err)
	}
	return db
}

// goldenModes are the ways the public API reads collection data; every mode must give the
// recorded answers. "local" is MODE=all; goldenRemote (golden_remote_test.go, once the Read API
// exists) adds MODE=backend through a collector.
var goldenModes = map[string]func(t *testing.T, db *pgxpool.Pool){
	"local": func(t *testing.T, db *pgxpool.Pool) {},
}

func TestGolden(t *testing.T) {
	db := goldenDB(t)
	cfg := config.Get()
	cfg.Tiles.CacheDir = t.TempDir() // /eta routing caches depth tiles; keep them out of the repo
	for mode, setup := range goldenModes {
		t.Run(mode, func(t *testing.T) {
			setup(t, db)
			h := publicHandler(db, cfg)
			for _, tc := range goldenCases {
				t.Run(tc.name, func(t *testing.T) {
					rec := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodGet, tc.path, nil)
					h.ServeHTTP(rec, req)
					got := goldenRecord(t, rec, tc.mask)
					file := filepath.Join("testdata", "golden", tc.name+".golden")
					if *updateGolden && mode == "local" {
						if err := os.WriteFile(file, got, 0o644); err != nil {
							t.Fatal(err)
						}
						return
					}
					want, err := os.ReadFile(file)
					if err != nil {
						t.Fatalf("%v (run with -update to record)", err)
					}
					if !bytes.Equal(got, want) {
						t.Errorf("%s %s differs from %s\n--- got\n%s\n--- want\n%s", mode, tc.path, file, clip(got), clip(want))
					}
				})
			}
		})
	}
}

var ignoredHeaders = map[string]bool{"Date": true, "Vary": true, "Content-Length": true}

// goldenRecord is the status, the content headers and the body (JSON re-indented with the
// volatile keys masked; anything else verbatim).
func goldenRecord(t *testing.T, rec *httptest.ResponseRecorder, mask []string) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString(http.StatusText(rec.Code) + "\n")
	for _, k := range []string{"Content-Type", "Content-Disposition", "Cache-Control"} {
		if v := rec.Header().Get(k); v != "" && !ignoredHeaders[k] {
			b.WriteString(k + ": " + v + "\n")
		}
	}
	b.WriteString("\n")
	body := rec.Body.Bytes()
	var v any
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") && json.Unmarshal(body, &v) == nil {
		maskKeys(v, mask)
		out, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		b.Write(out)
		b.WriteString("\n")
		return b.Bytes()
	}
	b.Write(body)
	return b.Bytes()
}

func maskKeys(v any, keys []string) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			masked := false
			for _, m := range keys {
				if k == m {
					x[k], masked = "<masked>", true
				}
			}
			if !masked {
				maskKeys(val, keys)
			}
		}
	case []any:
		for _, e := range x {
			maskKeys(e, keys)
		}
	}
}

func clip(b []byte) string {
	if len(b) > 4000 {
		return string(b[:4000]) + " …"
	}
	return string(b)
}

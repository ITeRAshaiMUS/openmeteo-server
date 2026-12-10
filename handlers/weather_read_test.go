package handlers

// Weather reads in MODE=backend: the Go-side joins with the backend's locations and the
// degraded /locations list, against a fake collector Read API (no database).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"openmeteo-server/internal/svcclient"
)

// readSetup installs a RemoteReader over a fake collector.
func readSetup(t *testing.T, collector http.HandlerFunc) *RemoteReader {
	t.Helper()
	srv := httptest.NewServer(collector)
	t.Cleanup(srv.Close)
	rr := NewRemoteReader(svcclient.NewCollector(srv.URL, nil))
	SetReader(rr)
	t.Cleanup(func() { SetReader(nil) })
	return rr
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLocationSummaryMerge(t *testing.T) {
	rr := readSetup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"location_id":2,"reading_count":24,"last_fetched_at":"2026-11-20T07:30:00.123Z"}]`))
	})
	summary, err := rr.WeatherSummary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rows := []map[string]any{{"id": int32(2), "name": "Bandung"}, {"id": int32(3), "name": "Empty Town"}}
	got := jsonOf(t, mergeLocationSummary(rows, summary))
	want := `[{"id":2,"last_fetched_at":"2026-11-20T07:30:00.123Z","name":"Bandung","reading_count":24},` +
		`{"id":3,"last_fetched_at":null,"name":"Empty Town","reading_count":0}]`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestLocationSummaryDegrades(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // collector down
	rr := NewRemoteReader(svcclient.NewCollector(url, nil))
	summary, err := rr.WeatherSummary(t.Context())
	if err == nil || summary != nil {
		t.Fatalf("stopped collector: %v %v", summary, err)
	}
	rows := []map[string]any{{"id": int32(2), "name": "Bandung"}}
	if got := jsonOf(t, mergeLocationSummary(rows, nil)); got != `[{"id":2,"last_fetched_at":null,"name":"Bandung","reading_count":null}]` {
		t.Fatalf("degraded: %s", got)
	}
}

func TestMapReadingsMerge(t *testing.T) {
	rr := readSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/read/weather/at" || r.URL.Query().Get("at") != "2026-11-19T13:20:00Z" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"range":{"min":"2026-11-19T00:00:00.000Z","max":"2026-11-21T00:00:00.000Z"},` +
			`"readings":[{"location_id":2,"time":"2026-11-19T13:00:00.000Z","temperature_2m":20.25,"apparent_temperature":null,` +
			`"relative_humidity_2m":85,"precipitation":0.1,"wind_speed_10m":3.3,"wind_direction_10m":null,"weather_code":3},` +
			`{"location_id":99,"time":"2026-11-19T13:00:00.000Z"}]}`))
	})
	at, _ := ParseJSDate("2026-11-19T13:20:00Z")
	near, err := rr.WeatherAt(t.Context(), at)
	if err != nil {
		t.Fatal(err)
	}
	locations := []map[string]any{{"id": int32(3), "name": "Empty Town"}, {"id": int32(2), "name": "Bandung"}}
	mergeMapReadings(locations, near.Readings)
	got := jsonOf(t, locations)
	want := `[{"apparent_temperature":null,"id":3,"name":"Empty Town","precipitation":null,"relative_humidity_2m":null,` +
		`"temperature_2m":null,"time":null,"weather_code":null,"wind_direction_10m":null,"wind_speed_10m":null},` +
		`{"apparent_temperature":null,"id":2,"name":"Bandung","precipitation":0.1,"relative_humidity_2m":85,` +
		`"temperature_2m":20.25,"time":"2026-11-19T13:00:00.000Z","weather_code":3,"wind_direction_10m":null,"wind_speed_10m":3.3}]`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if _, ok := locations[1]["location_id"]; ok {
		t.Fatal("location_id leaked into /map rows")
	}
}

func TestHistoryDaysRemote(t *testing.T) {
	readSetup(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/read/weather/days" {
			http.NotFound(w, r)
			return
		}
		if q.Get("tz") == "Nowhere/City" {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"time zone \"Nowhere/City\" not recognized"}`))
			return
		}
		if q.Get("tz") != "UTC" || q.Get("from") != "2026-11-18" || q.Get("to") != "2026-11-22" {
			t.Errorf("query %v", q)
		}
		// One day each side of [from, to] comes back and is trimmed by the backend.
		w.Write([]byte(`[{"day":"2026-11-17","n":1},{"day":"2026-11-19","n":22},{"day":"2026-11-23","n":2}]`))
	})
	h := HistoryRouter(nil)
	for _, c := range []struct {
		path string
		code int
		body string
	}{
		{"/days?from=2026-11-18&to=2026-11-22", 200, `[{"day":"2026-11-19","n":22}]`},
		{"/days?from=2026-11-18&to=2026-11-22&tz=Nowhere/City", 400, `{"error":"Unknown time zone"}`},
		{"/days?from=2026-11-18", 400, `{"error":"from and to must be YYYY-MM-DD"}`},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", c.path, nil))
		if rec.Code != c.code || strings.TrimSpace(rec.Body.String()) != c.body {
			t.Errorf("%s: %d %s", c.path, rec.Code, rec.Body.String())
		}
	}
}

package handlers

// MODE=backend RAMUS routes: telemetry through a fake collector Read API (DB-free), and the
// Go-side merge of the firing ship alerts into /ramus/assets.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"openmeteo-server/internal/svcclient"
)

func ramusRemote(t *testing.T, h http.HandlerFunc) http.Handler {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	SetReader(NewRemoteReader(svcclient.NewCollector(srv.URL, nil)))
	t.Cleanup(func() { SetReader(nil) })
	mux := http.NewServeMux()
	RegisterRamus(mux, nil) // no DB: these routes must not touch it
	return mux
}

func TestRemoteRamusAsset(t *testing.T) {
	var gotQuery map[string][]string
	mux := ramusRemote(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		switch r.URL.Path {
		case "/read/ramus/assets/nope":
			w.Write([]byte("null"))
		case "/read/ramus/assets/a1":
			w.Write([]byte(`{"asset":{"asset_id":"a1","device_count":2},"devices":[],"latest":[{"section":"gps","data":{"lat":1.5}}],"sections":[]}`))
		case "/read/ramus/assets/a1/readings":
			w.Write([]byte(`[]`))
		case "/read/ramus/assets/a1/track":
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"canceling statement due to statement timeout"}`))
		default:
			http.NotFound(w, r)
		}
	})

	rec := call(mux, "GET", "/ramus/assets/nope", "")
	if rec.Code != 404 || strings.TrimSpace(rec.Body.String()) != `{"error":"Asset not found"}` {
		t.Fatalf("missing: %d %s", rec.Code, rec.Body)
	}
	rec = call(mux, "GET", "/ramus/assets/a1", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) !=
		`{"asset_id":"a1","device_count":2,"devices":[],"latest":[{"data":{"lat":1.5},"section":"gps"}],"sections":[]}` {
		t.Fatalf("asset: %d %s", rec.Code, rec.Body)
	}

	// The backend applies the defaults (last 24 h before to, limit 5000, clamp) and sends them.
	rec = call(mux, "GET", "/ramus/assets/a1/readings?to=2026-11-20T03:00:00Z&limit=999999&section=rpm,,gps", "")
	if rec.Code != 200 || rec.Body.String() != "[]\n" {
		t.Fatalf("readings: %d %s", rec.Code, rec.Body)
	}
	if gotQuery["from"][0] != "2026-11-19T03:00:00Z" || gotQuery["to"][0] != "2026-11-20T03:00:00Z" ||
		gotQuery["limit"][0] != "50000" || gotQuery["section"][0] != "rpm,gps" {
		t.Fatalf("readings query %v", gotQuery)
	}

	rec = call(mux, "GET", "/ramus/assets/a1/track", "")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "statement timeout") {
		t.Fatalf("track error: %d %s", rec.Code, rec.Body)
	}
	from, _ := time.Parse(time.RFC3339Nano, gotQuery["from"][0])
	to, _ := time.Parse(time.RFC3339Nano, gotQuery["to"][0])
	if to.Sub(from) != 24*time.Hour || time.Since(to) > time.Minute {
		t.Fatalf("track default range %v", gotQuery)
	}
}

func TestRemoteRamusUnavailable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	SetReader(NewRemoteReader(svcclient.NewCollector(dead.URL, nil)))
	t.Cleanup(func() { SetReader(nil) })
	mux := http.NewServeMux()
	RegisterRamus(mux, nil)
	if rec := call(mux, "GET", "/ramus/assets/a1/track", ""); rec.Code != 502 {
		t.Fatalf("unreachable collector: %d %s", rec.Code, rec.Body)
	}
}

func TestRamusAssetsOut(t *testing.T) {
	// Positions as they arrive from the Read API (decoded JSON).
	var rows []map[string]any
	json.Unmarshal([]byte(`[
	  {"asset_id":"a1","name":"KM Satu","weather":null,"fixes":[
	    {"time":"2026-11-20T06:00:00+00:00","data":{"latitude":-6.0,"longitude":107.1,"speed":"8.5"}},
	    {"time":"2026-11-20T05:00:00+00:00","data":{"latitude":-6.0,"longitude":107.0}}]},
	  {"asset_id":"a2","fixes":[{"time":"2026-11-20T06:00:00+00:00","data":{"latitude":1,"longitude":2,"course":null,"cog":45}}]},
	  {"asset_id":"a3","fixes":null}
	]`), &rows)
	alerts := map[string]any{"a1": []any{map[string]any{"key": "ONAC_OFF", "since": "2026-11-20T04:00:00+00:00"}}}

	out := ramusAssetsOut(rows, alerts)
	b, _ := json.Marshal(out)
	want := `[{"alerts":[{"key":"ONAC_OFF","since":"2026-11-20T04:00:00+00:00"}],"asset_id":"a1",` +
		`"gps":{"latitude":-6,"longitude":107.1,"speed":"8.5"},"heading":90,"latitude":-6,"longitude":107.1,"name":"KM Satu",` +
		`"position_time":"2026-11-20T06:00:00+00:00","speed":8.5,"weather":null},` +
		`{"alerts":[],"asset_id":"a2","gps":{"cog":45,"course":null,"latitude":1,"longitude":2},"heading":45,"latitude":1,"longitude":2,` +
		`"position_time":"2026-11-20T06:00:00+00:00","speed":null},` +
		`{"alerts":[],"asset_id":"a3","gps":null,"heading":null,"latitude":null,"longitude":null,"position_time":null,"speed":null}]`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

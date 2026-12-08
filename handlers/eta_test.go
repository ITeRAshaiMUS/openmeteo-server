package handlers

// GET /eta and /eta/ports against goldens from the original ramus/eta.ts (Express router with the
// pool mocked). Ports: testdata/eta_ports.json. Routes on real tiles: TestETAHTTPRealGolden (opt-in).

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/waterrouter"
)

func etaTestMux(e *etaAPI) *http.ServeMux {
	mux := http.NewServeMux()
	e.register(mux)
	return mux
}

func etaGet(t *testing.T, mux *http.ServeMux, url string) (int, any) {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
	var body any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v (%q)", url, err, rec.Body.String())
	}
	return rec.Code, body
}

// etaSame compares decoded JSON, numbers within 1e-9.
func etaSame(a, b any, path string) string {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return fmt.Sprintf("%s: %v vs %v", path, a, b)
		}
		for k := range x {
			if d := etaSame(x[k], y[k], path+"."+k); d != "" {
				return d
			}
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return fmt.Sprintf("%s: %v vs %v", path, a, b)
		}
		for i := range x {
			if d := etaSame(x[i], y[i], fmt.Sprintf("%s[%d]", path, i)); d != "" {
				return d
			}
		}
	case float64:
		y, ok := b.(float64)
		if !ok || math.Abs(x-y) > 1e-9 {
			return fmt.Sprintf("%s: %v vs %v", path, a, b)
		}
	default:
		if a != b {
			return fmt.Sprintf("%s: %v vs %v", path, a, b)
		}
	}
	return ""
}

func TestETAPortsGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/eta_ports.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Q     string `json:"q"`
		Local []struct {
			Name     string  `json:"name"`
			Category string  `json:"category"`
			Lat      float64 `json:"lat"`
			Lon      float64 `json:"lon"`
			Locode   *string `json:"locode"`
		} `json:"local"`
		Status int        `json:"status"`
		Body   any        `json:"body"`
		Params [][]string `json:"params"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		var params [][]string
		e := &etaAPI{localPorts: func(_ context.Context, contains, prefix string) ([]etaLocalPort, error) {
			params = append(params, []string{contains, prefix})
			out := []etaLocalPort{}
			for _, l := range c.Local {
				out = append(out, etaLocalPort(l))
			}
			return out, nil
		}}
		status, body := etaGet(t, etaTestMux(e), "/eta/ports?q="+url.QueryEscape(c.Q))
		if status != c.Status {
			t.Fatalf("q=%q: status %d, want %d", c.Q, status, c.Status)
		}
		if d := etaSame(body, c.Body, "body"); d != "" {
			t.Fatalf("q=%q: %s", c.Q, d)
		}
		if fmt.Sprint(params) != fmt.Sprint(c.Params) && !(len(params) == 0 && len(c.Params) == 0) {
			t.Fatalf("q=%q: params %v, want %v", c.Q, params, c.Params)
		}
	}
}

func TestETAValidation(t *testing.T) {
	fixCalls := 0
	e := &etaAPI{
		latestFix: func(context.Context, string) (*etaFix, error) { fixCalls++; return nil, nil },
		route: func(context.Context, string, eta.LonLat, eta.LonLat, float64, bool) (*eta.Plan, time.Time, error) {
			t.Fatal("route called")
			return nil, time.Time{}, nil
		},
	}
	mux := etaTestMux(e)
	for _, c := range []struct {
		url    string
		status int
		msg    string
	}{
		{"/eta?to=1,2", 400, "asset is required"},
		{"/eta?asset=&to=1,2", 400, "asset is required"},
		{"/eta?asset=A&to=91,2", 400, "to must be lat,lon"},
		{"/eta?asset=A&to=1", 400, "to must be lat,lon"},
		{"/eta?asset=A&to=1,181", 400, "to must be lat,lon"},
		{"/eta?asset=A&to=Infinity,1", 400, "to must be lat,lon"},
		{"/eta?asset=A&to=abc", 400, "to must be lat,lon"},
		{"/eta?asset=A&to=,106", 404, "No position stored for this asset yet"}, // Number("") = 0
		{"/eta?asset=A&to=-5&to=106", 404, "No position stored for this asset yet"},
		{"/eta/?asset=A&to=1,2", 404, "No position stored for this asset yet"},
	} {
		status, body := etaGet(t, mux, c.url)
		if status != c.status || body.(map[string]any)["error"] != c.msg {
			t.Errorf("%s: %d %v, want %d %q", c.url, status, body, c.status, c.msg)
		}
	}
	e.route = func(context.Context, string, eta.LonLat, eta.LonLat, float64, bool) (*eta.Plan, time.Time, error) {
		return nil, time.Time{}, &eta.Error{Status: 422, Message: "No sea route found between these points"}
	}
	e.latestFix = func(context.Context, string) (*etaFix, error) { return &etaFix{Time: time.Now(), Name: "x"}, nil }
	status, body := etaGet(t, mux, "/eta?asset=A&to=1,2")
	if status != 422 || body.(map[string]any)["error"] != "No sea route found between these points" {
		t.Errorf("422: %d %v", status, body)
	}
}

func TestETASpeedAndJSON(t *testing.T) {
	ptrf := func(f float64) *float64 { return &f }
	fixTime := time.Date(2026, 11, 30, 3, 4, 5, 678_901_000, time.UTC)
	var gotDepth float64
	var gotFresh bool
	e := &etaAPI{
		route: func(_ context.Context, _ string, from, to eta.LonLat, minDepth float64, fresh bool) (*eta.Plan, time.Time, error) {
			gotDepth, gotFresh = minDepth, fresh
			return &eta.Plan{Path: []eta.LonLat{from, {from[0], from[1] + 1}}, Approach: [][]eta.LonLat{}, Passages: []string{}, Method: "detailed", DetailMeters: ptrf(38)},
				time.UnixMilli(1_700_000_000_123), nil
		},
	}
	mux := etaTestMux(e)
	for _, c := range []struct {
		url          string
		speed, avg   *float64
		knots        float64
		source       string
		depth        float64
		fresh        bool
		draftMeters  any
		durationHrs  float64
		etaTimestamp string
	}{
		{"/eta?asset=A&to=1,2", ptrf(7.25), ptrf(3), 7.3, "current", 0, false, nil, 8.28, "2026-11-30T11:20:58.911Z"},
		{"/eta?asset=A&to=1,2&speed=12&draft=7.5&fresh=1", ptrf(7.25), nil, 12, "manual", 7.5, true, 7.5, 5, "2026-11-30T08:04:17.840Z"},
		{"/eta?asset=A&to=1,2&speed=-3&draft=x&fresh=true", ptrf(0.3), ptrf(0.6), 0.6, "average", 0, false, nil, 100.07, "2026-12-04T07:08:08.918Z"},
		{"/eta?asset=A&to=1,2", nil, nil, 10, "default", 0, false, nil, 6, "2026-11-30T09:04:20.272Z"},
	} {
		e.latestFix = func(context.Context, string) (*etaFix, error) {
			return &etaFix{Time: fixTime, Lat: -6, Lon: 106, Speed: c.speed, Avg: c.avg, Name: "Kapal"}, nil
		}
		status, raw := etaGet(t, mux, c.url)
		body := raw.(map[string]any)
		if status != 200 || body["speedKnots"] != c.knots || body["speedSource"] != c.source || gotDepth != c.depth || gotFresh != c.fresh ||
			body["draftMeters"] != c.draftMeters || body["durationHours"] != c.durationHrs || body["eta"] != c.etaTimestamp {
			t.Errorf("%s: %d %v (depth %v fresh %v)", c.url, status, body, gotDepth, gotFresh)
		}
		if body["routeCalculatedAt"] != "2023-11-14T22:13:20.123Z" || body["asset"].(map[string]any)["positionTime"] != "2026-11-30T03:04:05.678Z" {
			t.Errorf("times: %v", body)
		}
	}
}

// TestETAHTTPRealGolden replays the TS HTTP requests (same order, so the route cache behaves the
// same) on real Seascape tiles. Opt-in: ETA_REAL_GOLDEN=<real.json> ETA_REAL_TILES=<cache>/seascape-dem.
func TestETAHTTPRealGolden(t *testing.T) {
	file, dir := os.Getenv("ETA_REAL_GOLDEN"), os.Getenv("ETA_REAL_TILES")
	if file == "" || dir == "" {
		t.Skip("ETA_REAL_GOLDEN / ETA_REAL_TILES not set")
	}
	waterrouter.SetTileSource(waterrouter.DirTileSource(dir))
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	type fixJSON struct {
		Time  time.Time `json:"time"`
		Lat   float64   `json:"lat"`
		Lon   float64   `json:"lon"`
		Speed *float64  `json:"speed"`
		Avg   *float64  `json:"avg"`
		Name  string    `json:"name"`
	}
	type httpCase struct {
		URL    string   `json:"url"`
		Fix    *fixJSON `json:"fix"`
		Status int      `json:"status"`
		Body   any      `json:"body"`
	}
	var g struct {
		HTTP   []httpCase `json:"http"`
		Follow httpCase   `json:"follow"`
	}
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	g.Follow.URL = "/eta?asset=A1&to=-5.75,106.6"
	var cur *fixJSON
	e := &etaAPI{
		latestFix: func(context.Context, string) (*etaFix, error) {
			if cur == nil {
				return nil, nil
			}
			return &etaFix{Time: cur.Time, Lat: cur.Lat, Lon: cur.Lon, Speed: cur.Speed, Avg: cur.Avg, Name: cur.Name}, nil
		},
		route: eta.Route,
	}
	mux := etaTestMux(e)
	for _, c := range append(g.HTTP, g.Follow) {
		cur = c.Fix
		t0 := time.Now()
		status, body := etaGet(t, mux, c.URL)
		if m, ok := body.(map[string]any); ok {
			delete(m, "routeCalculatedAt")
		}
		if status != c.Status {
			t.Fatalf("%s: status %d, want %d (%v)", c.URL, status, c.Status, body)
		}
		if d := etaSame(body, c.Body, "body"); d != "" {
			t.Fatalf("%s: %s", c.URL, d)
		}
		t.Logf("%s: %d in %v", c.URL, status, time.Since(t0).Round(time.Millisecond))
	}
}

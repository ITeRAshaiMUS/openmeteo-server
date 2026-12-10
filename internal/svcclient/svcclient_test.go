package svcclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func server(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestCollectorSuccess(t *testing.T) {
	var gotBody map[string]any
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /status":
			w.Write([]byte(`{"running":true,"lastUsage":{"remaining":5},"enabled":true,"intervalMinutes":15,"resolution":"minute","timezone":7,"retentionDays":0}`))
		case "POST /collect-all":
			w.Write([]byte(`[{"locationId":1,"rows":24},{"locationId":2,"error":"boom"}]`))
		case "POST /locations/7/collect":
			if r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("content-type %q", r.Header.Get("Content-Type"))
			}
			json.NewDecoder(r.Body).Decode(&gotBody)
			w.Write([]byte(`{"rows":42}`))
		case "POST /field/collect":
			w.Write([]byte(`{"wind":1,"waves":2,"sea_level":3}`))
		case "POST /ramus/sync":
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"started":true}`))
		default:
			http.NotFound(w, r)
		}
	})
	c := NewCollector(srv.URL+"/", nil)
	ctx := context.Background()

	st, err := c.Status(ctx)
	if err != nil || !st.Running || st.LastUsage["remaining"] != float64(5) || st.Enabled == nil || !*st.Enabled ||
		st.IntervalMinutes != 15 || st.Resolution != "minute" || st.Timezone != 7 {
		t.Fatalf("status %+v %v", st, err)
	}
	res, err := c.CollectAll(ctx)
	if err != nil || len(res) != 2 || *res[0].Rows != 24 || *res[1].Error != "boom" {
		t.Fatalf("collect-all %+v %v", res, err)
	}
	n, err := c.CollectLocation(ctx, 7, 3, 5)
	if err != nil || n != 42 || gotBody["pastDays"] != float64(3) || gotBody["forecastDays"] != float64(5) {
		t.Fatalf("collect location %d %v body %v", n, err, gotBody)
	}
	fr, err := c.FieldCollect(ctx)
	if err != nil || fr.Wind != 1 || fr.Waves != 2 || fr.SeaLevel != 3 {
		t.Fatalf("field collect %+v %v", fr, err)
	}
	if err := c.RamusSync(ctx); err != nil {
		t.Fatalf("sync %v", err)
	}
}

func TestAlertsSuccess(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /fences/check":
			w.Write([]byte(`{"crossings":2}`))
		case "POST /cap/ingest":
			w.Write([]byte(`{"results":[{"feedId":"gdacs","status":"ok"}],"registerError":null}`))
		case "POST /cap/request-ingest":
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"requested":true}`))
		case "GET /cap/status":
			w.Write([]byte(`{"countries":[{"code":"IDN","name":"Indonesia","feeds":["BMKG"]}],"registerError":"down"}`))
		case "POST /notifications/check":
			w.Write([]byte(`{"created":4}`))
		case "GET /ship-alerts/state":
			w.Write([]byte(`{"lastSync":"2026-01-01T00:00:00.000Z","lastError":null}`))
		default:
			http.NotFound(w, r)
		}
	})
	a := NewAlerts(srv.URL, nil)
	ctx := context.Background()
	if n, err := a.FencesCheck(ctx); err != nil || n != 2 {
		t.Fatalf("fences %d %v", n, err)
	}
	if res, err := a.CapIngest(ctx); err != nil || len(res.Results) != 1 || res.Results[0].FeedID != "gdacs" || res.RegisterError != nil {
		t.Fatalf("cap ingest %+v %v", res, err)
	}
	if err := a.CapRequestIngest(ctx); err != nil {
		t.Fatal(err)
	}
	if cs, re, err := a.CapStatus(ctx); err != nil || len(cs) != 1 || cs[0].Code != "IDN" || re == nil || *re != "down" {
		t.Fatalf("cap status %+v %v %v", cs, re, err)
	}
	if n, err := a.NotificationsCheck(ctx); err != nil || n != 4 {
		t.Fatalf("notifications %d %v", n, err)
	}
	if ls, le, err := a.ShipAlertsState(ctx); err != nil || ls == nil || *ls != "2026-01-01T00:00:00.000Z" || le != nil {
		t.Fatalf("ship alerts %v %v %v", ls, le, err)
	}
}

func TestStatusErrorPropagation(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/ramus/sync":
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":"A RAMUS ingest run is already in progress"}`))
		case "/collect-all":
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"Open-Meteo 429"}`))
		default:
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte("<html>bad gateway</html>"))
		}
	})
	c := NewCollector(srv.URL, nil)
	ctx := context.Background()

	err := c.RamusSync(ctx)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusConflict || se.Message != "A RAMUS ingest run is already in progress" ||
		se.Service != "collector" || !strings.Contains(string(se.Body), "already in progress") {
		t.Fatalf("409: %#v", err)
	}
	if _, err := c.CollectAll(ctx); !errors.As(err, &se) || se.Status != 500 || se.Message != "Open-Meteo 429" {
		t.Fatalf("500: %#v", err)
	}
	if _, err := c.FieldCollect(ctx); !errors.As(err, &se) || se.Status != 502 || !strings.Contains(se.Message, "HTTP 502: <html>") {
		t.Fatalf("non-JSON: %#v", err)
	}
}

func TestTimeoutAndUnreachable(t *testing.T) {
	release := make(chan struct{})
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	c := NewCollector(srv.URL, nil)
	c.SetTimeouts(50*time.Millisecond, time.Minute)
	start := time.Now()
	_, err := c.Status(context.Background())
	var se *StatusError
	if err == nil || errors.As(err, &se) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout not applied")
	}

	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	a := NewAlerts(dead.URL, nil)
	if _, err := a.NotificationsCheck(context.Background()); err == nil || errors.As(err, &se) ||
		!strings.HasPrefix(err.Error(), "alerts service:") {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestRequireToken(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"ok":true}`)) })
	h := RequireToken("s3cret", ok)
	for _, tc := range []struct {
		path, auth string
		code       int
	}{
		{"/status", "", 401},
		{"/status", "Bearer wrong", 401},
		{"/status", "s3cret", 401},
		{"/status", "Bearer s3cret", 200},
		{"/health", "", 200},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("%s %q: got %d, want %d", tc.path, tc.auth, rec.Code, tc.code)
		}
	}
	// No token: no check.
	rec := httptest.NewRecorder()
	RequireToken("", ok).ServeHTTP(rec, httptest.NewRequest("GET", "/status", nil))
	if rec.Code != 200 {
		t.Fatalf("empty token: %d", rec.Code)
	}
}

// The clients send the token, and a guarded service accepts them end to end.
func TestClientsSendToken(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			w.Write([]byte(`{"running":false}`))
		case "/ship-alerts/state":
			w.Write([]byte(`{"lastSync":null,"lastError":null}`))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(RequireToken("tok", inner))
	t.Cleanup(srv.Close)
	ctx := context.Background()

	c := NewCollector(srv.URL, nil)
	var se *StatusError
	if _, err := c.Status(ctx); !errors.As(err, &se) || se.Status != 401 {
		t.Fatalf("no token: %v", err)
	}
	c.SetToken("tok")
	if _, err := c.Status(ctx); err != nil {
		t.Fatalf("collector with token: %v", err)
	}
	a := NewAlerts(srv.URL, nil)
	a.SetToken("tok")
	if _, _, err := a.ShipAlertsState(ctx); err != nil {
		t.Fatalf("alerts with token: %v", err)
	}
}

func TestReadAssets(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "GET /read/assets" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("request %s %s auth %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Write([]byte(`[{"asset_id":"a1","name":"KM Satu","device_count":2}]`))
	})
	c := NewCollector(srv.URL, nil)
	c.SetToken("tok")
	rows, err := c.Assets(context.Background())
	if err != nil || len(rows) != 1 || rows[0]["name"] != "KM Satu" || rows[0]["device_count"] != float64(2) {
		t.Fatalf("assets %v %v", rows, err)
	}
}

func TestReadUnavailable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	_, err := NewCollector(dead.URL, nil).Assets(context.Background())
	var ue *UnavailableError
	if !errors.As(err, &ue) || ue.Service != "collector" {
		t.Fatalf("want UnavailableError, got %T %v", err, err)
	}
	slow := server(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(200 * time.Millisecond) })
	c := NewCollector(slow.URL, nil)
	c.SetTimeouts(50*time.Millisecond, time.Second)
	if _, err := c.Assets(context.Background()); !errors.As(err, &ue) || !strings.Contains(ue.Msg, "timed out") {
		t.Fatalf("want timeout, got %v", err)
	}
}

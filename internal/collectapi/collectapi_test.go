package collectapi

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

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/field"
)

func TestStatusHandler(t *testing.T) {
	for _, tc := range []struct {
		usage map[string]any
		want  string
	}{
		{nil, `{"enabled":true,"intervalMinutes":15,"lastUsage":null,"resolution":"minute","retentionDays":0,"running":true,"timezone":7}`},
		{map[string]any{"remaining": 5.0}, `{"enabled":true,"intervalMinutes":15,"lastUsage":{"remaining":5},"resolution":"minute","retentionDays":0,"running":true,"timezone":7}`},
	} {
		h := StatusHandler(State{
			Running:   func() bool { return true },
			LastUsage: func() map[string]any { return tc.usage },
			Ramus: func() config.Ramus {
				return config.Ramus{Token: "t", IntervalMinutes: 15, Resolution: "minute", Timezone: 7}
			},
		})
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest("GET", "/status", nil))
		if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != tc.want {
			t.Fatalf("got %d %s, want %s", rec.Code, rec.Body, tc.want)
		}
	}
}

// Routing only: wrong methods and unknown paths never reach the (nil) database.
func TestRoutes(t *testing.T) {
	h := New(nil)
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/collect-all", http.StatusMethodNotAllowed},
		{"GET", "/locations/1/collect", http.StatusMethodNotAllowed},
		{"GET", "/field/collect", http.StatusMethodNotAllowed},
		{"GET", "/field/series", http.StatusMethodNotAllowed},
		{"GET", "/voyages/stops/1/confirm", http.StatusMethodNotAllowed},
		{"GET", "/voyages", http.StatusNotFound},
		{"GET", "/ramus/sync", http.StatusMethodNotAllowed},
		{"GET", "/history", http.StatusMethodNotAllowed},
		{"POST", "/tides", http.StatusMethodNotAllowed},
		{"POST", "/locations/1/tides", http.StatusMethodNotAllowed},
		{"POST", "/field/wind/0/1/2", http.StatusMethodNotAllowed},
		{"POST", "/status", http.StatusMethodNotAllowed},
		{"GET", "/alerts", http.StatusNotFound},
		{"GET", "/locations", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.code {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, rec.Code, tc.code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/status", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /status: %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["running"]; !ok {
		t.Fatalf("GET /status: %v", body)
	}
}

func TestIngestWebhook(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r.Method + " " + r.URL.Path + " " + r.Header.Get("Content-Type") + " " + string(b)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	IngestWebhook(srv.URL, "", nil)(context.Background(), nil)
	select {
	case s := <-got:
		if s != "POST /events/ramus-ingested application/json {}" {
			t.Fatalf("webhook request: %q", s)
		}
	default:
		t.Fatal("webhook not called")
	}
}

func TestVoyageWebhook(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	VoyageWebhook(srv.URL, "tok", nil)(context.Background(), nil)
	select {
	case s := <-got:
		if s != "POST /events/voyage Bearer tok" {
			t.Fatalf("webhook request: %q", s)
		}
	default:
		t.Fatal("webhook not called")
	}
}

func TestIngestWebhookToken(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	IngestWebhook(srv.URL, "tok", nil)(context.Background(), nil)
	if a := <-got; a != "Bearer tok" {
		t.Fatalf("authorization %q", a)
	}
}

// An unreachable or slow alert service must not hold up the ingest run.
func TestIngestWebhookBestEffort(t *testing.T) {
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(block)

	start := time.Now()
	IngestWebhook(slow.URL, "", &http.Client{Timeout: 100 * time.Millisecond})(context.Background(), nil)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("slow webhook blocked for %v", d)
	}
	// Nothing listening: returns (and logs) without panicking.
	IngestWebhook("http://127.0.0.1:1", "", nil)(context.Background(), nil)
}

func TestFieldSeriesHandler(t *testing.T) {
	var gotType field.SeriesType
	var gotPoints []field.Point
	h := FieldSeriesHandler(func(_ context.Context, ty field.SeriesType, pts []field.Point) ([]field.PointSeries, error) {
		gotType, gotPoints = ty, pts
		if ty == field.Wind {
			return nil, errors.New("open-meteo down")
		}
		v := 1.25
		return []field.PointSeries{{Lat: -6, Lon: 106.5, Start: 3600, Values: []*float64{&v, nil}, Dirs: []*float64{nil, nil}}}, nil
	})
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest("POST", "/field/series", strings.NewReader(body)))
		return rec
	}
	rec := post(`{"type":"waves","points":[{"lat":-6,"lon":106.5},{"lat":-6.5,"lon":107}]}`)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `[{"Lat":-6,"Lon":106.5,"Start":3600,"Values":[1.25,null],"Dirs":[null,null]}]` {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if gotType != field.Waves || len(gotPoints) != 2 || gotPoints[1] != (field.Point{Lat: -6.5, Lon: 107}) {
		t.Fatalf("load(%q, %v)", gotType, gotPoints)
	}
	for _, body := range []string{`{"type":"nope","points":[]}`, `not json`} {
		if rec := post(body); rec.Code != 400 {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if rec := post(`{"type":"wind","points":[]}`); rec.Code != 500 || !strings.Contains(rec.Body.String(), "open-meteo down") {
		t.Fatalf("load error: %d %s", rec.Code, rec.Body)
	}
}

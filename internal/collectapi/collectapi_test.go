package collectapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"openmeteo-server/internal/config"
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

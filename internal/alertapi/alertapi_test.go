package alertapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"openmeteo-server/internal/cap"
)

func ptr(s string) *string { return &s }

type fakes struct {
	checks    atomic.Int32
	requested atomic.Int32
	release   chan struct{}
	fenceErr  error
	voyages   func()
}

func newAPI(f *fakes) http.Handler {
	return New(Deps{
		Ping: func(context.Context) error { return nil },
		CheckFences: func(context.Context) (int, error) {
			f.checks.Add(1)
			if f.release != nil {
				<-f.release
			}
			return 3, f.fenceErr
		},
		CheckVoyages: func(context.Context) (int, error) {
			f.voyages()
			return 0, nil
		},
		RequestIngest: func() { f.requested.Add(1) },
		ShipAlerts:    func() (*string, *string) { return ptr("2026-01-01T00:00:00.000Z"), nil },
		CapCountries: func(context.Context) ([]cap.Country, *string) {
			return []cap.Country{{Code: "IDN", Name: "Indonesia", Feeds: []string{"BMKG"}}}, ptr("register down")
		},
		CapIngest: func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"results":[],"registerError":null}`))
		},
		NotifyCheck: func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"created":0}`)) },
	})
}

func do(h http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
	return rec
}

func TestRoutes(t *testing.T) {
	f := &fakes{}
	h := newAPI(f)
	for _, tc := range []struct {
		method, path string
		code         int
		body         string
	}{
		{"GET", "/health", 200, `{"ok":true}`},
		{"POST", "/fences/check", 200, `{"crossings":3}`},
		{"POST", "/cap/ingest", 200, `{"results":[],"registerError":null}`},
		{"POST", "/cap/request-ingest", 202, `{"requested":true}`},
		{"POST", "/notifications/check", 200, `{"created":0}`},
		{"GET", "/ship-alerts/state", 200, `{"lastError":null,"lastSync":"2026-01-01T00:00:00.000Z"}`},
		{"GET", "/cap/status", 200, `{"countries":[{"code":"IDN","name":"Indonesia","feeds":["BMKG"]}],"registerError":"register down"}`},
		{"GET", "/fences/check", 405, ""},
		{"GET", "/cap/ingest", 405, ""},
		{"GET", "/events/ramus-ingested", 405, ""},
		{"GET", "/events/voyage", 405, ""},
		{"POST", "/ship-alerts/state", 405, ""},
		{"GET", "/alerts", 404, ""},
	} {
		rec := do(h, tc.method, tc.path)
		if rec.Code != tc.code {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, rec.Code, tc.code)
			continue
		}
		if tc.body != "" && strings.TrimSpace(rec.Body.String()) != tc.body {
			t.Errorf("%s %s: got %s, want %s", tc.method, tc.path, rec.Body, tc.body)
		}
	}
	if f.requested.Load() != 1 {
		t.Errorf("RequestIngest calls: %d", f.requested.Load())
	}
}

func TestFenceCheckError(t *testing.T) {
	h := newAPI(&fakes{fenceErr: errors.New("boom")})
	rec := do(h, "POST", "/fences/check")
	if rec.Code != 500 || strings.TrimSpace(rec.Body.String()) != `{"error":"boom"}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

// The ingest webhook answers at once and never runs two zone checks at the same time.
func TestRamusIngestedNoOverlap(t *testing.T) {
	f := &fakes{release: make(chan struct{})}
	h := newAPI(f)
	if rec := do(h, "POST", "/events/ramus-ingested"); rec.Code != 202 || strings.TrimSpace(rec.Body.String()) != `{"started":true}` {
		t.Fatalf("first: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/events/ramus-ingested"); rec.Code != 202 || strings.TrimSpace(rec.Body.String()) != `{"started":false}` {
		t.Fatalf("second while running: %d %s", rec.Code, rec.Body)
	}
	close(f.release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		rec := do(h, "POST", "/events/ramus-ingested")
		if strings.TrimSpace(rec.Body.String()) == `{"started":true}` {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("check never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for f.checks.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("checks: %d", f.checks.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Nudges while a voyage check runs make it run once more, however many there are; a panic does not
// end it.
func TestVoyageEventRerun(t *testing.T) {
	started, release := make(chan struct{}, 10), make(chan struct{})
	h := newAPI(&fakes{voyages: func() {
		started <- struct{}{}
		<-release
		panic("boom")
	}})
	nudge := func(want string) {
		t.Helper()
		if rec := do(h, "POST", "/events/voyage"); rec.Code != 202 || strings.TrimSpace(rec.Body.String()) != want {
			t.Fatalf("got %d %s, want %s", rec.Code, rec.Body, want)
		}
	}
	wait := func(what string) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal(what)
		}
	}
	nudge(`{"started":true}`)
	wait("never started")
	nudge(`{"started":false}`)
	nudge(`{"started":false}`)
	release <- struct{}{}
	wait("not run again after the nudges")
	release <- struct{}{}
	select {
	case <-started:
		t.Fatal("run a third time")
	case <-time.After(50 * time.Millisecond):
	}
	nudge(`{"started":true}`) // idle again
	wait("not restarted")
	close(release)
}

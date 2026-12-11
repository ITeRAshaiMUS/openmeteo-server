package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"openmeteo-server/internal/svcclient"
	"openmeteo-server/internal/voyage"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestVoyageRoutesThroughReadAPI(t *testing.T) {
	var query url.Values
	remoteReader(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		switch r.URL.Path {
		case "/read/voyages", "/read/voyages/stops", "/read/voyages/7/points":
			w.Write([]byte(`[]`))
		case "/read/voyages/7":
			w.Write([]byte(`{"id":7}`))
		default:
			w.Write([]byte(`null`))
		}
	})
	mux := http.NewServeMux()
	RegisterVoyages(mux, nil)

	if code, body := serve(t, mux, "/voyages?asset=a1&status=arrived&from=2026-11-20T07:00:00%2B07:00&to=2026-11-21&limit=5000"); code != 200 || body != "[]" {
		t.Fatalf("list: %d %s", code, body)
	}
	// A plain "to" date includes that day; the limit is capped.
	want := url.Values{"asset": {"a1"}, "status": {"arrived"}, "from": {"2026-11-20T00:00:00Z"}, "to": {"2026-11-22T00:00:00Z"}, "limit": {"1000"}}
	if query.Encode() != want.Encode() {
		t.Fatalf("query %v", query)
	}
	if serve(t, mux, "/voyages"); query.Encode() != "limit=200" {
		t.Fatalf("default query %v", query)
	}
	for path, want := range map[string]int{
		"/voyages/stops": 200, "/voyages/7": 200, "/voyages/7/points": 200, "/voyages/8": 404, "/voyages/8/points": 404,
		"/voyages/x": 400, "/voyages/x/points": 400,
		"/voyages?from=nope": 400, "/voyages?to=2026-13-01": 400, "/voyages?status=lost": 400, "/voyages?limit=0": 400, "/voyages?limit=x": 400,
	} {
		if code, body := serve(t, mux, path); code != want {
			t.Errorf("%s: %d %s, want %d", path, code, body, want)
		}
	}
}

func voyagePost(h http.Handler, path, body string) (int, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestVoyageConfirmStop(t *testing.T) {
	var gotID int64
	var gotName string
	var gotRadius float64
	calls := 0
	a := &voyageAPI{confirm: func(_ context.Context, _ *pgxpool.Pool, id int64, name string, radius float64) (int64, error) {
		calls++
		gotID, gotName, gotRadius = id, name, radius
		switch id {
		case 8:
			return 0, voyage.ErrNotUnknownStop
		case 9:
			return 0, errors.New("db down")
		}
		return 42, nil
	}}
	mux := http.NewServeMux()
	a.register(mux)
	if code, body := voyagePost(mux, "/voyages/stops/7/confirm", `{"name":"  Jetty A ","radiusKm":0.5}`); code != 200 || body != `{"extraPortId":42}` ||
		gotID != 7 || gotName != "Jetty A" || gotRadius != 0.5 {
		t.Fatalf("got %d %s (%d %q %v)", code, body, gotID, gotName, gotRadius)
	}
	name100 := strings.Repeat("é", 100)
	if code, _ := voyagePost(mux, "/voyages/stops/7/confirm", `{"name":"`+name100+`"}`); code != 200 || gotRadius != 1 || gotName != name100 {
		t.Fatalf("defaults: %d %v", code, gotRadius)
	}
	if code, body := voyagePost(mux, "/voyages/stops/8/confirm", `{"name":"x"}`); code != 404 {
		t.Fatalf("not a stop: %d %s", code, body)
	}
	if code, _ := voyagePost(mux, "/voyages/stops/9/confirm", `{"name":"x"}`); code != 500 {
		t.Fatalf("error: %d", code)
	}
	calls = 0
	for _, body := range []string{``, `nope`, `null`, `{}`, `{"name":"  "}`, `{"name":"` + name100 + `x"}`,
		`{"name":"x","radiusKm":0.1}`, `{"name":"x","radiusKm":10.5}`, `{"name":"x","radiusKm":0}`, `{"name":"x","radiusKm":"2"}`} {
		if code, out := voyagePost(mux, "/voyages/stops/7/confirm", body); code != 400 {
			t.Errorf("%s: %d %s, want 400", body, code, out)
		}
	}
	if code, _ := voyagePost(mux, "/voyages/stops/x/confirm", `{"name":"x"}`); code != 400 {
		t.Errorf("bad id: %d", code)
	}
	if calls != 0 {
		t.Errorf("confirm called %d times on bad requests", calls)
	}
}

// MODE=backend: confirming a stop goes to the collector, with the same path.
func TestVoyageConfirmProxied(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path
		w.Write([]byte(`{"extraPortId":1}`))
	}))
	defer srv.Close()
	j, err := NewRemoteJobs(svcclient.NewCollector(srv.URL, nil), svcclient.NewAlerts(srv.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	SetJobs(j)
	defer SetJobs(nil)
	mux := http.NewServeMux()
	RegisterVoyages(mux, nil)
	api := http.StripPrefix("/api", mux) // as in app.publicHandler
	if code, body := voyagePost(api, "/api/voyages/stops/7/confirm", `{"name":"x"}`); code != 200 || body != `{"extraPortId":1}` || got != "POST /voyages/stops/7/confirm" {
		t.Fatalf("got %d %s, upstream %q", code, body, got)
	}
}

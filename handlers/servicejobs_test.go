package handlers

// Backend mode (RemoteJobs): routes forward their jobs to the collector / alert services and
// answer with the upstream status and body. DB-free except TestPutCountriesRequestsIngest, which
// runs only with JOBS_TEST_DATABASE_URL set (a disposable database).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"openmeteo-server/internal/cap"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/svcclient"

	"github.com/jackc/pgx/v5/pgxpool"
)

// remoteSetup starts fake collector and alert services and installs RemoteJobs for them.
func remoteSetup(t *testing.T, collector, alerts http.HandlerFunc) {
	t.Helper()
	if collector == nil {
		collector = http.NotFound
	}
	if alerts == nil {
		alerts = http.NotFound
	}
	cs := httptest.NewServer(collector)
	as := httptest.NewServer(alerts)
	t.Cleanup(cs.Close)
	t.Cleanup(as.Close)
	j, err := NewRemoteJobs(svcclient.NewCollector(cs.URL, nil), svcclient.NewAlerts(as.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	SetJobs(j)
	t.Cleanup(func() { SetJobs(nil) })
}

func call(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	return rec
}

func TestDefaultJobsAreLocal(t *testing.T) {
	if _, ok := jobs().(LocalJobs); !ok {
		t.Fatalf("default jobs %T", jobs())
	}
	if collectorProxy() != nil {
		t.Fatal("local jobs must not proxy")
	}
}

func TestRemoteRamusSync(t *testing.T) {
	// The backend needs no RAMUS token: the collector decides (400 below comes from upstream).
	var status atomic.Int32
	remoteSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/ramus/sync" {
			http.NotFound(w, r)
			return
		}
		switch status.Load() {
		case 202:
			w.WriteHeader(202)
			w.Write([]byte(`{"started":true}`))
		case 409:
			w.WriteHeader(409)
			w.Write([]byte(`{"error":"A RAMUS ingest run is already in progress"}`))
		default:
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"RAMUS_API_TOKEN is not set"}`))
		}
	}, nil)
	mux := http.NewServeMux()
	RegisterRamus(mux, nil)
	for _, tc := range []struct {
		upstream int32
		code     int
		body     string
	}{
		{202, 202, `{"started":true}`},
		{409, 409, `{"error":"A RAMUS ingest run is already in progress"}`},
		{400, 400, `{"error":"RAMUS_API_TOKEN is not set"}`},
	} {
		status.Store(tc.upstream)
		rec := call(mux, "POST", "/ramus/sync", "")
		if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.body {
			t.Errorf("upstream %d: got %d %s", tc.upstream, rec.Code, rec.Body.String())
		}
	}
}

// GET /ramus/status in backend mode shows the collector's state and RAMUS settings, not the
// backend's own (the backend usually has no RAMUS token).
func TestRemoteRamusState(t *testing.T) {
	var body atomic.Value
	remoteSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body.Load().(string)))
	}, nil)
	local := ramusSettings(config.Get().Ramus)

	body.Store(`{"running":true,"lastUsage":{"remaining":5},"enabled":true,"intervalMinutes":15,"resolution":"minute","timezone":7,"retentionDays":0}`)
	st, err := jobs().RamusState(context.Background())
	if err != nil || !st.Running || st.LastUsage["remaining"] != float64(5) || !st.Enabled ||
		st.IntervalMinutes != 15 || st.Resolution != "minute" || st.Timezone != 7 || st.RetentionDays != 0 {
		t.Fatalf("state %+v %v", st, err)
	}

	// A collector that reports no settings: the backend's own settings stay.
	body.Store(`{"running":false,"lastUsage":null}`)
	st, err = jobs().RamusState(context.Background())
	local.Running, local.LastUsage = false, nil
	if err != nil || st.Enabled != local.Enabled || st.IntervalMinutes != local.IntervalMinutes || st.Resolution != local.Resolution || st.LastUsage != nil {
		t.Fatalf("state without settings %+v %v, want %+v", st, err, local)
	}
}

func TestRemoteRamusSyncUnreachable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	j, err := NewRemoteJobs(svcclient.NewCollector(dead.URL, nil), svcclient.NewAlerts(dead.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	SetJobs(j)
	t.Cleanup(func() { SetJobs(nil) })
	mux := http.NewServeMux()
	RegisterRamus(mux, nil)
	if rec := call(mux, "POST", "/ramus/sync", ""); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "collector service") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRemoteCollectAll(t *testing.T) {
	var calls atomic.Int32
	remoteSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/collect-all" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) == 2 {
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"Open-Meteo is down"}`))
			return
		}
		w.Write([]byte(`[{"locationId":1,"rows":192},{"locationId":2,"error":"HTTP 429"}]`))
	}, nil)
	mux := http.NewServeMux()
	RegisterCore(mux, nil)
	rec := call(mux, "POST", "/collect-all", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `[{"locationId":1,"rows":192},{"locationId":2,"error":"HTTP 429"}]` {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	rec = call(mux, "POST", "/collect-all", "")
	if rec.Code != 500 || strings.TrimSpace(rec.Body.String()) != `{"error":"Open-Meteo is down"}` {
		t.Fatalf("error passthrough: got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRemoteFieldCollect(t *testing.T) {
	remoteSetup(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/field/collect" {
			w.Write([]byte(`{"wind":10,"waves":20,"sea_level":30}`))
			return
		}
		http.NotFound(w, r)
	}, nil)
	mux := http.NewServeMux()
	RegisterField(mux, nil)
	rec := call(mux, "POST", "/field/collect", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"wind":10,"waves":20,"sea_level":30}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRemoteNotificationsCheck(t *testing.T) {
	var calls atomic.Int32
	remoteSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/notifications/check" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		w.Write([]byte(`{"created":3}`))
	})
	mux := http.NewServeMux()
	RegisterNotifications(mux, nil)
	rec := call(mux, "POST", "/notifications/check", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"created":3}` || calls.Load() != 1 {
		t.Fatalf("got %d %s (calls %d)", rec.Code, rec.Body.String(), calls.Load())
	}
}

func TestRemoteCapIngest(t *testing.T) {
	remoteSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/cap/ingest" {
			w.Write([]byte(`{"results":[{"feedId":"gdacs","status":"ok","items":2,"newAlerts":1}],"registerError":null}`))
			return
		}
		http.NotFound(w, r)
	})
	mux := http.NewServeMux()
	RegisterAlerts(mux, nil)
	rec := call(mux, "POST", "/alerts/ingest", "")
	want := `{"results":[{"feedId":"gdacs","status":"ok","items":2,"newAlerts":1}],"registerError":null}`
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRemoteStateFallbacks(t *testing.T) {
	remoteSetup(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		w.Write([]byte(`{"error":"starting"}`))
	})
	j := jobs()
	if ls, le := j.ShipAlertsState(context.Background()); ls != nil || le == nil || *le != "starting" {
		t.Fatalf("ship alerts state %v %v", ls, le)
	}
	if cs, re := j.CapAvailableCountries(context.Background()); len(cs) != 0 || re == nil || *re != "starting" {
		t.Fatalf("countries %v %v", cs, re)
	}
	if err := j.FencesCheck(context.Background(), nil); err == nil {
		t.Fatal("fences check: want error")
	}
}

func TestRemoteFieldAndTidesProxy(t *testing.T) {
	type seen struct{ method, path, query, header string }
	got := make(chan seen, 1)
	remoteSetup(t, func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("X-Test")}
		if strings.HasPrefix(r.URL.Path, "/field/") && strings.HasSuffix(r.URL.Path, "/9") {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"tile out of range"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, max-age=600")
		w.Write([]byte(`{"ok":true}`))
	}, nil)
	mux := http.NewServeMux()
	RegisterField(mux, nil)
	root := http.NewServeMux() // like app.publicHandler: the client calls /api/...
	root.Handle("/api/", http.StripPrefix("/api", mux))
	root.Handle("/", mux)

	for _, tc := range []struct {
		path, wantPath, wantQuery string
		code                      int
	}{
		{"/api/field/wind/2/3/4?t=5", "/field/wind/2/3/4", "t=5", 200},
		{"/field/waves/1/0/9", "/field/waves/1/0/9", "", 400},
		{"/api/tides?lat=-6.1&lon=106.8", "/tides", "lat=-6.1&lon=106.8", 200},
		{"/locations/12/tides", "/locations/12/tides", "", 200},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.Header.Set("X-Test", "kept")
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		s := <-got
		if s.method != "GET" || s.path != tc.wantPath || s.query != tc.wantQuery || s.header != "kept" {
			t.Errorf("%s: upstream saw %+v", tc.path, s)
		}
		if rec.Code != tc.code {
			t.Errorf("%s: code %d %s", tc.path, rec.Code, rec.Body.String())
		}
		if tc.code == 200 && (rec.Header().Get("Cache-Control") != "private, max-age=600" || strings.TrimSpace(rec.Body.String()) != `{"ok":true}`) {
			t.Errorf("%s: headers %v body %s", tc.path, rec.Header(), rec.Body.String())
		}
	}
	// Not proxied: the stats routes read the DB in the backend.
	select {
	case s := <-got:
		t.Fatalf("unexpected upstream call %+v", s)
	default:
	}
}

// POST /history (mounted under the stripped /history prefix) goes to the collector's POST /history
// with its body; the collector's status (e.g. 429 from Open-Meteo) comes back unchanged.
func TestRemoteHistoryProxy(t *testing.T) {
	type seen struct{ method, path, body string }
	got := make(chan seen, 1)
	var status atomic.Int32
	status.Store(200)
	remoteSetup(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.Path, string(b)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(status.Load()))
		if status.Load() == 200 {
			w.Write([]byte(`{"start":"2026-01-01","end":"2026-01-07","fetched":24,"fromCache":false}`))
		} else {
			w.Write([]byte(`{"error":"Open-Meteo rate limit"}`))
		}
	}, nil)
	mux := http.NewServeMux()
	Mount(mux, "/history", HistoryRouter(nil))
	root := http.NewServeMux()
	root.Handle("/api/", http.StripPrefix("/api", mux))
	root.Handle("/", mux)

	body := `{"date":"2026-01-04"}`
	for _, path := range []string{"/api/history", "/history"} {
		rec := call(root, "POST", path, body)
		s := <-got
		if s.method != "POST" || s.path != "/history" || s.body != body {
			t.Errorf("%s: upstream saw %+v", path, s)
		}
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"fetched":24`) {
			t.Errorf("%s: got %d %s", path, rec.Code, rec.Body.String())
		}
	}
	status.Store(429)
	rec := call(root, "POST", "/history", body)
	<-got
	if rec.Code != 429 || !strings.Contains(rec.Body.String(), "rate limit") {
		t.Fatalf("429: got %d %s", rec.Code, rec.Body.String())
	}
}

// The proxy sends the internal token instead of the user's Authorization header.
func TestRemoteProxyToken(t *testing.T) {
	got := make(chan string, 1)
	cs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(cs.Close)
	c := svcclient.NewCollector(cs.URL, nil)
	c.SetToken("tok")
	j, err := NewRemoteJobs(c, svcclient.NewAlerts(cs.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	SetJobs(j)
	t.Cleanup(func() { SetJobs(nil) })
	mux := http.NewServeMux()
	RegisterField(mux, nil)
	req := httptest.NewRequest("GET", "/tides?lat=1&lon=2", nil)
	req.Header.Set("Authorization", "Bearer user-session")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if a := <-got; a != "Bearer tok" {
		t.Fatalf("authorization %q", a)
	}
}

func TestRemoteProxyCollectorDown(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	j, err := NewRemoteJobs(svcclient.NewCollector(dead.URL, nil), svcclient.NewAlerts(dead.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	SetJobs(j)
	t.Cleanup(func() { SetJobs(nil) })
	mux := http.NewServeMux()
	RegisterField(mux, nil)
	rec := call(mux, "GET", "/field/wind/2/3/4", "")
	var body map[string]string
	json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusBadGateway || !strings.Contains(body["error"], "collector service unavailable") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

// fakeCapJobs records CapRequestIngest; the rest is LocalJobs.
type fakeCapJobs struct {
	LocalJobs
	requested atomic.Int32
}

func (f *fakeCapJobs) CapAvailableCountries(context.Context) ([]cap.Country, *string) {
	return []cap.Country{{Code: "IDN", Name: "Indonesia", Feeds: []string{"BMKG"}}, {Code: "SGP", Name: "Singapore", Feeds: []string{}}}, nil
}

func (f *fakeCapJobs) CapRequestIngest(context.Context, *pgxpool.Pool) error {
	f.requested.Add(1)
	return nil
}

func TestPutCountriesRequestsIngest(t *testing.T) {
	dsn := os.Getenv("JOBS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("JOBS_TEST_DATABASE_URL not set")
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
	f := &fakeCapJobs{}
	SetJobs(f)
	t.Cleanup(func() { SetJobs(nil) })
	mux := http.NewServeMux()
	RegisterAlerts(mux, db)

	if rec := call(mux, "PUT", "/alerts/countries", `{"countries":["XXX"]}`); rec.Code != 400 || f.requested.Load() != 0 {
		t.Fatalf("unknown code: %d %s (requested %d)", rec.Code, rec.Body.String(), f.requested.Load())
	}
	rec := call(mux, "PUT", "/alerts/countries", `{"countries":["sgp","IDN"]}`)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"selected":["IDN","SGP"]}` || f.requested.Load() != 1 {
		t.Fatalf("save: %d %s (requested %d)", rec.Code, rec.Body.String(), f.requested.Load())
	}
}

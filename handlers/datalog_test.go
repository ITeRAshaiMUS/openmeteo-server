package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"openmeteo-server/internal/svcclient"
)

// datalogRemote serves the assets rows/entities from a fake collector Read API (MODE=backend).
func datalogRemote(t *testing.T, h http.HandlerFunc) http.Handler {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	SetReader(NewRemoteReader(svcclient.NewCollector(srv.URL, nil)))
	t.Cleanup(func() { SetReader(nil) })
	mux := http.NewServeMux()
	RegisterDatalog(mux, nil)
	return mux
}

func TestDatalogRemoteCSV(t *testing.T) {
	var gotQuery string
	mux := datalogRemote(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/datalog/assets/rows":
			gotQuery = r.URL.RawQuery
			// Newest first; values keep their order (columns decide the CSV cells).
			w.Write([]byte(`{"columns":[{"key":"gps.speed","label":"Speed","unit":"kn","group":"GPS"},{"key":"rpm.rpm","label":"Rpm","group":"Engine RPM"}],"rows":[` +
				`{"time":"2026-11-20T00:01:00.000Z","entityId":"a1","values":{"rpm.rpm":900,"gps.speed":1e21}},` +
				`{"time":"2026-11-20T00:00:00.000Z","entityId":"a9","values":{"gps.speed":"a,\"b\"","rpm.rpm":null}}],"total":2}`))
		case "/read/datalog/assets/entities":
			w.Write([]byte(`[{"id":"a1","name":"KM Satu","subtitle":null,"group":null,"lastTime":null,"lat":null,"lon":null}]`))
		default:
			http.NotFound(w, r)
		}
	})
	rec := call(mux, "GET", "/datalog/assets/rows?entity=a1,a9&from=2026-11-20T00:00:00Z&to=2026-11-20T01:00:00Z&format=csv&day=2026-11-20", "")
	want := "time,asset,GPS · Speed (kn),Engine RPM · Rpm\n" +
		"2026-11-20T00:00:00.000Z,a9,\"a,\"\"b\"\"\",\n" +
		"2026-11-20T00:01:00.000Z,KM Satu,1e+21,900"
	if rec.Code != 200 || rec.Body.String() != want {
		t.Fatalf("csv %d:\n%s", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="assets-2-assets-2026-11-20.csv"` {
		t.Fatalf("disposition %q", cd)
	}
	if gotQuery != "entity=a1&entity=a9&from=2026-11-20T00%3A00%3A00Z&limit=200000&offset=0&to=2026-11-20T01%3A00%3A00Z" {
		t.Fatalf("query %s", gotQuery)
	}

	// JSON page: limit/offset clamped by the backend, values re-encoded in their order.
	rec = call(mux, "GET", "/datalog/assets/rows?entity=a1&from=2026-11-20T00:00:00Z&to=2026-11-20T01:00:00Z&limit=99999&offset=-3", "")
	if rec.Code != 200 || gotQuery != "entity=a1&from=2026-11-20T00%3A00%3A00Z&limit=2000&offset=0&to=2026-11-20T01%3A00%3A00Z" {
		t.Fatalf("json %d %s", rec.Code, gotQuery)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"values":{"rpm.rpm":900,"gps.speed":1e+21}`) {
		t.Fatalf("json body %s", body)
	}
}

func TestDatalogRemoteErrors(t *testing.T) {
	mux := datalogRemote(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`{"error":"value \"1e+21\" is out of range for type integer"}`))
	})
	rec := call(mux, "GET", "/datalog/weather/rows?entity=1e21&from=2026-11-20T00:00:00Z&to=2026-11-20T01:00:00Z", "")
	if rec.Code != 500 || strings.TrimSpace(rec.Body.String()) != `{"error":"value \"1e+21\" is out of range for type integer"}` {
		t.Fatalf("rows error %d %s", rec.Code, rec.Body.String())
	}
	rec = call(mux, "GET", "/datalog/assets/entities", "")
	if rec.Code != 500 {
		t.Fatalf("entities error %d %s", rec.Code, rec.Body.String())
	}
}

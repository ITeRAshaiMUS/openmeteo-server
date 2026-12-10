package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"openmeteo-server/internal/svcclient"
)

func TestPortsWithFences(t *testing.T) {
	// Ports as they arrive through the Read API (ids float64), zones as read from the database.
	ports := []map[string]any{{"id": 2.0, "name": "Cirebon"}, {"id": 1.0, "name": "Priok"}, {"id": int32(3), "name": "Anch"}}
	fences := map[int64]map[string]any{
		1: {"id": int32(10), "port_id": int32(1), "listed": true, "points": []any{[]any{-6.0, 106.0}}},
		3: {"id": int32(11), "port_id": int32(3), "listed": false, "points": []any{}},
	}
	got, _ := json.Marshal(portsWithFences(ports, fences))
	want := `[{"fence_id":null,"id":2,"listed":null,"name":"Cirebon","ring":null},` +
		`{"fence_id":10,"id":1,"listed":true,"name":"Priok","ring":[[-6,106]]},` +
		`{"fence_id":11,"id":3,"listed":false,"name":"Anch","ring":[]}]`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// remoteReader installs a RemoteReader over a fake collector answering h.
func remoteReader(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	SetReader(NewRemoteReader(svcclient.NewCollector(srv.URL, nil)))
	t.Cleanup(func() { SetReader(nil) })
}

func serve(t *testing.T, mux *http.ServeMux, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestETAThroughReadAPI(t *testing.T) {
	var fixQuery, portsQuery string
	remoteReader(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/eta/fix":
			fixQuery = r.URL.RawQuery
			w.Write([]byte(`null`))
		case "/read/eta/ports":
			portsQuery = r.URL.RawQuery
			if r.URL.Query().Get("prefix") == "zz%" {
				w.WriteHeader(500)
				w.Write([]byte(`{"error":"db down"}`))
				return
			}
			w.Write([]byte(`[{"name":"Tanjung Priok","category":"port","lat":-6.1,"lon":106.88,"locode":"IDTPP"}]`))
		default:
			http.NotFound(w, r)
		}
	})
	mux := http.NewServeMux()
	RegisterETA(mux, nil)

	if code, body := serve(t, mux, "/eta?asset=a1&to=-6,106"); code != 404 || body != `{"error":"No position stored for this asset yet"}` {
		t.Fatalf("no fix: %d %s", code, body)
	}
	if fixQuery != "asset=a1&minMovingKn=0.5" {
		t.Fatalf("fix query %q", fixQuery)
	}
	code, body := serve(t, mux, "/eta/ports?q=priok")
	if code != 200 || !strings.HasPrefix(body, `[{"code":"IDTPP","name":"Tanjung Priok","country":"ID","lat":-6.1,"lon":106.88,"category":"port"}`) {
		t.Fatalf("ports: %d %s", code, body)
	}
	if portsQuery != "contains=%25priok%25&prefix=priok%25" {
		t.Fatalf("ports query %q", portsQuery)
	}
	// A failed port search fails the request, as a failed query did.
	if code, body := serve(t, mux, "/eta/ports?q=zz"); code != 500 || body != `{"error":"db down"}` {
		t.Fatalf("ports error: %d %s", code, body)
	}
}

func TestGridStatsThroughReadAPI(t *testing.T) {
	remoteReader(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/stats/field":
			w.Write([]byte(`[{"type":"wind","points":3,"with_data":2,"oldest":"2026-11-20T00:00:00.000Z","newest":null}]`))
		default:
			http.NotFound(w, r)
		}
	})
	mux := http.NewServeMux()
	RegisterField(mux, nil)
	if code, body := serve(t, mux, "/field/stats"); code != 200 ||
		body != `[{"type":"wind","points":3,"with_data":2,"oldest":"2026-11-20T00:00:00.000Z","newest":null}]` {
		t.Fatalf("field stats: %d %s", code, body)
	}
	// The collector's status reaches the client.
	if code, _ := serve(t, mux, "/tides/stats"); code != 404 {
		t.Fatalf("tide stats: %d", code)
	}
}

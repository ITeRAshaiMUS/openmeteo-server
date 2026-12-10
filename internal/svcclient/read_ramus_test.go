package svcclient

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestReadRamus(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.EscapedPath() {
		case "/read/ramus/status":
			w.Write([]byte(`{"runs":[{"id":1}],"assets":null}`))
		case "/read/ramus/positions":
			if q.Get("at") != "2026-11-20T06:00:00.5Z" {
				t.Errorf("positions at %q", q.Get("at"))
			}
			w.Write([]byte(`[{"asset_id":"a1","fixes":[{"time":"2026-11-20T06:00:00+00:00","data":{"latitude":-6.06}}],"device_count":2}]`))
		case "/read/ramus/assets/a%2Fb":
			w.Write([]byte("null\n"))
		case "/read/ramus/assets/a1":
			w.Write([]byte(`{"asset":{"asset_id":"a1","metadata":{"x":1}},"devices":[{"name":"GPS"}],"latest":null}`))
		case "/read/ramus/assets/a1/readings":
			if q.Get("from") != "2026-11-20T00:00:00Z" || q.Get("to") != "2026-11-20T03:00:00Z" || q.Get("limit") != "50000" {
				t.Errorf("readings query %v", q)
			}
			if q.Get("section") == "" {
				w.Write([]byte(`null`))
				return
			}
			if q.Get("section") != "rpm,gps" {
				t.Errorf("sections %q", q.Get("section"))
			}
			w.Write([]byte(`[{"section":"rpm","time":"2026-11-20T01:00:00.000Z","data":{"rpm":900}}]`))
		case "/read/ramus/assets/a1/track":
			if q.Get("from") != "2026-11-20T00:00:00Z" || q.Get("to") != "2026-11-20T03:00:00Z" {
				t.Errorf("track query %v", q)
			}
			w.Write([]byte(`[]`))
		default:
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"db down"}`))
		}
	})
	c := NewCollector(srv.URL, nil)
	ctx := context.Background()

	st, err := c.RamusStatus(ctx)
	if err != nil || len(st.Runs) != 1 || st.Runs[0]["id"] != float64(1) || st.Assets == nil {
		t.Fatalf("status %+v %v", st, err)
	}

	at := time.Date(2026, 11, 20, 13, 0, 0, 5e8, time.FixedZone("WIB", 7*3600))
	pos, err := c.RamusPositions(ctx, at)
	if err != nil || len(pos) != 1 {
		t.Fatalf("positions %v %v", pos, err)
	}
	// fixes are decoded JSON, as from json_agg in-process: []any of map[string]any.
	fix := pos[0]["fixes"].([]any)[0].(map[string]any)
	if fix["data"].(map[string]any)["latitude"] != -6.06 || pos[0]["device_count"] != float64(2) {
		t.Fatalf("positions %v", pos)
	}

	if a, err := c.RamusAsset(ctx, "a/b"); err != nil || a != nil {
		t.Fatalf("missing asset %v %v", a, err)
	}
	a, err := c.RamusAsset(ctx, "a1")
	if err != nil || a == nil || a.Asset["asset_id"] != "a1" || len(a.Devices) != 1 || a.Latest == nil || a.Sections == nil {
		t.Fatalf("asset %+v %v", a, err)
	}

	from, to := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	rs, err := c.RamusReadings(ctx, "a1", []string{"rpm", "gps"}, from, to, 50000)
	if err != nil || len(rs) != 1 || rs[0]["data"].(map[string]any)["rpm"] != float64(900) {
		t.Fatalf("readings %v %v", rs, err)
	}
	if rs, err := c.RamusReadings(ctx, "a1", nil, from, to, 50000); err != nil || rs == nil || len(rs) != 0 {
		t.Fatalf("readings null %v %v", rs, err)
	}
	if tr, err := c.RamusTrack(ctx, "a1", from, to); err != nil || tr == nil || len(tr) != 0 {
		t.Fatalf("track %v %v", tr, err)
	}

	var se *StatusError
	if _, err := c.RamusTrack(ctx, "zz", from, to); !errors.As(err, &se) || se.Status != 500 || se.Message != "db down" {
		t.Fatalf("error %v", err)
	}
}

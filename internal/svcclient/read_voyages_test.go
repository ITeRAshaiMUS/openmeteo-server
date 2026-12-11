package svcclient

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

func TestReadVoyages(t *testing.T) {
	var query string
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		switch r.URL.Path {
		case "/read/voyages":
			w.Write([]byte(`null`))
		case "/read/voyages/7":
			w.Write([]byte(`{"id":7,"asset_name":"KM Satu","to":{"call_id":2,"port_name":"Priok"},"distance_nm":85.2}`))
		case "/read/voyages/8":
			w.Write([]byte(`null`))
		case "/read/voyages/7/points":
			w.Write([]byte(`[{"ts":"2026-11-20T00:00:00.000Z","dist_to_go_nm":null,"time_to_go_min":60,"features":{"sog_kn":8.5}}]`))
		case "/read/voyages/stops":
			w.Write([]byte(`[{"call_id":3,"departed_ts":null}]`))
		case "/read/voyages/events":
			w.Write([]byte(`[{"id":1,"kind":"arrived","ts":"2026-11-20T09:00:00.123456Z","to_name":"Priok"}]`))
		default:
			http.NotFound(w, r)
		}
	})
	c := NewCollector(srv.URL, nil)
	ctx := context.Background()

	from := time.Date(2026, 11, 20, 7, 0, 0, 0, time.FixedZone("WIB", 7*3600))
	list, err := c.Voyages(ctx, readstore.VoyageFilter{AssetID: "a 1", From: &from, Status: "arrived", Limit: 5})
	if err != nil || list == nil || len(list) != 0 || query != "asset=a+1&from=2026-11-20T00%3A00%3A00Z&limit=5&status=arrived" {
		t.Fatalf("list: %v %v %q", list, err, query)
	}
	if _, err := c.Voyages(ctx, readstore.VoyageFilter{}); err != nil || query != "" {
		t.Fatalf("no filter: %v %q", err, query)
	}
	v, err := c.Voyage(ctx, 7)
	if err != nil || v == nil || v.To == nil || *v.To.PortName != "Priok" || *v.DistanceNm != 85.2 {
		t.Fatalf("one: %+v %v", v, err)
	}
	if v, err := c.Voyage(ctx, 8); err != nil || v != nil {
		t.Fatalf("missing: %+v %v", v, err)
	}
	pts, err := c.VoyagePoints(ctx, 7)
	if err != nil || len(pts) != 1 || string(pts[0].Features) != `{"sog_kn":8.5}` {
		t.Fatalf("points: %+v %v", pts, err)
	}
	stops, err := c.UnknownStops(ctx)
	if err != nil || len(stops) != 1 || stops[0].CallID != 3 || stops[0].DepartedTs != nil {
		t.Fatalf("stops: %+v %v", stops, err)
	}
	events, err := c.VoyageEvents(ctx, from)
	if err != nil || len(events) != 1 || *events[0].ToName != "Priok" || events[0].Ts.Nanosecond() != 123456000 || query != "since=2026-11-20T00%3A00%3A00Z" {
		t.Fatalf("events: %+v %v %q", events, err, query)
	}
	// An error (an older collector: 404) is passed on.
	var se *StatusError
	if _, err := c.VoyagePoints(ctx, 9); !errors.As(err, &se) || se.Status != 404 {
		t.Fatalf("old collector: %v", err)
	}
}

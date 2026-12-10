package svcclient

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestReadPortsEtaStats(t *testing.T) {
	var gotQuery map[string]string
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/read/ports":
			w.Write([]byte(`{"ports":null,"lastImport":null}`))
		case "/read/ports/7":
			w.Write([]byte(`{"id":7,"wpi":{"Harbor Size":"L"}}`))
		case "/read/ports/8":
			w.Write([]byte(`null`))
		case "/read/eta/fix":
			gotQuery = map[string]string{"asset": q.Get("asset"), "minMovingKn": q.Get("minMovingKn")}
			if q.Get("asset") == "none" {
				w.Write([]byte(`null`))
				return
			}
			w.Write([]byte(`{"time":"2026-11-20T06:00:00.123456789+07:00","lat":-6,"lon":106,"speed":1.5,"avg":null,"name":"a&b"}`))
		case "/read/eta/ports":
			gotQuery = map[string]string{"contains": q.Get("contains"), "prefix": q.Get("prefix")}
			w.Write([]byte(`[]`))
		case "/read/stats/field":
			w.Write([]byte(`null`))
		case "/read/stats/tides":
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"no table"}`))
		default:
			http.NotFound(w, r)
		}
	})
	c := NewCollector(srv.URL, nil)
	ctx := context.Background()

	list, err := c.Ports(ctx)
	if err != nil || list.Ports == nil || len(list.Ports) != 0 || list.LastImport != nil {
		t.Fatalf("ports: %#v %v", list, err)
	}
	row, err := c.Port(ctx, 7)
	if err != nil || row["id"] != 7.0 || row["wpi"].(map[string]any)["Harbor Size"] != "L" {
		t.Fatalf("port: %v %v", row, err)
	}
	if row, err := c.Port(ctx, 8); err != nil || row != nil {
		t.Fatalf("missing port: %v %v", row, err)
	}

	fix, err := c.EtaFix(ctx, "a 1&x", 0.5)
	want := time.Date(2026, 11, 19, 23, 0, 0, 123456789, time.UTC)
	if err != nil || fix == nil || !fix.Time.Equal(want) || fix.Speed == nil || *fix.Speed != 1.5 || fix.Avg != nil || fix.Name != "a&b" {
		t.Fatalf("fix: %+v %v", fix, err)
	}
	if gotQuery["asset"] != "a 1&x" || gotQuery["minMovingKn"] != "0.5" {
		t.Fatalf("fix query: %v", gotQuery)
	}
	if fix, err := c.EtaFix(ctx, "none", 0.5); err != nil || fix != nil {
		t.Fatalf("no fix: %v %v", fix, err)
	}
	ports, err := c.EtaPorts(ctx, `%a\_b%`, "a%")
	if err != nil || ports == nil || gotQuery["contains"] != `%a\_b%` || gotQuery["prefix"] != "a%" {
		t.Fatalf("eta ports: %v %v %v", ports, err, gotQuery)
	}

	if stats, err := c.FieldStats(ctx); err != nil || stats == nil {
		t.Fatalf("field stats: %v %v", stats, err)
	}
	var se *StatusError
	if _, err := c.TideStats(ctx); !errors.As(err, &se) || se.Status != 500 || se.Message != "no table" {
		t.Fatalf("tide stats: %v", err)
	}
}

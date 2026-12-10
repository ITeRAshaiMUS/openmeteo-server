package svcclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"openmeteo-server/internal/field"
	"openmeteo-server/internal/readstore"
)

func TestReadAlerts(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("%s auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if r.Method != http.MethodGet {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		q := r.URL.Query()
		switch r.URL.EscapedPath() {
		case "/read/weather/peaks":
			if q.Get("location") != "3,1" || q.Get("metric") != "wind_speed_10m" || q.Get("op") != ">=" || q.Get("threshold") != "40.5" ||
				q.Get("from") != "2026-12-10T07:00:00Z" || q.Get("to") != "2026-12-11T07:42:13.5Z" {
				t.Errorf("peaks query %v", q)
			}
			w.Write([]byte(`[{"locationId":3,"first":"2026-12-10T09:00:00Z","peak":41.5,"peakTime":"2026-12-10T10:00:00Z"},{"locationId":1,"first":null,"peak":null,"peakTime":null}]`))
		case "/read/assets/values":
			if q.Get("metric") != "asset_speed" || q.Get("asset") != "a1" {
				t.Errorf("values query %v", q)
			}
			w.Write([]byte(`[{"asset_id":"a1","name":"KM Satu","lat":-6.5,"lon":null,"value":12.5}]`))
		case "/read/assets/identities":
			w.Write([]byte(`null`))
		case "/read/ramus/assets/a%2F1/fixes":
			if q.Get("since") != "2026-12-10T08:00:00.123Z" {
				t.Errorf("fixes since %q", q.Get("since"))
			}
			w.Write([]byte(`[{"time":"2026-12-10T09:00:00.123456Z","lat":-6.5,"lon":106.8,"speed":null,"heading":90}]`))
		case "/read/ramus/assets/a1/fixes":
			if _, ok := q["since"]; ok {
				t.Errorf("latest fix sent since")
			}
			w.Write([]byte(`[]`))
		default:
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"db down"}`))
		}
	})
	c := NewCollector(srv.URL, nil)
	c.SetToken("tok")
	ctx := context.Background()

	peaks, err := c.WeatherPeaks(ctx, readstore.PeakQuery{LocationIDs: []int{3, 1}, Metric: "wind_speed_10m", Op: ">=", Threshold: 40.5,
		From: time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 11, 14, 42, 13, 5e8, time.FixedZone("WIB", 7*3600))})
	if err != nil || len(peaks) != 2 || peaks[0].Peak == nil || *peaks[0].Peak != 41.5 || !peaks[0].PeakTime.Equal(time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)) || peaks[1].First != nil {
		t.Fatalf("peaks %+v %v", peaks, err)
	}
	// No location: nothing to ask (but a bad metric is still an error).
	if p, err := c.WeatherPeaks(ctx, readstore.PeakQuery{Metric: "thunderstorm", Op: ">="}); err != nil || p == nil || len(p) != 0 {
		t.Fatalf("empty %v %v", p, err)
	}
	if _, err := c.WeatherPeaks(ctx, readstore.PeakQuery{Metric: "weather_code", Op: ">="}); err == nil {
		t.Fatal("bad metric accepted")
	}

	a1 := "a1"
	vals, err := c.AssetMetricValues(ctx, "asset_speed", &a1)
	if err != nil || len(vals) != 1 || vals[0].Name != "KM Satu" || *vals[0].Lat != -6.5 || vals[0].Lon != nil || *vals[0].Value != 12.5 {
		t.Fatalf("values %+v %v", vals, err)
	}
	ids, err := c.AssetIdentities(ctx)
	if err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("identities %v %v", ids, err)
	}
	since := time.Date(2026, 12, 10, 8, 0, 0, 123e6, time.UTC)
	fixes, err := c.GPSFixes(ctx, "a/1", &since)
	if err != nil || len(fixes) != 1 || fixes[0].Time.Nanosecond() != 123456000 || *fixes[0].Heading != 90 || fixes[0].Speed != nil {
		t.Fatalf("fixes %+v %v", fixes, err)
	}
	if fixes, err := c.GPSFixes(ctx, "a1", nil); err != nil || fixes == nil || len(fixes) != 0 {
		t.Fatalf("latest %v %v", fixes, err)
	}
	_, err = c.GPSFixes(ctx, "zzz", nil)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 500 || se.Message != "db down" {
		t.Fatalf("error %v", err)
	}
}

func TestFieldSeries(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "POST /field/series" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("request %s %s auth %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		var body struct {
			Type   string        `json:"type"`
			Points []field.Point `json:"points"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Type != "waves" || len(body.Points) != 2 || body.Points[1].Lon != 106.5 {
			t.Errorf("body %+v %v", body, err)
		}
		w.Write([]byte(`[{"Lat":-6,"Lon":106.5,"Start":1765328400,"Values":[1.2,null],"Dirs":[90,null]}]`))
	})
	c := NewCollector(srv.URL, nil)
	c.SetToken("tok")
	series, err := c.FieldSeries(context.Background(), field.Waves, []field.Point{{Lat: -6, Lon: 106}, {Lat: -6, Lon: 106.5}})
	if err != nil || len(series) != 1 || series[0].Start != 1765328400 || *series[0].Values[0] != 1.2 || series[0].Values[1] != nil {
		t.Fatalf("series %+v %v", series, err)
	}
}

func TestReadAlertsUnavailable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	_, err := NewCollector(dead.URL, nil).AssetIdentities(context.Background())
	var ue *UnavailableError
	if !errors.As(err, &ue) || ue.Service != "collector" {
		t.Fatalf("want UnavailableError, got %T %v", err, err)
	}
}

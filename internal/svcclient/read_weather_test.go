package svcclient

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestWeatherReads(t *testing.T) {
	queries := map[string]string{}
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		queries[r.URL.Path] = r.URL.RawQuery
		switch r.URL.Path {
		case "/read/weather/summary":
			w.Write([]byte(`[{"location_id":2,"reading_count":24,"last_fetched_at":"2026-11-20T07:30:00.123Z"},{"location_id":5,"reading_count":1,"last_fetched_at":null}]`))
		case "/read/collection-runs", "/read/weather/daily":
			w.Write([]byte(`[]`))
		case "/read/weather/readings":
			w.Write([]byte(`[{"time":"2026-11-19T06:00:00.000Z","temperature_2m":20.25,"weather_code":3}]`))
		case "/read/weather/nearest":
			w.Write([]byte(`null`))
		case "/read/weather/at":
			w.Write([]byte(`{"range":{"min":null,"max":null},"readings":null}`))
		case "/read/weather/days":
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"time zone \"X\" not recognized"}`))
		default:
			http.NotFound(w, r)
		}
	})
	c := NewCollector(srv.URL, nil)
	ctx := context.Background()

	sum, err := c.WeatherSummary(ctx)
	if err != nil || len(sum) != 2 || sum[0].ReadingCount != 24 || *sum[0].LastFetchedAt != "2026-11-20T07:30:00.123Z" || sum[1].LastFetchedAt != nil {
		t.Fatalf("summary %+v %v", sum, err)
	}
	if rows, err := c.CollectionRuns(ctx, 7, 20); err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("runs %v %v", rows, err)
	}
	if q := queries["/read/collection-runs"]; q != "limit=20&location=7" {
		t.Errorf("runs query %q", q)
	}

	from := time.Date(2026, 11, 19, 13, 0, 0, 500, time.FixedZone("WIB", 7*3600))
	rows, err := c.WeatherReadings(ctx, 1, &from, nil)
	if err != nil || len(rows) != 1 || rows[0]["temperature_2m"] != 20.25 {
		t.Fatalf("readings %v %v", rows, err)
	}
	if q := queries["/read/weather/readings"]; q != "from=2026-11-19T06%3A00%3A00.0000005Z&location=1" {
		t.Errorf("readings query %q", q)
	}

	if _, err := c.WeatherDaily(ctx, 3, "Asia/Jakarta", 365); err != nil {
		t.Fatal(err)
	}
	if q := queries["/read/weather/daily"]; q != "days=365&location=3&tz=Asia%2FJakarta" {
		t.Errorf("daily query %q", q)
	}

	if row, err := c.WeatherNearest(ctx, 1); err != nil || row != nil {
		t.Fatalf("nearest %v %v", row, err)
	}

	at, err := c.WeatherAt(ctx, time.Date(2026, 11, 19, 13, 20, 0, 0, time.UTC))
	if err != nil || at.Readings == nil || len(at.Readings) != 0 || at.Range["min"] != nil {
		t.Fatalf("at %+v %v", at, err)
	}
	if q := queries["/read/weather/at"]; q != "at=2026-11-19T13%3A20%3A00Z" {
		t.Errorf("at query %q", q)
	}

	_, err = c.WeatherDays(ctx, "2026-11-18", "2026-11-22", "X")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 500 || se.Message != `time zone "X" not recognized` {
		t.Fatalf("days error %#v", err)
	}
	if q := queries["/read/weather/days"]; q != "from=2026-11-18&to=2026-11-22&tz=X" {
		t.Errorf("days query %q", q)
	}
}

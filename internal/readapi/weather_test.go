package readapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

type fakeWeather struct {
	readstore.Reader
	got     []any
	nearest readstore.Row
	err     error
}

func (f *fakeWeather) WeatherSummary(context.Context) ([]readstore.WeatherSummary, error) {
	last := "2026-11-20T07:30:00.123Z"
	return []readstore.WeatherSummary{{LocationID: 2, ReadingCount: 24, LastFetchedAt: &last}}, f.err
}

func (f *fakeWeather) CollectionRuns(_ context.Context, id, limit int) ([]readstore.Row, error) {
	f.got = []any{id, limit}
	return []readstore.Row{}, f.err
}

func (f *fakeWeather) WeatherReadings(_ context.Context, id int, from, to *time.Time) ([]readstore.Row, error) {
	f.got = []any{id, from, to}
	return []readstore.Row{{"time": "2026-11-19T06:00:00.000Z"}}, f.err
}

func (f *fakeWeather) WeatherDaily(_ context.Context, id int, tz string, days int) ([]readstore.Row, error) {
	f.got = []any{id, tz, days}
	return []readstore.Row{}, f.err
}

func (f *fakeWeather) WeatherNearest(_ context.Context, id int) (readstore.Row, error) {
	f.got = []any{id}
	return f.nearest, f.err
}

func (f *fakeWeather) WeatherAt(_ context.Context, at time.Time) (readstore.WeatherAt, error) {
	f.got = []any{at}
	return readstore.WeatherAt{Range: readstore.Row{"min": nil, "max": nil}, Readings: []readstore.Row{}}, f.err
}

func (f *fakeWeather) WeatherDays(_ context.Context, from, to, tz string) ([]readstore.WeatherDay, error) {
	f.got = []any{from, to, tz}
	return []readstore.WeatherDay{{Day: "2026-11-19", N: 22}}, f.err
}

func TestWeatherRoutes(t *testing.T) {
	f := &fakeWeather{}
	cases := []struct{ path, body string }{
		{"/read/weather/summary", `[{"location_id":2,"reading_count":24,"last_fetched_at":"2026-11-20T07:30:00.123Z"}]`},
		{"/read/collection-runs?location=1", `[]`},
		{"/read/weather/readings?location=1", `[{"time":"2026-11-19T06:00:00.000Z"}]`},
		{"/read/weather/daily?location=3&tz=&days=365", `[]`},
		{"/read/weather/nearest?location=1", `null`},
		{"/read/weather/at?at=2026-11-19T13:20:00Z", `{"range":{"max":null,"min":null},"readings":[]}`},
		{"/read/weather/days?from=2026-11-18&to=2026-11-22&tz=Asia/Jakarta", `[{"day":"2026-11-19","n":22}]`},
	}
	for _, c := range cases {
		if code, body := get(t, f, c.path); code != 200 || body != c.body {
			t.Errorf("%s: %d %s", c.path, code, body)
		}
	}

	get(t, f, "/read/collection-runs?location=1")
	if f.got[0] != 1 || f.got[1] != 20 {
		t.Errorf("runs default limit: %v", f.got)
	}
	get(t, f, "/read/weather/readings?location=4&from=2026-11-19T06:00:00.5Z")
	if from := f.got[1].(*time.Time); f.got[0] != 4 || from == nil || from.Nanosecond() != 5e8 || f.got[2].(*time.Time) != nil {
		t.Errorf("readings: %v", f.got)
	}
	get(t, f, "/read/weather/daily?location=3&tz=Nowhere/City")
	if f.got[1] != "Nowhere/City" || f.got[2] != 14 {
		t.Errorf("daily: %v", f.got)
	}
	f.nearest = readstore.Row{"time": "2026-11-20T06:00:00.000Z", "location_id": 1}
	if _, body := get(t, f, "/read/weather/nearest?location=1"); body != `{"location_id":1,"time":"2026-11-20T06:00:00.000Z"}` {
		t.Errorf("nearest: %s", body)
	}
}

func TestWeatherRouteErrors(t *testing.T) {
	f := &fakeWeather{}
	for _, path := range []string{
		"/read/collection-runs",
		"/read/weather/readings?location=x",
		"/read/weather/readings?location=1&from=yesterday",
		"/read/weather/daily?location=1&days=many",
		"/read/weather/at",
		"/read/weather/days?from=2026-11-18",
	} {
		if code, _ := get(t, f, path); code != 400 {
			t.Errorf("%s: %d", path, code)
		}
	}
	f.err = errors.New(`time zone "Nowhere/City" not recognized`)
	if code, body := get(t, f, "/read/weather/days?from=a&to=b&tz=Nowhere/City"); code != 500 || body != `{"error":"time zone \"Nowhere/City\" not recognized"}` {
		t.Errorf("query error: %d %s", code, body)
	}
}

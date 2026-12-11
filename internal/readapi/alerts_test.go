package readapi

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

// alertFake is a Reader (nil: panics) that also implements readstore.AlertReader.
type alertFake struct {
	readstore.Reader
	peaks   readstore.PeakQuery
	metric  string
	asset   *string
	fixesID string
	since   *time.Time
	err     error
}

func (f *alertFake) WeatherPeaks(_ context.Context, q readstore.PeakQuery) ([]readstore.WeatherPeak, error) {
	f.peaks = q
	first := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	peak := 41.5
	return []readstore.WeatherPeak{{LocationID: 3, First: &first, Peak: &peak, PeakTime: &first}, {LocationID: 1}}, f.err
}

func (f *alertFake) AssetMetricValues(_ context.Context, metric string, asset *string) ([]readstore.AssetValue, error) {
	f.metric, f.asset = metric, asset
	v := 12.5
	return []readstore.AssetValue{{AssetID: "a1", Name: "KM Satu", Value: &v}}, f.err
}

func (f *alertFake) AssetIdentities(context.Context) ([]readstore.AssetIdentity, error) {
	d := "Citra 55"
	return []readstore.AssetIdentity{{AssetID: "a1", Display: &d}}, f.err
}

func (f *alertFake) GPSFixes(_ context.Context, id string, since *time.Time) ([]readstore.GPSFix, error) {
	f.fixesID, f.since = id, since
	lat := -6.5
	return []readstore.GPSFix{{Time: time.Date(2026, 12, 10, 9, 0, 0, 123456000, time.UTC), Lat: &lat}}, f.err
}

func (f *alertFake) VoyageEvents(_ context.Context, since time.Time) ([]readstore.VoyageEvent, error) {
	f.since = &since
	return []readstore.VoyageEvent{{ID: 1, Kind: "departed", VoyageID: 7, AssetID: "a1", AssetName: "KM Satu",
		Ts: time.Date(2026, 12, 10, 9, 0, 0, 123456000, time.UTC)}}, f.err
}

func TestWeatherPeaks(t *testing.T) {
	f := &alertFake{}
	code, body := get(t, f, "/read/weather/peaks?location=3&location=1,2&metric=wind_speed_10m&op=%3E%3D&threshold=40&from=2026-12-10T07:00:00Z&to=2026-12-11T07:42:00.5Z")
	if code != 200 || body != `[{"locationId":3,"first":"2026-12-10T09:00:00Z","peak":41.5,"peakTime":"2026-12-10T09:00:00Z"},{"locationId":1,"first":null,"peak":null,"peakTime":null}]` {
		t.Fatalf("got %d %s", code, body)
	}
	want := readstore.PeakQuery{LocationIDs: []int{3, 1, 2}, Metric: "wind_speed_10m", Op: ">=", Threshold: 40,
		From: time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 11, 7, 42, 0, 5e8, time.UTC)}
	if !reflect.DeepEqual(f.peaks, want) {
		t.Fatalf("query %+v", f.peaks)
	}
	for _, path := range []string{
		"/read/weather/peaks?location=1&metric=weather_code&op=%3E%3D&from=2026-12-10T07:00:00Z&to=2026-12-11T07:00:00Z",
		"/read/weather/peaks?location=1&metric=temperature_2m;drop&op=%3C%3D&from=2026-12-10T07:00:00Z&to=2026-12-11T07:00:00Z",
		"/read/weather/peaks?location=1&metric=thunderstorm&op=%3C&from=2026-12-10T07:00:00Z&to=2026-12-11T07:00:00Z",
		"/read/weather/peaks?location=x&metric=thunderstorm&op=%3E%3D&from=2026-12-10T07:00:00Z&to=2026-12-11T07:00:00Z",
		"/read/weather/peaks?location=1&metric=thunderstorm&op=%3E%3D&from=2026-12-10T07:00:00Z",
		"/read/weather/peaks?location=1&metric=precipitation&op=%3E%3D&threshold=lots&from=2026-12-10T07:00:00Z&to=2026-12-11T07:00:00Z",
	} {
		if code, body := get(t, &alertFake{}, path); code != 400 {
			t.Errorf("%s: %d %s, want 400", path, code, body)
		}
	}
	if code, body := get(t, &alertFake{err: errors.New("db down")}, "/read/weather/peaks?location=1&metric=thunderstorm&op=%3E%3D&from=2026-12-10T07:00:00Z&to=2026-12-11T07:00:00Z"); code != 500 || body != `{"error":"db down"}` {
		t.Fatalf("error: %d %s", code, body)
	}
}

func TestAssetValuesAndIdentities(t *testing.T) {
	f := &alertFake{}
	code, body := get(t, f, "/read/assets/values?metric=asset_speed&asset=a1")
	if code != 200 || body != `[{"asset_id":"a1","name":"KM Satu","lat":null,"lon":null,"value":12.5}]` || f.metric != "asset_speed" || f.asset == nil || *f.asset != "a1" {
		t.Fatalf("got %d %s (%s %v)", code, body, f.metric, f.asset)
	}
	if code, _ := get(t, f, "/read/assets/values?metric=asset_wave"); code != 200 || f.asset != nil {
		t.Fatalf("all assets: %d %v", code, f.asset)
	}
	if code, _ := get(t, f, "/read/assets/values"); code != 400 {
		t.Fatalf("no metric: %d", code)
	}
	code, body = get(t, f, "/read/assets/identities")
	if code != 200 || body != `[{"asset_id":"a1","name":null,"display":"Citra 55"}]` {
		t.Fatalf("identities %d %s", code, body)
	}
}

func TestGPSFixes(t *testing.T) {
	f := &alertFake{}
	code, body := get(t, f, "/read/ramus/assets/a%2F1/fixes?since=2026-12-10T08:00:00.123Z")
	if code != 200 || body != `[{"time":"2026-12-10T09:00:00.123456Z","lat":-6.5,"lon":null,"speed":null,"heading":null}]` {
		t.Fatalf("got %d %s", code, body)
	}
	if f.fixesID != "a/1" || f.since == nil || !f.since.Equal(time.Date(2026, 12, 10, 8, 0, 0, 123e6, time.UTC)) {
		t.Fatalf("id %q since %v", f.fixesID, f.since)
	}
	if code, _ := get(t, f, "/read/ramus/assets/a1/fixes"); code != 200 || f.since != nil {
		t.Fatalf("latest: %d %v", code, f.since)
	}
	if code, _ := get(t, f, "/read/ramus/assets/a1/fixes?since=yesterday"); code != 400 {
		t.Fatalf("bad since: %d", code)
	}
}

// A Reader without AlertReader (the backend's remote reader) serves no alert routes.
func TestAlertRoutesNeedAlertReader(t *testing.T) {
	if code, _ := get(t, &fakeReader{}, "/read/assets/identities"); code != 404 {
		t.Fatalf("identities without AlertReader: %d", code)
	}
}

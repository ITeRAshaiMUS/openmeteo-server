package readapi

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

type voyageReader struct {
	readstore.Reader
	filter readstore.VoyageFilter
	id     int64
	fail   error
}

func (f *voyageReader) Voyages(_ context.Context, q readstore.VoyageFilter) ([]readstore.Voyage, error) {
	f.filter = q
	return []readstore.Voyage{}, f.fail
}

func (f *voyageReader) Voyage(_ context.Context, id int64) (*readstore.Voyage, error) {
	f.id = id
	if id != 7 {
		return nil, f.fail
	}
	return &readstore.Voyage{ID: 7, AssetID: "a1", AssetName: "KM Satu", From: readstore.VoyageCall{CallID: 1, Kind: "unknown"},
		DepartTs: "2026-11-20T00:00:00.000Z", Status: "underway"}, nil
}

func (f *voyageReader) VoyagePoints(_ context.Context, id int64) ([]readstore.VoyagePoint, error) {
	f.id = id
	return []readstore.VoyagePoint{{Ts: "2026-11-20T00:00:00.000Z", TimeToGoMin: 60, Features: []byte(`{"sog_kn": 8.5}`)}}, f.fail
}

func (f *voyageReader) UnknownStops(context.Context) ([]readstore.UnknownStop, error) {
	return []readstore.UnknownStop{{CallID: 3, AssetID: "a1", AssetName: "KM Satu", ArrivedTs: "2026-11-20T00:00:00.000Z"}}, f.fail
}

func TestVoyageRoutes(t *testing.T) {
	f := &voyageReader{}
	code, body := get(t, f, "/read/voyages?asset=a1&from=2026-11-20T00:00:00Z&to=2026-11-21T00:00:00Z&status=arrived&limit=5")
	from, to := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	want := readstore.VoyageFilter{AssetID: "a1", From: &from, To: &to, Status: "arrived", Limit: 5}
	if code != 200 || body != `[]` || !reflect.DeepEqual(f.filter, want) {
		t.Fatalf("list: %d %s %+v", code, body, f.filter)
	}
	if code, _ := get(t, f, "/read/voyages"); code != 200 || f.filter != (readstore.VoyageFilter{}) {
		t.Fatalf("no filter: %d %+v", code, f.filter)
	}
	if code, body := get(t, f, "/read/voyages/7"); code != 200 || f.id != 7 ||
		body != `{"id":7,"asset_id":"a1","asset_name":"KM Satu","from":{"call_id":1,"kind":"unknown","port_key":null,"port_name":null,"lat":0,"lon":0},`+
			`"to":null,"depart_ts":"2026-11-20T00:00:00.000Z","arrive_ts":null,"distance_nm":null,"duration_min":null,"status":"underway",`+
			`"max_gap_min":0,"usable":false,"unusable_reason":null,"queue_min":null}` {
		t.Fatalf("one: %d %s", code, body)
	}
	if code, body := get(t, f, "/read/voyages/8"); code != 200 || body != `null` {
		t.Fatalf("missing: %d %s", code, body)
	}
	if code, body := get(t, f, "/read/voyages/8/points"); code != 200 || f.id != 8 ||
		body != `[{"ts":"2026-11-20T00:00:00.000Z","dist_to_go_nm":null,"time_to_go_min":60,"features":{"sog_kn":8.5}}]` {
		t.Fatalf("points: %d %s", code, body)
	}
	if code, body := get(t, f, "/read/voyages/stops"); code != 200 ||
		body != `[{"call_id":3,"asset_id":"a1","asset_name":"KM Satu","lat":0,"lon":0,"arrived_ts":"2026-11-20T00:00:00.000Z","departed_ts":null}]` {
		t.Fatalf("stops: %d %s", code, body)
	}
	for _, path := range []string{"/read/voyages?from=x", "/read/voyages?to=x", "/read/voyages?limit=x", "/read/voyages/x", "/read/voyages/x/points"} {
		if code, _ := get(t, f, path); code != 400 {
			t.Errorf("%s: %d, want 400", path, code)
		}
	}
	f.fail = errors.New("db down")
	for _, path := range []string{"/read/voyages", "/read/voyages/stops", "/read/voyages/8", "/read/voyages/8/points"} {
		if code, _ := get(t, f, path); code != 500 {
			t.Errorf("%s: %d, want 500", path, code)
		}
	}
}

func TestVoyageEventsRoute(t *testing.T) {
	f := &alertFake{}
	code, body := get(t, f, "/read/voyages/events?since=2026-12-10T08:00:00.5Z")
	if code != 200 || body != `[{"id":1,"kind":"departed","voyage_id":7,"asset_id":"a1","asset_name":"KM Satu","ts":"2026-12-10T09:00:00.123456Z",`+
		`"from_name":null,"to_name":null,"lat":null,"lon":null,"duration_min":null,"distance_nm":null}]` {
		t.Fatalf("got %d %s", code, body)
	}
	if f.since == nil || !f.since.Equal(time.Date(2026, 12, 10, 8, 0, 0, 5e8, time.UTC)) {
		t.Fatalf("since %v", f.since)
	}
	for _, path := range []string{"/read/voyages/events", "/read/voyages/events?since=x"} {
		if code, _ := get(t, f, path); code != 400 {
			t.Errorf("%s: %d, want 400", path, code)
		}
	}
}

package readapi

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

type ramusFake struct {
	readstore.Reader
	at       time.Time
	id       string
	sections []string
	from, to time.Time
	limit    int
	asset    *readstore.RamusAsset
	err      error
}

func (f *ramusFake) RamusStatus(context.Context) (*readstore.RamusStatus, error) {
	return &readstore.RamusStatus{Runs: []readstore.Row{{"id": 2}}, Assets: []readstore.Row{}}, f.err
}

func (f *ramusFake) RamusPositions(_ context.Context, at time.Time) ([]readstore.Row, error) {
	f.at = at
	return []readstore.Row{{"asset_id": "a1", "fixes": nil}}, f.err
}

func (f *ramusFake) RamusAsset(_ context.Context, id string) (*readstore.RamusAsset, error) {
	f.id = id
	return f.asset, f.err
}

func (f *ramusFake) RamusReadings(_ context.Context, id string, sections []string, from, to time.Time, limit int) ([]readstore.Row, error) {
	f.id, f.sections, f.from, f.to, f.limit = id, sections, from, to, limit
	return []readstore.Row{}, f.err
}

func (f *ramusFake) RamusTrack(_ context.Context, id string, from, to time.Time) ([]readstore.Row, error) {
	f.id, f.from, f.to = id, from, to
	return []readstore.Row{{"time": "2026-11-20T01:00:00.000Z", "latitude": -6.1}}, f.err
}

func TestRamusRoutes(t *testing.T) {
	f := &ramusFake{}
	if code, body := get(t, f, "/read/ramus/status"); code != 200 || body != `{"runs":[{"id":2}],"assets":[]}` {
		t.Fatalf("status: %d %s", code, body)
	}

	if code, body := get(t, f, "/read/ramus/positions?at=2026-11-20T06:00:00.5Z"); code != 200 || body != `[{"asset_id":"a1","fixes":null}]` ||
		!f.at.Equal(time.Date(2026, 11, 20, 6, 0, 0, 5e8, time.UTC)) {
		t.Fatalf("positions: %d %s at %v", code, body, f.at)
	}
	if code, _ := get(t, f, "/read/ramus/positions"); code != 400 {
		t.Fatalf("positions without at: %d", code)
	}

	if code, body := get(t, f, "/read/ramus/assets/a%2Fb"); code != 200 || body != "null" || f.id != "a/b" {
		t.Fatalf("missing asset: %d %s id %q", code, body, f.id)
	}
	f.asset = &readstore.RamusAsset{Asset: readstore.Row{"asset_id": "a1"}, Devices: []readstore.Row{}, Latest: []readstore.Row{}, Sections: []readstore.Row{}}
	if code, body := get(t, f, "/read/ramus/assets/a1"); code != 200 ||
		body != `{"asset":{"asset_id":"a1"},"devices":[],"latest":[],"sections":[]}` {
		t.Fatalf("asset: %d %s", code, body)
	}

	code, _ := get(t, f, "/read/ramus/assets/a1/readings?section=rpm,%20gps&section=,fuel&from=2026-11-20T00:00:00Z&to=2026-11-20T03:00:00Z")
	if code != 200 || !reflect.DeepEqual(f.sections, []string{"rpm", "gps", "fuel"}) || f.limit != 5000 ||
		f.from.Hour() != 0 || f.to.Hour() != 3 {
		t.Fatalf("readings: %d %+v", code, f)
	}
	get(t, f, "/read/ramus/assets/a1/readings?from=2026-11-20T00:00:00Z&to=2026-11-20T03:00:00Z&limit=3")
	if f.limit != 3 || f.sections == nil || len(f.sections) != 0 {
		t.Fatalf("readings limit/sections: %d %#v", f.limit, f.sections)
	}
	if code, _ := get(t, f, "/read/ramus/assets/a1/readings?from=2026-11-20T00:00:00Z"); code != 400 {
		t.Fatalf("readings without to: %d", code)
	}

	if code, body := get(t, f, "/read/ramus/assets/a2/track?from=2026-11-20T01:00:00Z&to=2026-11-20T02:00:00Z"); code != 200 ||
		body != `[{"latitude":-6.1,"time":"2026-11-20T01:00:00.000Z"}]` || f.id != "a2" {
		t.Fatalf("track: %d %s", code, body)
	}
	if code, _ := get(t, f, "/read/ramus/assets/a2/track?to=2026-11-20T02:00:00Z"); code != 400 {
		t.Fatalf("track without from: %d", code)
	}

	f.err = errors.New("db down")
	if code, body := get(t, f, "/read/ramus/status"); code != 500 || body != `{"error":"db down"}` {
		t.Fatalf("error: %d %s", code, body)
	}
}

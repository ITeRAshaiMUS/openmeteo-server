package readapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"openmeteo-server/internal/datalog"
)

type datalogReader struct {
	fakeReader
	source string
	q      datalog.RowQuery
	err    error
}

func (f *datalogReader) DatalogRows(_ context.Context, source string, q datalog.RowQuery) (datalog.RowPage, error) {
	f.source, f.q = source, q
	v := datalog.NewValues()
	v.Set("z", 1.5)
	v.Set("a", nil)
	return datalog.RowPage{Columns: []datalog.Column{}, Rows: []datalog.Row{{Time: "t", EntityID: "a1", Values: v}}, Total: 3}, f.err
}

func (f *datalogReader) DatalogAssetEntities(context.Context) ([]datalog.Entity, error) {
	return []datalog.Entity{{ID: "a1", Name: "A"}}, f.err
}

func (f *datalogReader) DatalogWeatherLastTimes(context.Context) (map[string]string, error) {
	return map[string]string{"1": "2026-11-20T00:00:00.000Z"}, f.err
}

func TestDatalogRows(t *testing.T) {
	f := &datalogReader{}
	code, body := get(t, f, "/read/datalog/assets/rows?entity=a1&entity=a,2&from=2026-11-20T00:00:00.5Z&to=2026-11-20T06:00:00Z&limit=200000&offset=5")
	if code != 200 || body != `{"columns":[],"rows":[{"time":"t","entityId":"a1","values":{"z":1.5,"a":null}}],"total":3}` {
		t.Fatalf("got %d %s", code, body)
	}
	q := f.q
	if f.source != "assets" || len(q.EntityIDs) != 2 || q.EntityIDs[1] != "a,2" || q.Limit != 200000 || q.Offset != 5 ||
		!q.From.Equal(time.Date(2026, 11, 20, 0, 0, 0, 5e8, time.UTC)) || !q.To.Equal(time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC)) {
		t.Fatalf("query %s %+v", f.source, q)
	}
	for path, want := range map[string]int{
		"/read/datalog/nope/rows?from=2026-11-20T00:00:00Z&to=2026-11-20T00:00:00Z":            400,
		"/read/datalog/weather/rows?to=2026-11-20T00:00:00Z":                                   400,
		"/read/datalog/weather/rows?from=2026-11-20T00:00:00Z&to=2026-11-20T00:00:00Z&limit=x": 400,
	} {
		if code, body := get(t, f, path); code != want {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	f.err = errors.New(`value "1e+21" is out of range for type integer`)
	if code, body := get(t, f, "/read/datalog/weather/rows?from=2026-11-20T00:00:00Z&to=2026-11-20T00:00:00Z"); code != 500 ||
		body != `{"error":"value \"1e+21\" is out of range for type integer"}` {
		t.Fatalf("error: %d %s", code, body)
	}
}

func TestDatalogEntities(t *testing.T) {
	f := &datalogReader{}
	if code, body := get(t, f, "/read/datalog/assets/entities"); code != 200 ||
		body != `[{"id":"a1","name":"A","subtitle":null,"group":null,"lastTime":null,"lat":null,"lon":null}]` {
		t.Fatalf("entities %d %s", code, body)
	}
	if code, body := get(t, f, "/read/datalog/weather/last-times"); code != 200 || body != `{"1":"2026-11-20T00:00:00.000Z"}` {
		t.Fatalf("last times %d %s", code, body)
	}
}

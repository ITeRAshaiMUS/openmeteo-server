package svcclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"openmeteo-server/internal/datalog"
)

func TestDatalogRows(t *testing.T) {
	var query map[string][]string
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/datalog/assets/rows":
			query = r.URL.Query()
			w.Write([]byte(`{"columns":[{"key":"gps.speed","label":"Speed","unit":"kn","group":"GPS"}],` +
				`"rows":[{"time":"2026-11-20T00:00:00.000Z","entityId":"a1","values":{"z":1,"gps.speed":12.5,"a":null,"s":"x"}}],"total":9}`))
		case "/read/datalog/weather/rows":
			w.Write([]byte(`{"columns":null,"rows":null,"total":0}`))
		default:
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"value \"1e+21\" is out of range for type integer"}`))
		}
	})
	c := NewCollector(srv.URL, nil)
	from := time.Date(2026, 11, 20, 7, 0, 0, 123456789, time.FixedZone("WIB", 7*3600))
	q := datalog.RowQuery{EntityIDs: []string{"a1", "a&b"}, From: from, To: from.Add(time.Hour), Limit: 200000}
	page, err := c.DatalogRows(context.Background(), "assets", q)
	if err != nil {
		t.Fatal(err)
	}
	if got := query["entity"]; len(got) != 2 || got[1] != "a&b" {
		t.Fatalf("entity %v", got)
	}
	if query["from"][0] != "2026-11-20T00:00:00.123456789Z" || query["to"][0] != "2026-11-20T01:00:00.123456789Z" ||
		query["limit"][0] != "200000" || query["offset"][0] != "0" {
		t.Fatalf("query %v", query)
	}
	b, _ := json.Marshal(page)
	if want := `{"columns":[{"key":"gps.speed","label":"Speed","unit":"kn","group":"GPS"}],` +
		`"rows":[{"time":"2026-11-20T00:00:00.000Z","entityId":"a1","values":{"z":1,"gps.speed":12.5,"a":null,"s":"x"}}],"total":9}`; string(b) != want {
		t.Fatalf("page %s", b)
	}
	// null lists come back as [] (the public answer has arrays).
	page, err = c.DatalogRows(context.Background(), "weather", q)
	if err != nil || page.Columns == nil || page.Rows == nil {
		t.Fatalf("empty page %+v %v", page, err)
	}
	_, err = c.DatalogRows(context.Background(), "other", q)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 500 || se.Message != `value "1e+21" is out of range for type integer` {
		t.Fatalf("error %v", err)
	}
}

func TestDatalogEntities(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/datalog/assets/entities":
			w.Write([]byte(`[{"id":"a1","name":"A","subtitle":null,"group":"Co","lastTime":"2026-11-20T03:04:05.678Z","lat":-6.1,"lon":null}]`))
		case "/read/datalog/weather/last-times":
			w.Write([]byte(`null`))
		}
	})
	c := NewCollector(srv.URL, nil)
	list, err := c.DatalogAssetEntities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(list)
	if string(b) != `[{"id":"a1","name":"A","subtitle":null,"group":"Co","lastTime":"2026-11-20T03:04:05.678Z","lat":-6.1,"lon":null}]` {
		t.Fatalf("entities %s", b)
	}
	last, err := c.DatalogWeatherLastTimes(context.Background())
	if err != nil || last == nil || len(last) != 0 {
		t.Fatalf("last times %v %v", last, err)
	}
}

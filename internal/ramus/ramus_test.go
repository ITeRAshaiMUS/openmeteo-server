package ramus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"

	"openmeteo-server/internal/config"
)

func TestDayStartAndWindows(t *testing.T) {
	// 2024-01-01T00:00:00Z = 1704067200. Day start in UTC+7 is 17:00Z of the day before.
	const t0 = 1704067200.0
	if got := DayStart(t0, 0); got != t0 {
		t.Fatalf("DayStart UTC = %v", got)
	}
	if got := DayStart(t0, 7); got != t0-7*3600 {
		t.Fatalf("DayStart +7 = %v", got)
	}
	if got := DayStart(t0+17*3600, 7); got != t0+17*3600 {
		t.Fatalf("DayStart at boundary = %v", got)
	}
	// From 16:00Z to 18:30Z next day in UTC+7: boundaries at 17:00Z each day.
	from := t0 + 16*3600
	to := t0 + 86400 + 18*3600 + 1800
	w := DayWindows(from, to, 7, 10)
	want := [][2]float64{
		{from, t0 + 17*3600 - 1},
		{t0 + 17*3600, t0 + 86400 + 17*3600 - 1},
		{t0 + 86400 + 17*3600, to},
	}
	if !reflect.DeepEqual(w, want) {
		t.Fatalf("windows = %v, want %v", w, want)
	}
	if w := DayWindows(from, to, 7, 2); len(w) != 2 {
		t.Fatalf("max not applied: %v", w)
	}
	if w := DayWindows(to, from, 7, 2); w == nil || len(w) != 0 {
		t.Fatalf("empty range: %#v", w)
	}
	if w := DayWindows(from, from, 0, 2); !reflect.DeepEqual(w, [][2]float64{{from, from}}) {
		t.Fatalf("single point: %v", w)
	}
}

func TestCursorStart(t *testing.T) {
	const t0 = 1704067200.0 // midnight UTC
	now := t0 + 10*3600
	if got := CursorStart(nil, now, 0, 24); got != now-24*3600 {
		t.Fatalf("backfill = %v", got)
	}
	c := t0 + 5*3600
	if got := CursorStart(&c, now, 0, 24); got != c+1-900 {
		t.Fatalf("step back = %v", got)
	}
	// Cursor 5 min into the day: stepping back 15 min would cross into yesterday → day start.
	c = t0 + 300
	if got := CursorStart(&c, now, 0, 24); got != t0 {
		t.Fatalf("clamped to day start = %v", got)
	}
	// Cursor at the last second of a day: the next day starts at cursor+1.
	c = t0 - 1
	if got := CursorStart(&c, now, 0, 24); got != t0 {
		t.Fatalf("day end = %v", got)
	}
}

func TestPayloadRows(t *testing.T) {
	var payload any
	if err := json.Unmarshal([]byte(`{
		"count": 3, "next": "x", "prev": null, "offset": 0, "limit": 100,
		"gps": {"1700000060": {"latitude": 1.5}, "1700000000": {"latitude": 1}, "bad": {"x": 1}, "1700000120": null},
		"rpm": {"1700000000": 1200},
		"meta": [1, 2],
		"nothing": null,
		"label": "str"
	}`), &payload); err != nil {
		t.Fatal(err)
	}
	rows, err := PayloadRows(payload)
	if err != nil {
		t.Fatal(err)
	}
	want := []Row{
		{"gps", 1700000000, map[string]any{"latitude": 1.0}},
		{"gps", 1700000060, map[string]any{"latitude": 1.5}},
		{"rpm", 1700000000, 1200.0},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("rows = %#v", rows)
	}
	if _, err := PayloadRows(nil); err == nil {
		t.Fatal("null payload should fail like Object.entries(null)")
	}
	if rows, _ := PayloadRows(map[string]any{"count": 0}); rows == nil || len(rows) != 0 {
		t.Fatalf("empty: %#v", rows)
	}
	// Number(" 12 ") is 12, Number("0x10") is 16.
	rows, _ = PayloadRows(map[string]any{"s": map[string]any{" 12 ": 1.0, "0x10": 2.0}})
	if len(rows) != 2 || rows[0].Time != 12 || rows[1].Time != 16 {
		t.Fatalf("js numbers: %#v", rows)
	}
}

func TestNextOffset(t *testing.T) {
	rows := []Row{{"gps", 1, 1}, {"rpm", 1, 1}, {"gps", 2, 1}}
	// Advances by the API's limit, not the requested page size.
	if n, ok := nextOffset(map[string]any{"count": 250.0, "limit": 100.0}, rows, 0); n != 100 || !ok {
		t.Fatalf("by limit: %v %v", n, ok)
	}
	if n, ok := nextOffset(map[string]any{"count": 250.0, "limit": 100.0}, rows, 200); n != 300 || ok {
		t.Fatalf("done at count: %v %v", n, ok)
	}
	// No limit in the reply: by the distinct bucket times received (2).
	if n, ok := nextOffset(map[string]any{"count": 10.0}, rows, 4); n != 6 || !ok {
		t.Fatalf("by buckets: %v %v", n, ok)
	}
	if _, ok := nextOffset(map[string]any{"count": 10.0}, nil, 0); ok {
		t.Fatal("no step should stop")
	}
	if _, ok := nextOffset(map[string]any{"limit": 100.0}, rows, 0); ok {
		t.Fatal("no count should stop")
	}
	if n, ok := nextOffset(map[string]any{"count": "300", "limit": "50"}, rows, 0); n != 50 || !ok {
		t.Fatalf("string numbers: %v %v", n, ok)
	}
}

func TestReadingChunks(t *testing.T) {
	rows := make([]Row, 2500)
	for i := range rows {
		rows[i] = Row{"gps", float64(i), map[string]any{"i": float64(i)}}
	}
	s, tm, d := readingChunks(rows)
	if len(s) != 3 || len(s[0]) != 1000 || len(s[2]) != 500 || len(tm[1]) != 1000 || d[2][499] != `{"i":2499}` {
		t.Fatalf("chunks: %d %d %d %q", len(s), len(s[0]), len(s[2]), d[2][499])
	}
	if s, _, _ := readingChunks(nil); len(s) != 0 {
		t.Fatal("no rows → no chunks")
	}
}

func TestUnwrap(t *testing.T) {
	wrapped := map[string]any{"code": "OK", "message": "x", "payload": map[string]any{"a": 1.0}}
	if got := unwrap(wrapped); !reflect.DeepEqual(got, map[string]any{"a": 1.0}) {
		t.Fatalf("unwrap = %v", got)
	}
	nullPayload := map[string]any{"code": 0.0, "payload": nil}
	if got := unwrap(nullPayload); got != nil {
		t.Fatalf("null payload = %v", got)
	}
	plain := map[string]any{"payload": 1.0}
	if got := unwrap(plain); !reflect.DeepEqual(got, plain) {
		t.Fatalf("no code: %v", got)
	}
	if got := unwrap([]any{1.0}); !reflect.DeepEqual(got, []any{1.0}) {
		t.Fatalf("array: %v", got)
	}
}

func TestJSValues(t *testing.T) {
	for in, want := range map[float64]string{1: "1", 1.5: "1.5", 1e21: "1e+21", 1e-7: "1e-7", 0.000001: "0.000001", -2.5e-8: "-2.5e-8", 123456789: "123456789"} {
		if got := jsNumberString(in); got != want {
			t.Errorf("jsNumberString(%v) = %q, want %q", in, got, want)
		}
	}
	if jsString(123.0) != "123" || jsString(nil) != "null" || jsStringOf(map[string]any{}, "x") != "undefined" {
		t.Error("jsString")
	}
	if textParam(5.0) != "5" || textParam(nil) != nil || intParam(3.0) != int64(3) {
		t.Error("params")
	}
}

// --- Client against a fake RAMUS server -----------------------------------------------------------

func fakeClient(t *testing.T, h http.HandlerFunc) *Client {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, Token: "tok", HTTP: srv.Client()}
}

func TestClientAuthAndUnwrap(t *testing.T) {
	before := RequestCount()
	c := fakeClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Accept") != "application/json" {
			http.Error(w, "no auth", 401)
			return
		}
		if r.URL.Path != "/client/usage" || r.URL.RawQuery != "" {
			t.Errorf("request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		fmt.Fprint(w, `{"code":"SUCCESS","message":"ok","payload":{"remaining_quota":500}}`)
	})
	u, err := c.Usage(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(u, map[string]any{"remaining_quota": 500.0}) {
		t.Fatalf("usage = %v", u)
	}
	if RequestCount()-before != 1 {
		t.Fatalf("request count %d", RequestCount()-before)
	}
}

func TestClientErrors(t *testing.T) {
	c := fakeClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/client/auth":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"code":"RATE_LIMITED","message":"slow down"}`)
		default:
			w.WriteHeader(502)
			fmt.Fprint(w, "<html>bad gateway</html>")
		}
	})
	_, err := c.Auth(context.Background())
	var re *Error
	if !errors.As(err, &re) || re.Status != 429 || re.Code != "RATE_LIMITED" || re.RetryAfter != 30 ||
		re.Error() != "RAMUS /client/auth failed (429): slow down" {
		t.Fatalf("429: %#v", err)
	}
	_, err = c.Devices(context.Background())
	if !errors.As(err, &re) || re.Status != 502 || re.Code != "http_502" || re.RetryAfter != 0 ||
		re.Error() != "RAMUS /client/devices failed (502): <html>bad gateway</html>" {
		t.Fatalf("502: %#v", err)
	}
	_, err = (&Client{BaseURL: "http://127.0.0.1:1"}).Auth(context.Background())
	if !errors.As(err, &re) || re.Status != 0 || re.Code != "no_token" || re.Error() != "RAMUS_API_TOKEN is not set" {
		t.Fatalf("no token: %#v", err)
	}
}

func TestClientListAllPaging(t *testing.T) {
	var queries []string
	c := fakeClient(t, func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		n := 100
		if off == 200 {
			n = 30
		}
		items := make([]any, n)
		for i := range items {
			items[i] = map[string]any{"assetId": off + i}
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 200, "payload": map[string]any{"count": 230, "results": items}})
	})
	all, err := c.Assets(context.Background(), "active")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 230 || len(queries) != 3 || queries[0] != "filterStatus=active&limit=100&offset=0" || queries[2] != "filterStatus=active&limit=100&offset=200" {
		t.Fatalf("got %d items, queries %v", len(all), queries)
	}
	// count reached exactly on a full page: no extra request.
	queries = nil
	c2 := fakeClient(t, func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		items := make([]any, 100)
		json.NewEncoder(w).Encode(map[string]any{"count": 100, "results": items})
	})
	if _, err := c2.Devices(context.Background()); err != nil || len(queries) != 1 || queries[0] != "limit=100&offset=0" {
		t.Fatalf("devices: %v %v", err, queries)
	}
}

func TestFetchWindowPaging(t *testing.T) {
	config.C = &config.Config{Ramus: config.Ramus{PageSize: 500, Resolution: "minute", Timezone: 7}}
	t.Cleanup(func() { config.C = nil })
	var queries []string
	c := fakeClient(t, func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		gps := map[string]any{}
		for i := 0; i < 100 && off+i < 250; i++ {
			gps[strconv.Itoa(1700000000+60*(off+i))] = map[string]any{"latitude": 1}
		}
		// RAMUS caps the page at 100 and says so in "limit".
		json.NewEncoder(w).Encode(map[string]any{"code": "OK", "payload": map[string]any{"count": 250, "limit": 100, "offset": off, "gps": gps}})
	})
	stored := 0
	rows, err := fetchWindow(context.Background(), c, "A1", 1700000000, 1700086399, func(r []Row) (int, error) {
		stored += len(r)
		return len(r), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if rows != 250 || stored != 250 || len(queries) != 3 {
		t.Fatalf("rows %d stored %d queries %v", rows, stored, queries)
	}
	want := "assetId=A1&startAt=1700000000&endAt=1700086399&interval=minute&timezone=7&limit=500&offset=100&dataSource=1"
	if queries[1] != want {
		t.Fatalf("query %q, want %q", queries[1], want)
	}
}

package readapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"openmeteo-server/internal/readstore"
)

// fakeReader answers Assets; every other method panics (embedded nil Reader), so each test
// overrides only what its route calls.
type fakeReader struct {
	readstore.Reader
	assets    []readstore.Row
	assetsErr error
}

func (f *fakeReader) Assets(context.Context) ([]readstore.Row, error) { return f.assets, f.assetsErr }

func get(t *testing.T, r readstore.Reader, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	New(r).ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestAssets(t *testing.T) {
	code, body := get(t, &fakeReader{assets: []readstore.Row{{"asset_id": "a1", "name": "<KM>"}}}, "/read/assets")
	if code != 200 || body != `[{"asset_id":"a1","name":"<KM>"}]` {
		t.Fatalf("got %d %s", code, body)
	}
	code, body = get(t, &fakeReader{assetsErr: errors.New("db down")}, "/read/assets")
	if code != 500 || body != `{"error":"db down"}` {
		t.Fatalf("error: got %d %s", code, body)
	}
	if code, _ := get(t, &fakeReader{}, "/read/nope"); code != 404 {
		t.Fatalf("unknown route: %d", code)
	}
}

func TestParams(t *testing.T) {
	q := map[string][]string{"at": {"2026-11-20T06:00:00.5Z"}, "bad": {"yesterday"}, "n": {"12"}, "x": {"1.5"}}
	if tm, err := timeParam(q, "at"); err != nil || tm == nil || tm.Nanosecond() != 5e8 {
		t.Fatalf("at: %v %v", tm, err)
	}
	if tm, err := timeParam(q, "missing"); err != nil || tm != nil {
		t.Fatalf("missing: %v %v", tm, err)
	}
	var bp *badParam
	if _, err := timeParam(q, "bad"); !errors.As(err, &bp) {
		t.Fatalf("bad: %v", err)
	}
	if _, err := mustTime(q, "missing"); !errors.As(err, &bp) {
		t.Fatalf("required: %v", err)
	}
	if n, err := intParam(q, "n", 0); n != 12 || err != nil {
		t.Fatalf("int: %d %v", n, err)
	}
	if f, err := floatParam(q, "x", 0); f != 1.5 || err != nil {
		t.Fatalf("float: %v %v", f, err)
	}
	if f, err := floatParam(q, "missing", 7); f != 7 || err != nil {
		t.Fatalf("float default: %v %v", f, err)
	}
}

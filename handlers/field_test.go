package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFieldRoutesNoConflict(t *testing.T) {
	mux := http.NewServeMux()
	RegisterCore(mux, nil) // panics on conflicting patterns
	RegisterTiles(mux)
	RegisterField(mux, nil)

	cases := []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/field/rain/1/0/0", 400, `{"error":"type must be one of wind, waves, sea_level"}`},
		{"GET", "/field/wind/3/0/0", 400, `{"error":"step must be one of 0.5, 1, 2.5, 5, 15"}`},
		{"GET", "/field/wind/5/9/0", 400, `{"error":"tile index out of range"}`},
		{"GET", "/field/wind/5/abc/0", 400, `{"error":"tile index out of range"}`},
		{"GET", "/tides?lat=91&lon=0", 400, `{"error":"Invalid lat"}`},
		{"GET", "/tides?lat=1", 400, `{"error":"Invalid lon"}`},
		{"GET", "/locations/abc/tides", 400, `{"error":"Invalid location id"}`},
		{"PUT", "/tides", 405, ""},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.status || (c.body != "" && strings.TrimSpace(rec.Body.String()) != c.body) {
			t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}

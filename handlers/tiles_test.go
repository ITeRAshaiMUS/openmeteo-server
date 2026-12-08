package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"openmeteo-server/internal/tiles"
)

func tilesTestServer(t *testing.T) (*http.ServeMux, *tiles.Cache) {
	t.Helper()
	c := tiles.New(t.TempDir(), "ua")
	prev := tilesCache
	tilesCache = func() *tiles.Cache { return c }
	t.Cleanup(func() { tilesCache = prev })
	mux := http.NewServeMux()
	RegisterTiles(mux)
	return mux, c
}

func tilesPut(t *testing.T, c *tiles.Cache, layer string, z, x, y int, body []byte, empty bool) {
	t.Helper()
	p := c.Path(tiles.Layers[layer], z, x, y)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if empty {
		p += ".empty"
	}
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTilesRoutes(t *testing.T) {
	mux, c := tilesTestServer(t)
	tilesPut(t, c, "emodnet", 2, 1, 1, []byte("PNGDATA"), false)
	tilesPut(t, c, "emodnet", 2, 1, 2, nil, true)
	tilesPut(t, c, "seascape", 5, 1, 1, nil, true)
	tilesPut(t, c, "seascape", 5, 1, 2, []byte("pbf"), false)

	get := func(path string, hdr ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	w := get("/tiles/emodnet/2/1/1.png")
	if w.Code != 200 || w.Body.String() != "PNGDATA" || w.Header().Get("Content-Type") != "image/png" ||
		w.Header().Get("Cache-Control") != "public, max-age=604800" || w.Header().Get("ETag") == "" {
		t.Fatalf("tile: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	if w2 := get("/tiles/emodnet/2/1/1", "If-None-Match", w.Header().Get("ETag")); w2.Code != 304 || w2.Body.Len() != 0 {
		t.Fatalf("etag: %d", w2.Code)
	}
	if w = get("/tiles/emodnet/2/1/2.png"); w.Code != 200 || !equalBytes(w.Body.Bytes(), tiles.EmptyPNG) {
		t.Fatalf("empty png: %d", w.Code)
	}
	if w = get("/tiles/seascape/5/1/1.pbf"); w.Code != 204 || w.Header().Get("Cache-Control") == "" {
		t.Fatalf("empty pbf: %d", w.Code)
	}
	if w = get("/tiles/seascape/5/1/2.pbf"); w.Code != 200 || w.Header().Get("Content-Type") != "application/x-protobuf" {
		t.Fatalf("pbf: %d %v", w.Code, w.Header())
	}
	for path, msg := range map[string]string{
		"/tiles/nope/1/1/1":        "Unknown tile layer",
		"/tiles/seascape/3/0/0":    "Tile out of range",
		"/tiles/emodnet/2/4/0.png": "Tile out of range",
		"/tiles/emodnet/2/1.5/0":   "Tile out of range",
		"/tiles/emodnet/a/1/0":     "Tile out of range",
	} {
		w = get(path)
		var e map[string]string
		json.Unmarshal(w.Body.Bytes(), &e)
		if w.Code != 404 || e["error"] != msg {
			t.Errorf("%s: %d %v", path, w.Code, e)
		}
	}

	w = get("/tiles")
	var list struct {
		CacheDir string           `json:"cacheDir"`
		Layers   []map[string]any `json:"layers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 {
		t.Fatal(err, w.Code)
	}
	if list.CacheDir != c.Dir || len(list.Layers) != 4 || list.Layers[0]["id"] != "emodnet" {
		t.Fatalf("list %+v", list)
	}
	if _, has := list.Layers[0]["url"]; has {
		t.Error("url leaked")
	}
	stored := list.Layers[0]["stored"].(map[string]any)
	if stored["tiles"] != float64(1) || stored["megabytes"] != float64(0) || list.Layers[0]["maxAgeDays"] != float64(180) {
		t.Errorf("stored %v", list.Layers[0])
	}
	if get("/tiles/").Code != 200 {
		t.Error("/tiles/")
	}
}

func equalBytes(a, b []byte) bool { return string(a) == string(b) }

package handlers

// Nautical map tiles, collected from their providers and hosted by this server (tiles.ts router).
//
//   GET /tiles                      the layers, their terms and how much is stored
//   GET /tiles/{layer}/{z}/{x}/{y}  (layer = emodnet | seascape | seascape-dem | openseamap; y may end in .png etc.)

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/tiles"
)

// RegisterTiles adds the tile routes to the top-level mux.
func RegisterTiles(mux *http.ServeMux) {
	mux.HandleFunc("GET /tiles", handle(tilesList))
	mux.HandleFunc("GET /tiles/{$}", handle(tilesList))
	mux.HandleFunc("GET /tiles/{layer}/{z}/{x}/{y}", handle(tilesGet))
}

// tilesCache is the tile store the routes use (swapped in tests).
var tilesCache = tiles.Default

type tilesStored struct {
	Tiles     int     `json:"tiles"`
	Megabytes float64 `json:"megabytes"`
}

type tilesLayerInfo struct {
	*tiles.Layer
	Stored tilesStored `json:"stored"`
}

func tilesList(w http.ResponseWriter, r *http.Request) error {
	c := tilesCache()
	out := []tilesLayerInfo{}
	for _, l := range tiles.OrderedLayers() {
		st := c.DirStats(l)
		out = append(out, tilesLayerInfo{Layer: l, Stored: tilesStored{
			Tiles:     st.Files,
			Megabytes: geo.JSRound(float64(st.Bytes)/1e6*10) / 10,
		}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"cacheDir": c.Dir, "layers": out})
	return nil
}

var tilesExtRe = regexp.MustCompile(`\.\w+$`)

func tilesGet(w http.ResponseWriter, r *http.Request) error {
	l := tiles.Layers[r.PathValue("layer")]
	if l == nil {
		return notFound("Unknown tile layer")
	}
	zf := tilesNumber(r.PathValue("z"))
	xf := tilesNumber(r.PathValue("x"))
	yf := tilesNumber(tilesExtRe.ReplaceAllString(r.PathValue("y"), ""))
	if !tiles.ValidTileNumbers(l, zf, xf, yf) {
		return notFound("Tile out of range")
	}
	z, x, y := int(zf), int(xf), int(yf)

	c := tilesCache()
	cached, ok := c.ReadCached(l, z, x, y)
	if ok && cached.Age > l.MaxAge() {
		go func() { // serve old, refresh behind
			if _, err := c.CollectTile(context.Background(), l, z, x, y); err != nil {
				log.Printf("[tiles] refresh failed: %v", err)
			}
		}()
	}
	if !ok {
		body, err := c.CollectTile(r.Context(), l, z, x, y)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return nil
		}
		cached = tiles.Cached{Body: body}
	}

	w.Header().Set("Cache-Control", "public, max-age=604800") // browsers keep tiles a week
	if cached.Body == nil {
		if l.Ext == "png" {
			tilesSend(w, r, "image/png", tiles.EmptyPNG)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
		return nil
	}
	tilesSend(w, r, l.ContentType, cached.Body)
	return nil
}

// tilesNumber is Number(param) for a route parameter (NaN when it isn't a number).
func tilesNumber(s string) float64 {
	if strings.TrimSpace(s) == "" {
		return 0 // Number("") === 0 (a route param is never empty in practice)
	}
	return parseFloatJS(s)
}

// tilesSend is Express res.send(Buffer): Content-Type, Content-Length, a weak ETag and a 304 when
// the browser's If-None-Match already has it.
func tilesSend(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	sum := sha1.Sum(body)
	etag := `W/"` + strconv.FormatInt(int64(len(body)), 16) + "-" + base64.StdEncoding.EncodeToString(sum[:])[:27] + `"`
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("ETag", etag)
	if tilesFresh(r, etag) {
		h.Del("Content-Type")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// tilesFresh mirrors the `fresh` check Express does for If-None-Match.
func tilesFresh(r *http.Request, etag string) bool {
	inm := r.Header.Get("If-None-Match")
	if inm == "" {
		return false
	}
	if cc := r.Header.Get("Cache-Control"); strings.Contains(cc, "no-cache") {
		return false
	}
	if strings.TrimSpace(inm) == "*" {
		return true
	}
	bare := strings.TrimPrefix(etag, "W/")
	for _, t := range strings.Split(inm, ",") {
		t = strings.TrimSpace(t)
		if t == etag || t == bare || "W/"+t == etag {
			return true
		}
	}
	return false
}

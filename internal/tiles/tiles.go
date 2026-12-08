// Package tiles collects nautical map tiles from their providers and keeps them on disk
// (port of server/src/tiles.ts).
//
// Each tile is fetched from the provider the first time it's asked for, saved under the tile cache
// directory (config TILE_CACHE_DIR) and served from disk after that. Tiles older than the layer's
// max age are served at once and refreshed in the background (by the HTTP handler). Upstream
// requests are throttled per provider (FIFO semaphore), identical concurrent requests share one
// download (singleflight), and every request identifies this app (User-Agent).
//
// A tile the provider doesn't have (HTTP 404/204) is remembered with an empty "<file>.empty" marker.
// In this API a nil []byte means "the provider has no tile there"; a tile that exists is always a
// non-nil slice (possibly empty).
package tiles

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"openmeteo-server/internal/config"
)

// Layer describes one tile source. JSON keys match the TS TileLayer (minus url, which is never sent).
type Layer struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"-"`   // {z}/{x}/{y} template
	Ext         string `json:"ext"` // png | pbf | webp
	ContentType string `json:"contentType"`
	MinZoom     int    `json:"minZoom"`
	MaxZoom     int    `json:"maxZoom"`
	// MaxAgeDays: refresh tiles older than this.
	MaxAgeDays int `json:"maxAgeDays"`
	// Concurrency: upstream requests in flight at most.
	Concurrency int `json:"concurrency"`
	// Seedable: may be collected ahead of time (bulk).
	Seedable    bool   `json:"seedable"`
	Attribution string `json:"attribution"`
	License     string `json:"license"`
}

// MaxAge is MaxAgeDays as a duration.
func (l *Layer) MaxAge() time.Duration { return time.Duration(l.MaxAgeDays) * 24 * time.Hour }

// LayerIDs lists the layers in the TS declaration order (the order GET /tiles reports them).
var LayerIDs = []string{"emodnet", "seascape", "seascape-dem", "openseamap"}

// Layers is TILE_LAYERS: the tile layers by id.
var Layers = map[string]*Layer{
	"emodnet": {
		ID:          "emodnet",
		Name:        "EMODnet World Base Layer (shaded seafloor relief)",
		URL:         "https://tiles.emodnet-bathymetry.eu/2020/baselayer/web_mercator/{z}/{x}/{y}.png",
		Ext:         "png",
		ContentType: "image/png",
		MinZoom:     0,
		MaxZoom:     14,
		MaxAgeDays:  180, // static product
		Concurrency: 4,
		Seedable:    true,
		Attribution: `<a href="https://emodnet.ec.europa.eu/en/bathymetry">EMODnet Bathymetry</a> World Base Layer`,
		License:     "EMODnet: free to use with attribution",
	},
	"seascape": {
		ID:          "seascape",
		Name:        "Seascape (depth contours, soundings, depth areas)",
		URL:         "https://tiles.openwaters.io/seascape/{z}/{x}/{y}.pbf",
		Ext:         "pbf",
		ContentType: "application/x-protobuf",
		MinZoom:     4,
		MaxZoom:     15,
		MaxAgeDays:  30,
		Concurrency: 4,
		Seedable:    true,
		Attribution: `Depths <a href="https://openwaters.io/charts/seascape#license">© Open Waters</a> (Seascape)`,
		License:     "CC BY 4.0",
	},
	"seascape-dem": {
		ID:          "seascape-dem",
		Name:        "Seascape depth grid (land/water/depth per pixel; used for sea routing)",
		URL:         "https://tiles.openwaters.io/seascape/{z}/{x}/{y}.webp",
		Ext:         "webp",
		ContentType: "image/webp",
		MinZoom:     0,
		MaxZoom:     12, // the router uses at most zoom 12 (~40 m per pixel at the equator)
		MaxAgeDays:  30,
		Concurrency: 4,
		Seedable:    true,
		Attribution: `Depths <a href="https://openwaters.io/charts/seascape#license">© Open Waters</a> (Seascape)`,
		License:     "CC BY 4.0",
	},
	"openseamap": {
		ID:          "openseamap",
		Name:        "OpenSeaMap seamarks (buoys, lights, fairways)",
		URL:         "https://tiles.openseamap.org/seamark/{z}/{x}/{y}.png",
		Ext:         "png",
		ContentType: "image/png",
		MinZoom:     0,
		MaxZoom:     18,
		MaxAgeDays:  7, // OSM tile policy: keep at least 7 days
		Concurrency: 2, // OSM tile policy: at most 2 connections
		Seedable:    false,
		Attribution: `Seamarks © <a href="https://www.openseamap.org">OpenSeaMap</a> contributors (CC BY-SA)`,
		License:     "CC BY-SA 2.0",
	},
}

// OrderedLayers returns the layers in LayerIDs order.
func OrderedLayers() []*Layer {
	out := make([]*Layer, 0, len(LayerIDs))
	for _, id := range LayerIDs {
		out = append(out, Layers[id])
	}
	return out
}

// EmptyPNG is a 1x1 transparent PNG, served for empty image tiles (keeps browsers from logging errors).
var EmptyPNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=")

// FetchTimeout bounds one upstream request (AbortSignal.timeout(20_000)).
const FetchTimeout = 20 * time.Second

// ValidTile reports whether z/x/y is a tile of the layer (zoom within its range, x/y within the grid).
func ValidTile(l *Layer, z, x, y int) bool {
	if z < l.MinZoom || z > l.MaxZoom || x < 0 || y < 0 || z > 62 {
		return false
	}
	n := 1 << z
	return x < n && y < n
}

// ValidTileNumbers is validTile for JS numbers (as parsed from a URL): all three must be integers.
func ValidTileNumbers(l *Layer, z, x, y float64) bool {
	for _, v := range []float64{z, x, y} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
			return false
		}
	}
	n := math.Pow(2, z)
	return z >= float64(l.MinZoom) && z <= float64(l.MaxZoom) && x >= 0 && y >= 0 && x < n && y < n
}

// TileX is the tile column containing lon at zoom z (tiles-seed.ts lon2x).
func TileX(lon float64, z int) int {
	return int(math.Floor((lon + 180) / 360 * math.Pow(2, float64(z))))
}

// TileY is the tile row containing lat at zoom z, lat clamped to ±85.0511 (tiles-seed.ts lat2y).
func TileY(lat float64, z int) int {
	r := math.Max(-85.0511, math.Min(85.0511, lat)) * math.Pi / 180
	return int(math.Floor((1 - math.Log(math.Tan(r)+1/math.Cos(r))/math.Pi) / 2 * math.Pow(2, float64(z))))
}

// --- Cache ----------------------------------------------------------------------------------

// Cache is a tile store on disk plus the upstream fetcher. Most callers use the package-level
// functions, which use Default() (configured from config.Get().Tiles).
type Cache struct {
	Dir       string
	UserAgent string
	Client    *http.Client

	mu       sync.Mutex
	slots    map[string]*semaphore.Weighted
	inflight singleflight.Group
}

// New makes a cache rooted at dir.
func New(dir, userAgent string) *Cache {
	return &Cache{Dir: dir, UserAgent: userAgent, Client: &http.Client{}, slots: map[string]*semaphore.Weighted{}}
}

var (
	defaultOnce  sync.Once
	defaultCache *Cache
)

// Default is the cache configured from TILE_CACHE_DIR / TILE_USER_AGENT.
func Default() *Cache {
	defaultOnce.Do(func() {
		c := config.Get()
		defaultCache = New(c.Tiles.CacheDir, c.Tiles.UserAgent)
	})
	return defaultCache
}

// Path is where a tile is stored: <dir>/<layer>/<z>/<x>/<y>.<ext>.
func (c *Cache) Path(l *Layer, z, x, y int) string {
	return filepath.Join(c.Dir, l.ID, strconv.Itoa(z), strconv.Itoa(x), strconv.Itoa(y)+"."+l.Ext)
}

// emptyMarker: an upstream "no tile here" is remembered with an empty marker file.
func emptyMarker(file string) string { return file + ".empty" }

func (c *Cache) slot(l *Layer) *semaphore.Weighted {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.slots == nil {
		c.slots = map[string]*semaphore.Weighted{}
	}
	s := c.slots[l.ID]
	if s == nil {
		n := l.Concurrency
		if n < 1 {
			n = 1
		}
		s = semaphore.NewWeighted(int64(n))
		c.slots[l.ID] = s
	}
	return s
}

// CollectTile downloads one tile and stores it. It returns the bytes, or nil when the provider has
// no tile there. Concurrent calls for the same tile share one download; the download itself is not
// cancelled by ctx (other callers may be waiting for it), but the wait is.
func (c *Cache) CollectTile(ctx context.Context, l *Layer, z, x, y int) ([]byte, error) {
	key := fmt.Sprintf("%s/%d/%d/%d", l.ID, z, x, y)
	ch := c.inflight.DoChan(key, func() (any, error) { return c.download(l, z, x, y) })
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		body, _ := res.Val.([]byte)
		return body, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Cache) download(l *Layer, z, x, y int) ([]byte, error) {
	sem := c.slot(l)
	_ = sem.Acquire(context.Background(), 1) // FIFO, like the TS waiting queue
	defer sem.Release(1)

	url := strings.Replace(l.URL, "{z}", strconv.Itoa(z), 1)
	url = strings.Replace(url, "{x}", strconv.Itoa(x), 1)
	url = strings.Replace(url, "{y}", strconv.Itoa(y), 1)
	ctx, cancel := context.WithTimeout(context.Background(), FetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	file := c.Path(l, z, x, y)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusNoContent {
		if err := os.WriteFile(emptyMarker(file), nil, 0o644); err != nil {
			return nil, err
		}
		if err := removeIfExists(file); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("%s tile %d/%d/%d: HTTP %d", l.ID, z, x, y, res.StatusCode)
	}
	body, err := io.ReadAll(res.Body) // the transport has already undone any gzip
	if err != nil {
		return nil, err
	}
	if body == nil {
		body = []byte{}
	}
	tmp := fmt.Sprintf("%s.%d.tmp", file, os.Getpid())
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := removeIfExists(emptyMarker(file)); err != nil {
		return nil, err
	}
	return body, nil
}

func removeIfExists(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Cached is a stored tile: Body nil means "known empty".
type Cached struct {
	Body []byte
	Age  time.Duration
}

// ReadCached returns the stored tile if any (ok=false: not collected yet).
func (c *Cache) ReadCached(l *Layer, z, x, y int) (Cached, bool) {
	file := c.Path(l, z, x, y)
	if st, err := os.Stat(file); err == nil {
		if body, err := os.ReadFile(file); err == nil {
			if body == nil {
				body = []byte{}
			}
			return Cached{Body: body, Age: time.Since(st.ModTime())}, true
		}
	}
	if st, err := os.Stat(emptyMarker(file)); err == nil {
		return Cached{Body: nil, Age: time.Since(st.ModTime())}, true
	}
	return Cached{}, false
}

// Fresh reports whether the tile (or its empty marker) is stored and younger than the layer's max age.
func (c *Cache) Fresh(l *Layer, z, x, y int) bool {
	file := c.Path(l, z, x, y)
	for _, f := range []string{file, emptyMarker(file)} {
		if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) < l.MaxAge() {
			return true
		}
	}
	return false
}

// GetTile returns a tile's bytes from the cache, collecting it first if needed (nil = the provider
// has none). Stale tiles are returned as they are (no refresh), like the TS getTile.
func (c *Cache) GetTile(ctx context.Context, layerID string, z, x, y int) ([]byte, error) {
	l := Layers[layerID]
	if l == nil {
		return nil, fmt.Errorf("unknown tile layer: %s", layerID)
	}
	if cached, ok := c.ReadCached(l, z, x, y); ok {
		return cached.Body, nil
	}
	return c.CollectTile(ctx, l, z, x, y)
}

// Stats is how much of a layer is stored.
type Stats struct {
	Files int
	Bytes int64
}

// DirStats counts the stored tiles of a layer (not .empty markers or .tmp files).
func (c *Cache) DirStats(l *Layer) Stats {
	var s Stats
	_ = filepath.WalkDir(filepath.Join(c.Dir, l.ID), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".empty") || strings.HasSuffix(name, ".tmp") {
			return nil
		}
		if info, err := d.Info(); err == nil {
			s.Files++
			s.Bytes += info.Size()
		}
		return nil
	})
	return s
}

// --- Package-level API (default cache) -------------------------------------------------------

// GetTile is Default().GetTile: the tile's bytes, nil when the provider has none.
// e.g. GetTile(ctx, "seascape-dem", z, x, y) for the sea router.
func GetTile(ctx context.Context, layerID string, z, x, y int) ([]byte, error) {
	return Default().GetTile(ctx, layerID, z, x, y)
}

// CollectTile is Default().CollectTile.
func CollectTile(ctx context.Context, l *Layer, z, x, y int) ([]byte, error) {
	return Default().CollectTile(ctx, l, z, x, y)
}

package waterrouter

// Decoded Seascape depth tiles: one signed byte per pixel, an LRU of MAX_DECODED tiles, and
// concurrent requests for the same tile sharing one decode (waterRouter.ts elevationTile/preload).

import (
	"bytes"
	"container/list"
	"context"
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"golang.org/x/image/webp"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/tiles"
)

// Elev is a decoded tile, row-major: land = 2, drying = 1, unknown-depth water = 0, depth in metres
// as a negative number down to -127 (deeper is stored as -127). nil = no tile there.
type Elev []int8

// at is elev[i] in JS terms: ok=false where the TS Int8Array would give undefined.
func (e Elev) at(i int) (int8, bool) {
	if i < 0 || i >= len(e) {
		return 0, false
	}
	return e[i], true
}

const maxDecoded = 320 // ~80 MB

type tileKey struct{ z, x, y int }

type lruEntry struct {
	key  tileKey
	elev Elev
}

var (
	cacheMu  sync.Mutex
	lru      = list.New() // front = least recently used
	lruIndex = map[tileKey]*list.Element{}
	decoding singleflight.Group

	// TileSource fetches the raw tile bytes (nil = the provider has none).
	tileSource = func(ctx context.Context, z, x, y int) ([]byte, error) {
		return tiles.GetTile(ctx, "seascape-dem", z, x, y)
	}
)

// SetTileSource replaces where tiles come from (tests) and empties the decoded-tile cache.
func SetTileSource(fn func(ctx context.Context, z, x, y int) ([]byte, error)) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	tileSource = fn
	lru.Init()
	lruIndex = map[tileKey]*list.Element{}
}

func remember(k tileKey, v Elev) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if el, ok := lruIndex[k]; ok {
		lru.Remove(el)
	}
	lruIndex[k] = lru.PushBack(&lruEntry{k, v}) // most recently used last
	if lru.Len() > maxDecoded {
		old := lru.Front()
		lru.Remove(old)
		delete(lruIndex, old.Value.(*lruEntry).key)
	}
}

// cachedTile: already decoded (or known missing)? ok=false if it still has to be loaded.
func cachedTile(z, x, y int) (Elev, bool) {
	k := tileKey{z, x, y}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	el, ok := lruIndex[k]
	if !ok {
		return nil, false
	}
	lru.MoveToBack(el)
	return el.Value.(*lruEntry).elev, true
}

// elevationTile returns a decoded tile (nil when there is none), loading it if needed.
func elevationTile(ctx context.Context, z, x, y int) (Elev, error) {
	if v, ok := cachedTile(z, x, y); ok {
		return v, nil
	}
	key := fmt.Sprintf("%d/%d/%d", z, x, y)
	cacheMu.Lock()
	src := tileSource
	cacheMu.Unlock()
	ch := decoding.DoChan(key, func() (any, error) {
		// Others may be waiting for this decode: don't let one caller's cancellation stop it.
		buf, err := src(context.WithoutCancel(ctx), z, x, y)
		if err != nil {
			return nil, err
		}
		var out Elev
		if buf != nil {
			if out, err = DecodeTerrarium(buf); err != nil {
				return nil, err
			}
		}
		remember(tileKey{z, x, y}, out)
		return out, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(Elev), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// preload loads several tiles at once (8 at a time) and returns them by key.
func preload(ctx context.Context, keys []tileKey) (map[tileKey]Elev, error) {
	out := make(map[tileKey]Elev, len(keys))
	var todo []tileKey
	for _, k := range keys {
		if v, ok := cachedTile(k.z, k.x, k.y); ok {
			out[k] = v
		} else {
			todo = append(todo, k)
		}
	}
	if len(todo) == 0 {
		return out, nil
	}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for _, k := range todo {
		g.Go(func() error {
			v, err := elevationTile(gctx, k.z, k.x, k.y)
			if err != nil {
				return err
			}
			mu.Lock()
			out[k] = v
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeTerrarium decodes a terrarium-encoded WebP tile (elevation = R·256 + G + B/256 − 32768 m)
// into one signed byte per pixel (see Elev). Alpha is ignored, like sharp's .raw() output read
// channel by channel in waterRouter.ts.
func DecodeTerrarium(buf []byte) (Elev, error) {
	img, err := webp.Decode(bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := make(Elev, w*h)
	if m, ok := img.(*image.NRGBA); ok { // lossless (VP8L): straight, unpremultiplied RGBA
		for y := 0; y < h; y++ {
			row := m.Pix[y*m.Stride : y*m.Stride+4*w]
			for x := 0; x < w; x++ {
				out[y*w+x] = terrarium(row[4*x], row[4*x+1], row[4*x+2])
			}
		}
		return out, nil
	}
	// Lossy (VP8, YCbCr): Go's colour conversion (not libwebp's fancy upsampling).
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			out[y*w+x] = terrarium(c.R, c.G, c.B)
		}
	}
	return out, nil
}

// terrarium is the per-pixel classification of waterRouter.ts elevationTile.
func terrarium(r, g, b uint8) int8 {
	v := float64(r)*256 + float64(g) + float64(b)/256 - 32768
	switch {
	case v >= 1.5:
		return 2
	case v >= 0.5:
		return 1
	case v > -0.01:
		return 0
	}
	return int8(max(-127, min(-1, geo.JSRound(v))))
}

// DirTileSource serves tiles from a tile-cache directory laid out like internal/tiles
// (<dir>/<z>/<x>/<y>.webp, or <y>.webp.empty for "no tile"); a tile that isn't there is an error.
// For tests and offline goldens, with SetTileSource.
func DirTileSource(dir string) func(ctx context.Context, z, x, y int) ([]byte, error) {
	return func(_ context.Context, z, x, y int) ([]byte, error) {
		file := filepath.Join(dir, strconv.Itoa(z), strconv.Itoa(x), strconv.Itoa(y)+".webp")
		if b, err := os.ReadFile(file); err == nil {
			return b, nil
		}
		if _, err := os.Stat(file + ".empty"); err == nil {
			return nil, nil
		}
		return nil, fmt.Errorf("tile %d/%d/%d not in %s", z, x, y, dir)
	}
}

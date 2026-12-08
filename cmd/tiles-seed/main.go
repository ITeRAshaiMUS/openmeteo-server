// Command tiles-seed collects map tiles for an area ahead of time, so they're served from this
// server straight away (port of server/src/tiles-seed.ts).
//
//	tiles-seed <layer> <west,south,east,north> <minZoom-maxZoom>
//	e.g. go run ./cmd/tiles-seed emodnet 94,-11,141,7 0-8
//
// Only layers that allow bulk downloading can be seeded (EMODnet, Seascape; not OpenSeaMap).
// Tiles already stored and still fresh are skipped. Requests are throttled per provider.
package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/tiles"
)

const maxTiles = 50_000

func usage(msg string) {
	if msg != "" {
		fmt.Fprintln(os.Stderr, msg)
	}
	fmt.Fprintln(os.Stderr, "Usage: tiles:seed <layer> <west,south,east,north> <minZoom-maxZoom>")
	var seedable []string
	for _, l := range tiles.OrderedLayers() {
		if l.Seedable {
			seedable = append(seedable, l.ID)
		}
	}
	fmt.Fprintf(os.Stderr, "Seedable layers: %s\n", strings.Join(seedable, ", "))
	os.Exit(1)
}

// jsNumber is Number(s): surrounding whitespace ignored, "" is 0, anything unparsable NaN.
func jsNumber(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	lower := strings.ToLower(strings.TrimLeft(s, "+-"))
	if strings.HasPrefix(lower, "inf") || strings.HasPrefix(lower, "nan") || strings.Contains(s, "_") {
		if s == "Infinity" || s == "+Infinity" {
			return math.Inf(1)
		}
		if s == "-Infinity" {
			return math.Inf(-1)
		}
		return math.NaN()
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

func isInteger(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v == math.Trunc(v) }

func main() {
	log.SetFlags(0)
	args := os.Args[1:]
	arg := func(i int) (string, bool) {
		if i < len(args) {
			return args[i], true
		}
		return "", false
	}

	layerID, hasLayer := arg(0)
	layer := tiles.Layers[layerID]
	if layer == nil {
		if !hasLayer {
			layerID = "(none)"
		}
		usage("Unknown layer: " + layerID)
	}
	if !layer.Seedable {
		usage(layer.ID + " can't be collected in bulk (its provider doesn't allow it); it is cached as tiles are viewed.")
	}

	bboxArg, _ := arg(1)
	var bbox []float64
	for _, p := range strings.Split(bboxArg, ",") {
		bbox = append(bbox, jsNumber(p))
	}
	if len(bbox) != 4 || !allFinite(bbox) {
		usage("Bad area: give west,south,east,north in degrees")
	}
	west, south, east, north := bbox[0], bbox[1], bbox[2], bbox[3]

	zoomArg, _ := arg(2)
	zParts := strings.Split(zoomArg, "-")
	z0 := jsNumber(zParts[0])
	z1 := z0
	if len(zParts) > 1 {
		z1 = jsNumber(zParts[1])
	}
	if !isInteger(z0) || !isInteger(z1) {
		usage("Bad zoom range: e.g. 0-8")
	}
	minZ := int(math.Max(float64(layer.MinZoom), z0))
	maxZ := int(math.Min(float64(layer.MaxZoom), z1))

	// Count first (arithmetic) so a huge request is refused without building the list.
	total := 0
	for z := minZ; z <= maxZ; z++ {
		n := 1 << z
		nx := min(n-1, tiles.TileX(east, z)) - tiles.TileX(west, z) + 1
		ny := min(n-1, tiles.TileY(south, z)) - tiles.TileY(north, z) + 1
		if nx > 0 && ny > 0 {
			total += nx * ny
		}
	}
	if total > maxTiles {
		usage(fmt.Sprintf("That's %d tiles; collect at most %d at a time (smaller area or fewer zooms).", total, maxTiles))
	}

	list := make([][3]int, 0, total)
	for z := minZ; z <= maxZ; z++ {
		n := 1 << z
		for x := tiles.TileX(west, z); x <= min(n-1, tiles.TileX(east, z)); x++ {
			for y := tiles.TileY(north, z); y <= min(n-1, tiles.TileY(south, z)); y++ {
				list = append(list, [3]int{z, x, y})
			}
		}
	}

	cache := tiles.Default()
	fmt.Printf("Collecting %d %s tiles (zoom %d-%d) into %s\n", len(list), layer.ID, minZ, maxZ, config.Get().Tiles.CacheDir)

	var (
		mu                                 sync.Mutex
		next, done, fetched, empty, failed int
		wg                                 sync.WaitGroup
	)
	take := func() ([3]int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if next >= len(list) {
			return [3]int{}, false
		}
		t := list[next]
		next++
		return t, true
	}
	ctx := context.Background()
	for w := 0; w < max(1, layer.Concurrency); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t, ok := take(); ok; t, ok = take() {
				var body []byte
				var err error
				skipped := cache.Fresh(layer, t[0], t[1], t[2])
				if !skipped {
					body, err = cache.CollectTile(ctx, layer, t[0], t[1], t[2])
				}
				mu.Lock()
				switch {
				case err != nil:
					failed++
					fmt.Fprintln(os.Stderr, err.Error())
				case skipped:
				case body != nil:
					fetched++
				default:
					empty++
				}
				done++
				if done%100 == 0 || done == len(list) {
					fmt.Printf("  %d/%d (%d downloaded, %d empty, %d failed)\n", done, len(list), fetched, empty, failed)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	fmt.Println("Done.")
}

func allFinite(vs []float64) bool {
	for _, v := range vs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

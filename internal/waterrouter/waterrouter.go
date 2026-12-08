// Package waterrouter is a port of server/src/ramus/waterRouter.ts: detailed sea routing over real
// coastlines and depths.
//
// It loads the Seascape depth grid (terrarium-encoded WebP tiles, via internal/tiles) around the
// start and end at the most detailed zoom that keeps the grid manageable, finds the shortest path
// through navigable water with A* (8 directions, no corner cutting, a small penalty for hugging the
// coast), then pulls the path straight into a few legs. Land, drying areas and water shallower than
// MinDepth are avoided.
//
// The arithmetic follows the TypeScript step by step (Float32Array costs, the same binary heap,
// V8's Math.hypot), so routes match the original cell for cell.
package waterrouter

import (
	"context"
	"log"
	"math"
	"os"
	"runtime"
	"time"

	"golang.org/x/sync/semaphore"

	"openmeteo-server/internal/geo"
)

// LonLat is a [lon, lat] point.
type LonLat = [2]float64

const (
	tileSize = 512 // Seascape raster tiles are 512 px
	maxZoom  = 12
	minZoom  = 4
	maxCells = 3_000_000
	maxSide  = 3000
	coastPx  = 3 // cells this close to land cost a bit more, keeping routes slightly offshore

	// CheckZoom is the zoom LegBlocked samples at (~300 m per sample at the equator).
	CheckZoom = 9
)

// cpu limits how many grid searches run at once: they are CPU-heavy and each holds up to ~150 MB of
// grids (NumCPU/2, at least 1, at most 4).
var cpu = semaphore.NewWeighted(int64(max(1, min(4, runtime.NumCPU()/2))))

// --- Projection (Web Mercator, global pixel coordinates at zoom z) ---------------------------------

func worldPx(z int) float64              { return tileSize * math.Pow(2, float64(z)) }
func lonToPx(lon float64, z int) float64 { return geo.MercatorX(lon, worldPx(z)) }
func latToPx(lat float64, z int) float64 { return geo.MercatorY(lat, worldPx(z), 85) }
func pxToLon(px float64, z int) float64  { return geo.MercatorLon(px, worldPx(z)) }
func pxToLat(py float64, z int) float64  { return geo.MercatorLat(py, worldPx(z)) }

func wrapTile(tx, n int) int { return ((tx % n) + n) % n }

// Route is a path through navigable water.
type Route struct {
	// Path is the route through water, start to end ([lon, lat]).
	Path []LonLat
	// Approach holds straight legs where the start/end itself is on land or in water too
	// shallow/narrow for the grid. Never nil.
	Approach [][]LonLat
	Zoom     int
	// CellMeters is the approximate grid cell size in metres.
	CellMeters float64
}

// Options are waterRoute's options.
type Options struct {
	// MinDepth: water shallower than this (metres) is blocked. Unknown-depth water is allowed.
	MinDepth float64
	// Pad is the extra margin around the start/end box, as a fraction of its size (TS default 0.35;
	// here 0 also means 0.35).
	Pad float64
}

// WaterRoute is the shortest path through navigable water between two points, or nil if there is
// none within the searched area. Errors are tile-loading failures.
func WaterRoute(ctx context.Context, from, to LonLat, opts Options) (*Route, error) {
	if math.Abs(from[0]-to[0]) > 180 {
		return nil, nil // across ±180°: leave to the shipping-lane network
	}
	minDepth := math.Max(0, opts.MinDepth)
	padFrac := opts.Pad
	if padFrac == 0 {
		padFrac = 0.35
	}
	spanLon := math.Abs(from[0] - to[0])
	spanLat := math.Abs(from[1] - to[1])
	pad := math.Max(0.12, math.Max(spanLon, spanLat)*padFrac)
	west := math.Min(from[0], to[0]) - pad
	east := math.Max(from[0], to[0]) + pad
	south := math.Max(-84, math.Min(from[1], to[1])-pad)
	north := math.Min(84, math.Max(from[1], to[1])+pad)

	// Most detailed zoom whose grid fits.
	z := maxZoom
	for ; z > minZoom; z-- {
		w := lonToPx(east, z) - lonToPx(west, z)
		h := latToPx(south, z) - latToPx(north, z)
		if w*h <= maxCells && w <= maxSide && h <= maxSide {
			break
		}
	}
	tx0 := int(math.Floor(lonToPx(west, z) / tileSize))
	tx1 := int(math.Floor(lonToPx(east, z) / tileSize))
	ty0 := int(math.Floor(latToPx(north, z) / tileSize))
	ty1 := int(math.Floor(latToPx(south, z) / tileSize))
	W := (tx1 - tx0 + 1) * tileSize
	H := (ty1 - ty0 + 1) * tileSize
	ox := tx0 * tileSize
	oy := ty0 * tileSize

	tA := time.Now()
	n := 1 << z
	var keys []tileKey
	for ty := ty0; ty <= ty1; ty++ {
		for tx := tx0; tx <= tx1; tx++ {
			keys = append(keys, tileKey{z, wrapTile(tx, n), ty})
		}
	}
	loaded, err := preload(ctx, keys)
	if err != nil {
		return nil, err
	}

	if err := cpu.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer cpu.Release(1)

	// Passability grid: 0 blocked, 1 navigable, 2 navigable but depth unknown (small extra cost).
	grid := make([]uint8, W*H)
	for ty := ty0; ty <= ty1; ty++ {
		for tx := tx0; tx <= tx1; tx++ {
			elev := loaded[tileKey{z, wrapTile(tx, n), ty}]
			bx := (tx - tx0) * tileSize
			by := (ty - ty0) * tileSize
			for r := 0; r < tileSize; r++ {
				row := grid[(by+r)*W+bx : (by+r)*W+bx+tileSize]
				for c := range row {
					row[c] = passable(elev, r*tileSize+c, minDepth)
				}
			}
		}
	}

	tB := time.Now()
	near := coastDistance(grid, W, H)

	tC := time.Now()
	cellOf := func(p LonLat) (int, int) {
		return int(math.Floor(lonToPx(p[0], z))) - ox, int(math.Floor(latToPx(p[1], z))) - oy
	}
	toLonLat := func(x, y int) LonLat {
		return LonLat{pxToLon(float64(ox+x)+0.5, z), pxToLat(float64(oy+y)+0.5, z)}
	}

	sx, sy := cellOf(from)
	ex, ey := cellOf(to)
	if sx < 0 || sx >= W || ex < 0 || ex >= W || sy < 0 || sy >= H || ey < 0 || ey >= H {
		return nil, nil
	}
	res := search(grid, near, W, H, sx, sy, ex, ey)
	if res == nil {
		return nil, nil
	}
	tE := time.Now()
	turns := pull(grid, near, W, res.cells)

	path := make([]LonLat, len(turns))
	for k, i := range turns {
		path[k] = toLonLat(int(i)%W, int(i)/W)
	}
	approach := [][]LonLat{}
	// Exact start/end points when they're on navigable cells; otherwise a straight approach leg to them.
	if int(res.cells[0]) == sy*W+sx {
		path[0] = from
	} else {
		approach = append(approach, []LonLat{from, path[0]})
	}
	if int(res.goal) == ey*W+ex {
		path[len(path)-1] = to
	} else {
		approach = append(approach, []LonLat{path[len(path)-1], to})
	}

	if os.Getenv("ETA_DEBUG") != "" {
		log.Printf("[grid] z%d %dx%d (%sM cells): tiles %d ms · coast %d ms · search %d ms (reach %d ms) · pull %d ms",
			z, W, H, geo.ToFixedString(float64(W*H)/1e6, 1), tB.Sub(tA).Milliseconds(), tC.Sub(tB).Milliseconds(),
			tE.Sub(tC).Milliseconds(), res.reachTime.Milliseconds(), time.Since(tE).Milliseconds())
	}
	midLat := (from[1] + to[1]) / 2 * (math.Pi / 180)
	cellMeters := geo.JSRound(40_075_016 * math.Cos(midLat) / worldPx(z))
	return &Route{Path: path, Approach: approach, Zoom: z, CellMeters: cellMeters}, nil
}

// passable is the grid value of one pixel: 0 blocked, 1 navigable, 2 navigable with unknown depth.
// A missing tile (nil) counts as unknown-depth water, like `elev ? elev[i] : 0` in the TS.
func passable(elev Elev, i int, minDepth float64) uint8 {
	var v int8
	if elev != nil {
		var ok bool
		if v, ok = elev.at(i); !ok {
			return 0 // undefined in the TS: every comparison is false → blocked
		}
	}
	switch {
	case v > 0:
		return 0
	case v == 0:
		return 2
	case -float64(v) >= minDepth:
		return 1
	}
	return 0
}

// coastDistance is the distance (4-neighbour passes, capped at coastPx+1) to the nearest blocked cell.
func coastDistance(grid []uint8, W, H int) []uint8 {
	near := make([]uint8, W*H)
	for i, v := range grid {
		if v != 0 {
			near[i] = coastPx + 1
		}
	}
	for pass := uint8(0); pass < coastPx; pass++ {
		for y := 1; y < H-1; y++ {
			for x := 1; x < W-1; x++ {
				i := y*W + x
				if near[i] <= pass+1 {
					continue
				}
				if near[i-1] == pass || near[i+1] == pass || near[i-W] == pass || near[i+W] == pass {
					near[i] = pass + 1
				}
			}
		}
	}
	return near
}

type searchResult struct {
	cells     []int32 // start cell … goal
	goal      int32
	reachTime time.Duration
}

type seed struct {
	i int32
	d float64
}

// search seeds the start, snaps the goal to water connected to it and runs A*. nil = no route.
func search(grid, near []uint8, W, H, sx, sy, ex, ey int) *searchResult {
	t0 := time.Now()
	// Start: the cell itself if navigable, else every navigable cell within reach (the search then
	// picks the one that actually connects through — a river can break into pieces at this grid size).
	R := min(max(W, H), 400) // search radius in cells
	var seeds []seed
	if grid[sy*W+sx] != 0 {
		seeds = append(seeds, seed{int32(sy*W + sx), 0})
	} else {
		for y := max(0, sy-R); y <= min(H-1, sy+R); y++ {
			for x := max(0, sx-R); x <= min(W-1, sx+R); x++ {
				d := jsHypot(float64(x-sx), float64(y-sy))
				if d <= float64(R) && grid[y*W+x] != 0 {
					seeds = append(seeds, seed{int32(y*W + x), d})
				}
			}
		}
	}
	if len(seeds) == 0 {
		return nil
	}

	// Water reachable from the start seeds (flood fill), then the destination snaps to the nearest
	// such cell. Not needed when both ends are on navigable water: A* finds out by itself.
	endsInWater := len(seeds) == 1 && seeds[0].d == 0 && grid[ey*W+ex] != 0
	reach := grid
	if !endsInWater {
		reach = make([]uint8, W*H)
		queue := make([]int32, 0, 1024)
		for _, s := range seeds {
			if reach[s.i] == 0 {
				reach[s.i] = 1
				queue = append(queue, s.i)
			}
		}
		for qh := 0; qh < len(queue); qh++ {
			i := int(queue[qh])
			x, y := i%W, i/W
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					nx, ny := x+dx, y+dy
					if (dx != 0 || dy != 0) && nx >= 0 && ny >= 0 && nx < W && ny < H {
						j := ny*W + nx
						if grid[j] != 0 && reach[j] == 0 && (dx == 0 || dy == 0 || (grid[y*W+nx] != 0 && grid[ny*W+x] != 0)) {
							reach[j] = 1
							queue = append(queue, int32(j))
						}
					}
				}
			}
		}
	}
	goal := -1
	if reach[ey*W+ex] != 0 {
		goal = ey*W + ex
	} else {
		for r := 1; r <= max(W, H) && goal < 0; r++ {
			bestD := math.Inf(1)
			for y := max(0, ey-r); y <= min(H-1, ey+r); y++ {
				for x := max(0, ex-r); x <= min(W-1, ex+r); x++ {
					if max(absInt(x-ex), absInt(y-ey)) != r || reach[y*W+x] == 0 {
						continue
					}
					if d := jsHypot(float64(x-ex), float64(y-ey)); d < bestD {
						goal, bestD = y*W+x, d
					}
				}
			}
			if r > R && goal < 0 {
				break // destination too far from water connected to the start
			}
		}
	}
	if goal < 0 {
		return nil
	}
	reachTime := time.Since(t0)

	cells := astar(grid, near, reach, W, H, seeds, int32(goal))
	if cells == nil {
		return nil
	}
	return &searchResult{cells: cells, goal: int32(goal), reachTime: reachTime}
}

var dirs = [8]struct {
	dx, dy int
	step   float64
}{
	{1, 0, 1}, {-1, 0, 1}, {0, 1, 1}, {0, -1, 1},
	{1, 1, math.Sqrt2}, {1, -1, math.Sqrt2}, {-1, 1, math.Sqrt2}, {-1, -1, math.Sqrt2},
}

// astar: 8 directions, no corner cutting, octile heuristic, coast penalty and unknown-depth cost.
// g and f are float32 like the TS Float32Arrays; the heap is the TS binary heap.
func astar(grid, near, reach []uint8, W, H int, seeds []seed, goal int32) []int32 {
	N := W * H
	g := make([]float32, N)
	inf := float32(math.Inf(1))
	for i := range g {
		g[i] = inf
	}
	parent := make([]int32, N)
	for i := range parent {
		parent[i] = -1
	}
	closed := make([]uint8, N)
	f := make([]float32, N)
	gx := int(goal) % W
	gy := int(goal) / W
	h := func(i int) float64 {
		dx := float64(absInt(i%W - gx))
		dy := float64(absInt(i/W - gy))
		return math.Max(dx, dy) + (math.Sqrt2-1)*math.Min(dx, dy)
	}
	heap := make([]int32, 0, 4096)
	push := func(i int32) {
		heap = append(heap, i)
		k := len(heap) - 1
		for k > 0 {
			p := (k - 1) >> 1
			if f[heap[p]] <= f[heap[k]] {
				break
			}
			heap[p], heap[k] = heap[k], heap[p]
			k = p
		}
	}
	pop := func() int32 {
		top := heap[0]
		last := heap[len(heap)-1]
		heap = heap[:len(heap)-1]
		if len(heap) > 0 {
			heap[0] = last
			k := 0
			for {
				l := 2*k + 1
				r := l + 1
				m := k
				if l < len(heap) && f[heap[l]] < f[heap[m]] {
					m = l
				}
				if r < len(heap) && f[heap[r]] < f[heap[m]] {
					m = r
				}
				if m == k {
					break
				}
				heap[m], heap[k] = heap[k], heap[m]
				k = m
			}
		}
		return top
	}
	for _, s := range seeds {
		if reach[s.i] == 0 {
			continue
		}
		g[s.i] = float32(s.d * 1.5)
		f[s.i] = float32(float64(g[s.i]) + h(int(s.i)))
		push(s.i)
	}
	found := false
	for len(heap) > 0 {
		i := pop()
		if closed[i] != 0 {
			continue
		}
		if i == goal {
			found = true
			break
		}
		closed[i] = 1
		x := int(i) % W
		y := int(i) / W
		gi := float64(g[i])
		for _, d := range dirs {
			nx, ny := x+d.dx, y+d.dy
			if nx < 0 || ny < 0 || nx >= W || ny >= H {
				continue
			}
			j := ny*W + nx
			if grid[j] == 0 || closed[j] != 0 {
				continue
			}
			if d.dx != 0 && d.dy != 0 && (grid[y*W+nx] == 0 || grid[ny*W+x] == 0) {
				continue // no cutting corners of land
			}
			coast := 0.0
			if near[j] <= coastPx {
				coast = float64(coastPx+1-near[j]) * 0.25
			}
			unknown := 0.0
			if grid[j] == 2 {
				unknown = 0.1
			}
			cost := d.step * float64(float64(1+coast)+unknown)
			ng := gi + cost
			if ng < float64(g[j]) {
				g[j] = float32(ng)
				parent[j] = i
				f[j] = float32(ng + h(j))
				push(int32(j))
			}
		}
	}
	if !found {
		return nil
	}
	var cells []int32
	for i := goal; i != -1; i = parent[i] {
		cells = append(cells, i)
	}
	for a, b := 0, len(cells)-1; a < b; a, b = a+1, b-1 {
		cells[a], cells[b] = cells[b], cells[a]
	}
	return cells
}

// lineClear: is the Bresenham line a→b in water and at least 2 cells from land (except at its ends)?
func lineClear(grid, near []uint8, W int, a, b int32) bool {
	x0, y0 := int(a)%W, int(a)/W
	x1, y1 := int(b)%W, int(b)/W
	dx, dy := absInt(x1-x0), -absInt(y1-y0)
	sx, sy := -1, -1
	if x0 < x1 {
		sx = 1
	}
	if y0 < y1 {
		sy = 1
	}
	err := dx + dy
	for {
		i := y0*W + x0
		if grid[i] == 0 || (near[i] < 2 && int32(i) != a && int32(i) != b) {
			return false
		}
		if x0 == x1 && y0 == y1 {
			return true
		}
		e2 := 2 * err
		if e2 >= dy {
			err += dy
			x0 += sx
		}
		if e2 <= dx {
			err += dx
			y0 += sy
		}
	}
}

// pull is the string pulling: keep only the turns needed to stay in water, with a margin of 2 cells
// from land (the path's own cells next to the coast are fine; shortcuts mustn't skim headlands).
func pull(grid, near []uint8, W int, cells []int32) []int32 {
	turns := []int32{cells[0]}
	anchor := 0
	for k := 2; k < len(cells); k++ {
		if !lineClear(grid, near, W, cells[anchor], cells[k]) {
			anchor = k - 1
			turns = append(turns, cells[anchor])
		}
	}
	if len(cells) > 1 {
		turns = append(turns, cells[len(cells)-1])
	}
	return turns
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// jsHypot is V8's Math.hypot (max scaling + Kahan summation), so ties between equal distances
// resolve as in the TS.
func jsHypot(a, b float64) float64 {
	a, b = math.Abs(a), math.Abs(b)
	if math.IsInf(a, 0) || math.IsInf(b, 0) {
		return math.Inf(1)
	}
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.NaN()
	}
	m := math.Max(a, b)
	if m == 0 {
		return 0
	}
	sum, comp := 0.0, 0.0
	for _, v := range [2]float64{a, b} {
		n := v / m
		summand := float64(n*n) - comp
		pre := sum + summand
		comp = (pre - sum) - summand
		sum = pre
	}
	return math.Sqrt(sum) * m
}

// --- Leg checks ----------------------------------------------------------------------------------

// LegBlocked: does the straight leg a→b (as drawn on the map) cross land, drying areas or water
// shallower than minDepth? It samples every grid cell along it at CheckZoom; a couple of cells next
// to each end are allowed (ports, approach points sit on the coast). Returns where, or nil.
func LegBlocked(ctx context.Context, a, b LonLat, minDepth float64) (*LonLat, error) {
	return LegBlockedZ(ctx, a, b, minDepth, CheckZoom)
}

// LegBlockedZ is LegBlocked at zoom z.
func LegBlockedZ(ctx context.Context, a, b LonLat, minDepth float64, z int) (*LonLat, error) {
	if math.Abs(a[0]-b[0]) > 180 {
		return nil, nil // across ±180°: not checked
	}
	ax, ay := lonToPx(a[0], z), latToPx(a[1], z)
	bx, by := lonToPx(b[0], z), latToPx(b[1], z)
	steps := int(math.Max(1, math.Ceil(jsHypot(bx-ax, by-ay))))
	const skip = 3
	n := 1 << z
	// Load every tile the leg crosses first (in parallel), then check the samples without waiting.
	type txy struct{ tx, ty int }
	seen := map[txy]bool{}
	var need []tileKey
	add := func(px, py float64) {
		tx, ty := int(math.Floor(px/tileSize)), int(math.Floor(py/tileSize))
		if ty >= 0 && ty < n && !seen[txy{tx, ty}] {
			seen[txy{tx, ty}] = true
			need = append(need, tileKey{z, wrapTile(tx, n), ty})
		}
	}
	at := func(k int) (float64, float64) {
		return ax + (bx-ax)*float64(k)/float64(steps), ay + (by-ay)*float64(k)/float64(steps)
	}
	for k := skip; k <= steps-skip; k += max(1, tileSize/4) {
		add(at(k))
	}
	add(ax, ay)
	add(bx, by)
	loaded, err := preload(ctx, need)
	if err != nil {
		return nil, err
	}
	run := 0
	lastTx, lastTy := math.MinInt, math.MinInt
	var elev Elev
	for k := skip; k <= steps-skip; k++ {
		px, py := at(k)
		tx, ty := int(math.Floor(px/tileSize)), int(math.Floor(py/tileSize))
		if ty < 0 || ty >= n {
			continue
		}
		if tx != lastTx || ty != lastTy {
			lastTx, lastTy = tx, ty
			key := tileKey{z, wrapTile(tx, n), ty}
			var ok bool
			if elev, ok = loaded[key]; !ok { // tile corner not preloaded
				if elev, err = elevationTile(ctx, key.z, key.x, key.y); err != nil {
					return nil, err
				}
				loaded[key] = elev
			}
		}
		if elev == nil {
			continue
		}
		v, ok := elev.at((int(math.Floor(py))-ty*tileSize)*tileSize + (int(math.Floor(px)) - tx*tileSize))
		blocked := ok && (v > 0 || (v < 0 && -float64(v) < minDepth))
		if blocked {
			run++
		} else {
			run = 0
		}
		if run >= 2 {
			return &LonLat{pxToLon(px, z), pxToLat(py, z)}, nil // 2+ cells in a row: real land/shallows
		}
	}
	return nil, nil
}

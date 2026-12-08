// Package eta is the routing half of server/src/ramus/eta.ts: a sea route for an asset ("Google
// Maps directions" for ships), used by GET /eta (handlers/eta.go).
//
// Routes up to ~500 nm follow real coastlines and depths (the Seascape depth grid,
// internal/waterrouter); longer ones use the Eurostat shipping-lane network (internal/searoute) in
// the middle and the depth grid for the first and last ~150 nm. Every leg is then checked against
// the grid and rerouted where it crosses land or shallows, the route is smoothed (shortcuts and
// rounded turns) and checked once more. A route is cached for 30 minutes and followed from the
// asset's position while it stays within 3 nm of it.
package eta

import (
	"container/list"
	"context"
	"errors"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/searoute"
	"openmeteo-server/internal/waterrouter"
)

// LonLat is a [lon, lat] point.
type LonLat = [2]float64

const (
	// MinMovingKn: slower than this, a ship isn't moving (current / average speed ignored).
	MinMovingKn = 0.5
	// FallbackKn is the speed used when none is known.
	FallbackKn = 10.0

	detailedMaxNm = 500 // straight-line distance up to which the whole route uses the depth grid
	endLegNm      = 150 // on longer trips, how much of each end is rerouted on the depth grid

	routeCacheTTL = 30 * time.Minute
	routeCacheMax = 200
	followNm      = 3 // further than this from the cached route, the asset has left it

	maxRepairs     = 40
	shortcutMaxNm  = 400 // longest straight leg tried when removing detours
	cornerMaxNm    = 15  // how far before/after a turn the rounding starts (at most)
	methodDetailed = "detailed"
	methodHybrid   = "hybrid"
	methodNetwork  = "network"
)

// Plan is a route: the path, dashed approach legs, passages crossed and how it was made.
type Plan struct {
	Path     []LonLat   `json:"path"`
	Approach [][]LonLat `json:"approach"`
	Passages []string   `json:"passages"`
	// Method is "detailed" (depth grid), "hybrid" (lanes + grid) or "network" (lanes only).
	Method       string   `json:"method"`
	DetailMeters *float64 `json:"detailMeters"`
	// Warning, e.g. no way through deep enough for the draft.
	Warning *string `json:"warning,omitempty"`
}

func (p *Plan) clone() *Plan { c := *p; return &c }

// Error is an error with an HTTP status (the TS HttpError), e.g. 422 for no sea route.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func nm(a, b LonLat) float64      { return geo.NmXY(a, b) }
func lineNm(pts []LonLat) float64 { return geo.LineNmXY(pts) }

// LineNm is the length of a [lon, lat] polyline in nautical miles.
func LineNm(pts []LonLat) float64 { return lineNm(pts) }

// networkRoute is the shipping-lane route (Eurostat network) with straight approach legs.
func networkRoute(from, to LonLat) (*Plan, error) {
	r, err := searoute.SeaRoute(from, to, searoute.Options{Units: "nauticalmiles", ReturnPassages: true, MaxSnapDistanceKm: 250})
	if err != nil {
		var snap *searoute.SnapFailedError
		if errors.As(err, &snap) {
			side := "destination"
			if snap.Side == "origin" {
				side = "asset"
			}
			return nil, &Error{422, "The " + side + " is too far from navigable water for a sea route"}
		}
		if errors.Is(err, searoute.ErrNoRoute) {
			return nil, &Error{422, "No sea route found between these points"}
		}
		return nil, err
	}
	network := r.Coordinates
	passages := r.Passages
	if passages == nil {
		passages = []string{}
	}
	approach := [][]LonLat{}
	if nm(from, network[0]) > 0.05 {
		approach = append(approach, []LonLat{from, network[0]})
	}
	if nm(network[len(network)-1], to) > 0.05 {
		approach = append(approach, []LonLat{network[len(network)-1], to})
	}
	return &Plan{Path: network, Approach: approach, Passages: passages, Method: methodNetwork}, nil
}

type gridResult struct {
	*waterrouter.Route
	shallow bool
}

// gridRoute is the detailed route on the coastline/depth grid; wider search areas if the first finds
// no way through, then (with a draft) the shallow-water route, flagged.
func gridRoute(ctx context.Context, from, to LonLat, minDepth float64) (*gridResult, error) {
	for _, pad := range []float64{0.35, 1, 2.5} {
		r, err := waterrouter.WaterRoute(ctx, from, to, waterrouter.Options{MinDepth: minDepth, Pad: pad})
		if err != nil || r != nil {
			return wrapGrid(r, false), err
		}
	}
	if minDepth > 0 {
		for _, pad := range []float64{0.35, 1} {
			r, err := waterrouter.WaterRoute(ctx, from, to, waterrouter.Options{MinDepth: 0, Pad: pad})
			if err != nil || r != nil {
				return wrapGrid(r, true), err
			}
		}
	}
	return nil, nil
}

func wrapGrid(r *waterrouter.Route, shallow bool) *gridResult {
	if r == nil {
		return nil
	}
	return &gridResult{r, shallow}
}

func shallowWarning(minDepth float64) *string {
	s := "No way through found that is at least " + jsNumberString(minDepth) +
		" m deep everywhere (e.g. a river bar or shallow strait); the route shown includes shallower water."
	return &s
}

// vertexAfter is the index of the first vertex at least nmFromStart along the line from its start.
func vertexAfter(line []LonLat, nmFromStart float64) int {
	acc := 0.0
	for i := 1; i < len(line); i++ {
		acc += nm(line[i-1], line[i])
		if acc >= nmFromStart {
			return i
		}
	}
	return len(line) - 1
}

// PlanRoute is the first route: depth grid for short trips, lanes + grid ends for long ones.
func PlanRoute(ctx context.Context, from, to LonLat, minDepth float64) (*Plan, error) {
	// Short and medium trips: the whole way on the depth grid (follows coasts, bays, straits, rivers).
	if nm(from, to) <= detailedMaxNm {
		r, err := gridRoute(ctx, from, to, minDepth)
		if err != nil {
			return nil, err
		}
		if r != nil {
			p := &Plan{Path: r.Path, Approach: r.Approach, Passages: []string{}, Method: methodDetailed, DetailMeters: ptr(r.CellMeters)}
			if r.shallow {
				p.Warning = shallowWarning(minDepth)
			}
			return p, nil
		}
		return networkRoute(from, to)
	}
	// Long trips: shipping lanes in the middle, depth grid for the first and last stretch.
	net, err := networkRoute(from, to)
	if err != nil {
		return nil, err
	}
	line := net.Path
	if len(line) < 2 {
		return net, nil
	}
	a := vertexAfter(line, endLegNm)
	rev := make([]LonLat, len(line))
	for i, p := range line {
		rev[len(line)-1-i] = p
	}
	b := len(line) - 1 - vertexAfter(rev, endLegNm)
	if b <= a {
		return net, nil
	}
	var head, tail *gridResult
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) { head, err = gridRoute(gctx, from, line[a], minDepth); return })
	g.Go(func() (err error) { tail, err = gridRoute(gctx, line[b], to, minDepth); return })
	if err := g.Wait(); err != nil {
		return nil, err
	}
	// The same pieces as the TS (which skips line[a] / line[b] when that end has no grid route).
	var path []LonLat
	if head != nil {
		path = append(path, head.Path...)
	} else {
		path = append(append(path, from), line[:a]...)
	}
	path = append(path, line[a+1:b]...)
	if tail != nil {
		path = append(path, tail.Path...)
	} else {
		path = append(append(path, line[b+1:]...), to)
	}
	approach := [][]LonLat{}
	if head != nil {
		approach = append(approach, head.Approach...)
	} else {
		approach = append(approach, net.Approach[:min(1, len(net.Approach))]...)
	}
	if tail != nil {
		approach = append(approach, tail.Approach...)
	} else if len(net.Approach) > 0 {
		approach = append(approach, net.Approach[len(net.Approach)-1])
	}
	p := &Plan{Path: path, Approach: approach, Passages: net.Passages, Method: methodNetwork}
	if head != nil || tail != nil {
		p.Method = methodHybrid
	}
	if head != nil {
		p.DetailMeters = ptr(head.CellMeters)
	} else if tail != nil {
		p.DetailMeters = ptr(tail.CellMeters)
	}
	if (head != nil && head.shallow) || (tail != nil && tail.shallow) {
		p.Warning = shallowWarning(minDepth)
	}
	return p, nil
}

func ptr[T any](v T) *T { return &v }

// RepairLegs checks every leg against the depth grid (~300 m) and reroutes any that crosses land,
// drying areas or water shallower than the draft — e.g. a shipping-lane leg cutting across an island.
func RepairLegs(ctx context.Context, plan *Plan, minDepth float64) (*Plan, error) {
	out := []LonLat{plan.Path[0]}
	repairs := 0
	var unresolved *LonLat
	for i := 1; i < len(plan.Path); i++ {
		a := out[len(out)-1]
		b := plan.Path[i]
		var hit *LonLat
		if repairs < maxRepairs {
			var err error
			if hit, err = waterrouter.LegBlocked(ctx, a, b, minDepth); err != nil {
				return nil, err
			}
		}
		if hit == nil {
			out = append(out, b)
			continue
		}
		repairs++
		fix, err := waterrouter.WaterRoute(ctx, a, b, waterrouter.Options{MinDepth: minDepth, Pad: 0.35})
		if err != nil {
			return nil, err
		}
		if fix == nil {
			if fix, err = waterrouter.WaterRoute(ctx, a, b, waterrouter.Options{MinDepth: minDepth, Pad: 1}); err != nil {
				return nil, err
			}
		}
		if fix != nil && len(fix.Approach) == 0 {
			out = append(out, fix.Path[1:]...)
		} else {
			out = append(out, b)
			if unresolved == nil {
				unresolved = hit
			}
		}
	}
	repaired := plan.clone()
	repaired.Path = out
	if repairs > 0 && plan.Method == methodNetwork {
		repaired.Method = methodHybrid
	}
	if unresolved != nil {
		w := "Part of the route may cross land or shallow water near " + geo.ToFixedString(unresolved[1], 2) + ", " +
			geo.ToFixedString(unresolved[0], 2) + " (no way around found in the map data)."
		repaired.Warning = &w
	}
	return repaired, nil
}

// lerp is the point a fraction t of the way from a to b.
func lerp(a, b LonLat, t float64) LonLat {
	return LonLat{a[0] + float64((b[0]-a[0])*t), a[1] + float64((b[1]-a[1])*t)}
}

// bezier is the quadratic curve s0 → (b) → s1 at 7 points.
func bezier(s0, b, s1 LonLat) []LonLat {
	curve := make([]LonLat, 0, 7)
	for k := 0; k <= 6; k++ {
		t := float64(k) / 6
		u := 1 - t
		var p LonLat
		for d := 0; d < 2; d++ {
			p[d] = float64(float64(u*u)*s0[d]) + float64(float64(float64(2*u)*t)*b[d]) + float64(float64(t*t)*s1[d])
		}
		curve = append(curve, p)
	}
	return curve
}

// SmoothRoute: 1. drop detours — from each point, go straight to the farthest later point that can be
// reached in water; 2. round the remaining turns with a short curve (only where it stays in water).
func SmoothRoute(ctx context.Context, plan *Plan, minDepth float64) (*Plan, error) {
	p := plan.Path
	if len(p) < 3 {
		return plan, nil
	}
	blocked := func(a, b LonLat) (bool, error) {
		hit, err := waterrouter.LegBlocked(ctx, a, b, minDepth)
		return hit != nil, err
	}

	// 1. Shortcuts.
	direct := []LonLat{p[0]}
	for i := 0; i < len(p)-1; {
		best := i + 1
		along := nm(p[i], p[i+1])
		for j := i + 2; j < len(p); j++ {
			along += nm(p[j-1], p[j])
			if nm(p[i], p[j]) > shortcutMaxNm {
				break
			}
			bl, err := blocked(p[i], p[j])
			if err != nil {
				return nil, err
			}
			if bl {
				// Keep looking a little further: a later point may still be in sight past a headland.
				if j-best > 3 {
					break
				}
				continue
			}
			best = j
		}
		direct = append(direct, p[best])
		i = best
	}

	// 2. Rounded corners (quadratic curve through each turn).
	out := []LonLat{direct[0]}
	for i := 1; i < len(direct)-1; i++ {
		a := out[len(out)-1]
		b := direct[i]
		c := direct[i+1]
		lenIn := nm(a, b)
		lenOut := nm(b, c)
		cut := math.Min(cornerMaxNm, math.Min(lenIn*0.3, lenOut*0.3))
		if cut < 0.2 {
			out = append(out, b)
			continue
		}
		s0 := lerp(b, a, cut/lenIn)
		s1 := lerp(b, c, cut/lenOut)
		curve := bezier(s0, b, s1)
		ok := true
		for k := 1; k < len(curve) && ok; k++ {
			bl, err := blocked(curve[k-1], curve[k])
			if err != nil {
				return nil, err
			}
			ok = !bl
		}
		if ok {
			bl, err := blocked(a, s0)
			if err != nil {
				return nil, err
			}
			ok = !bl
		}
		if ok {
			out = append(out, curve...)
		} else {
			out = append(out, b)
		}
	}
	out = append(out, direct[len(direct)-1])
	smooth := plan.clone()
	smooth.Path = out
	return smooth, nil
}

// --- Route cache --------------------------------------------------------------------------------

// CachedRoute is a calculated route and the asset position it was calculated from.
type CachedRoute struct {
	Plan *Plan
	At   time.Time
	From LonLat
}

// FollowRoute is the cached route from the asset's current position on, or nil if it's no longer on it.
func FollowRoute(c *CachedRoute, pos LonLat) *Plan {
	plan := c.Plan
	// The dashed approach from the original start (e.g. down a river) is part of what can be followed.
	startIdx := -1
	for i, l := range plan.Approach {
		if nm(l[0], c.From) < 0.01 {
			startIdx = i
			break
		}
	}
	var otherLegs [][]LonLat
	for i, l := range plan.Approach {
		if i != startIdx {
			otherLegs = append(otherLegs, l)
		}
	}
	type candidate struct {
		seg        int
		onApproach bool
		point      LonLat
		dist       float64
	}
	var best *candidate
	if startIdx >= 0 {
		leg := plan.Approach[startIdx]
		pt, d := geo.ProjectOnSegment(pos, leg[0], leg[1])
		best = &candidate{0, true, pt, d}
	}
	for i := 1; i < len(plan.Path); i++ {
		pt, d := geo.ProjectOnSegment(pos, plan.Path[i-1], plan.Path[i])
		if best == nil || d < best.dist {
			best = &candidate{i, false, pt, d}
		}
	}
	if best == nil || best.dist > followNm {
		return nil
	}
	out := plan.clone()
	if best.onApproach {
		out.Approach = append([][]LonLat{{pos, plan.Approach[startIdx][1]}}, otherLegs...)
		return out
	}
	path := append([]LonLat{best.point}, plan.Path[best.seg:]...)
	approach := [][]LonLat{}
	if best.dist > 0.05 {
		approach = append(approach, []LonLat{pos, best.point})
	} else {
		path[0] = pos
	}
	out.Path = path
	out.Approach = append(approach, otherLegs...)
	return out
}

type cacheEntry struct {
	key   string
	route *CachedRoute
}

var (
	cacheMu    sync.Mutex
	cacheOrder = list.New() // insertion order, oldest first
	cacheIndex = map[string]*list.Element{}
)

func cacheGet(key string) *CachedRoute {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if el, ok := cacheIndex[key]; ok {
		return el.Value.(*cacheEntry).route
	}
	return nil
}

func cacheSet(key string, c *CachedRoute) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if el, ok := cacheIndex[key]; ok {
		cacheOrder.Remove(el)
	}
	cacheIndex[key] = cacheOrder.PushBack(&cacheEntry{key, c})
	if cacheOrder.Len() > routeCacheMax {
		old := cacheOrder.Front()
		cacheOrder.Remove(old)
		delete(cacheIndex, old.Value.(*cacheEntry).key)
	}
}

// CacheKey is the route cache key for an asset, destination and draft.
func CacheKey(assetID string, to LonLat, minDepth float64) string {
	return assetID + "|" + geo.ToFixedString(to[1], 4) + "," + geo.ToFixedString(to[0], 4) + "|" + jsNumberString(minDepth)
}

// Calculate makes a fresh route: plan → reroute legs that cross land/shallows → smooth (shortcuts +
// rounded turns) → final check of every leg.
func Calculate(ctx context.Context, from, to LonLat, minDepth float64) (*Plan, error) {
	t0 := time.Now()
	p1, err := PlanRoute(ctx, from, to, minDepth)
	if err != nil {
		return nil, err
	}
	t1 := time.Now()
	p2, err := RepairLegs(ctx, p1, minDepth)
	if err != nil {
		return nil, err
	}
	t2 := time.Now()
	p3, err := SmoothRoute(ctx, p2, minDepth)
	if err != nil {
		return nil, err
	}
	t3 := time.Now()
	made, err := RepairLegs(ctx, p3, minDepth)
	if err != nil {
		return nil, err
	}
	if os.Getenv("ETA_DEBUG") != "" {
		log.Printf("[eta] plan %d ms (%d pts) · repair %d ms (%d) · smooth %d ms (%d) · final check %d ms (%d)",
			t1.Sub(t0).Milliseconds(), len(p1.Path), t2.Sub(t1).Milliseconds(), len(p2.Path),
			t3.Sub(t2).Milliseconds(), len(p3.Path), time.Since(t3).Milliseconds(), len(made.Path))
	}
	return made, nil
}

// Route returns the route for an asset at `from` to `to`: a route calculated in the last 30 minutes
// for the same asset/destination/draft is reused while the asset stays on it (remaining route from
// where it is now), unless fresh; otherwise a new one is calculated and cached. calculatedAt is when
// the route was calculated.
func Route(ctx context.Context, assetID string, from, to LonLat, minDepth float64, fresh bool) (plan *Plan, calculatedAt time.Time, err error) {
	key := CacheKey(assetID, to, minDepth)
	var cached *CachedRoute
	if !fresh {
		cached = cacheGet(key)
	}
	if cached != nil && time.Since(cached.At) < routeCacheTTL {
		plan = FollowRoute(cached, from)
	}
	if plan == nil {
		made, err := Calculate(ctx, from, to, minDepth)
		if err != nil {
			return nil, time.Time{}, err
		}
		cached = &CachedRoute{Plan: made, At: time.Now(), From: from}
		cacheSet(key, cached)
		plan = made
	}
	return plan, cached.At, nil
}

// jsNumberString is String(number) (as internal/ramus).
func jsNumberString(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	a := math.Abs(f)
	if a >= 1e21 || a < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		exp = strings.TrimLeft(exp[1:], "0")
		return mant + "e" + string(sign) + exp
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

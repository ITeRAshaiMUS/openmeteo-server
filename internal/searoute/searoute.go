// Package searoute is a Go port of the parts of the npm library searoute-ts 2.3.1 (MIT, see
// data/LICENSE-searoute-ts) that the server uses: seaRoute over the Eurostat marnet_plus_20km
// network with canal/strait restrictions and passage reporting, and the bundled PORTS list.
//
// The routing reproduces geojson-path-finder 2.1.0 (vertex keys rounded to 1e-5, degree-2
// compaction, phantom start/finish nodes, tinyqueue Dijkstra) and the @turf 7.4.0 distance /
// point-to-line-distance maths step by step, so routes match the JavaScript library vertex for
// vertex (see searoute_test.go and testdata/gen_golden.mjs).
//
// Everything is safe for concurrent use. The network is parsed and the default graph built on
// first use (or by calling Warm).
package searoute

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"openmeteo-server/internal/geo"
)

//go:embed data/marnet-20km.geojson
var marnetJSON []byte

// ErrNoRoute matches (errors.Is) every *NoRouteError.
var ErrNoRoute = errors.New("searoute: no sea route found")

// ErrSnapFailed matches (errors.Is) every *SnapFailedError.
var ErrSnapFailed = errors.New("searoute: failed to snap to the maritime network")

// NoRouteError is searoute-ts' NoRouteError: no path between the snapped origin and destination
// (including when both snap to the same network vertex).
type NoRouteError struct{ Msg string }

func (e *NoRouteError) Error() string        { return e.Msg }
func (e *NoRouteError) Is(target error) bool { return target == ErrNoRoute }

func newNoRoute() *NoRouteError {
	return &NoRouteError{Msg: "No sea route found between origin and destination"}
}

// SnapFailedError is searoute-ts' SnapFailedError: the point is farther than MaxSnapDistanceKm
// from every network line.
type SnapFailedError struct {
	Side       string  // "origin" or "destination"
	DistanceKm float64 // distance to the nearest line (+Inf when the network is empty)
}

func (e *SnapFailedError) Error() string {
	msg := "Failed to snap " + e.Side + " to the maritime network"
	if !math.IsInf(e.DistanceKm, 0) && !math.IsNaN(e.DistanceKm) {
		msg += " (nearest line is " + geo.ToFixedString(e.DistanceKm, 1) + " km away)"
	}
	return msg
}
func (e *SnapFailedError) Is(target error) bool { return target == ErrSnapFailed }

// Options mirrors the subset of searoute-ts SeaRouteOptions the server uses.
type Options struct {
	// Units of Route.Length / GreatCircleLength (a @turf unit name); "" means "nauticalmiles".
	Units string
	// MaxSnapDistanceKm rejects points farther than this from the network with a
	// *SnapFailedError. 0 (or negative) means no limit, like leaving the JS option undefined.
	MaxSnapDistanceKm float64
	// Restrictions are passages to avoid (suez, panama, malacca, bosporus, ...).
	Restrictions []string
	// AllowArctic disables the default northwest/northeast passage restrictions.
	AllowArctic bool
	// ReturnPassages fills Route.Passages.
	ReturnPassages bool
}

// Route is the GeoJSON LineString feature seaRoute returns, flattened.
type Route struct {
	// Coordinates are the network vertices of the route, [lon, lat], longitudes wrapped to
	// [-180, 180] (the route may jump across the antimeridian).
	Coordinates       [][2]float64
	Length            float64 // in Units
	Units             string
	BBox              BBox
	GreatCircleLength float64 // origin → destination, in Units
	DetourRatio       float64
	OriginSnapKm      float64
	DestinationSnapKm float64
	// Passages crossed, in route order (nil unless Options.ReturnPassages; then never nil).
	Passages []string
}

type feature struct {
	coords [][2]float64
	pass   string
	// Snapping prefilter: every point of the line lies within reach (radians, the summed segment
	// lengths) of its first vertex, whose unit vector is first; cosR/sinR = cos/sin(reach).
	first             vec3
	reach, cosR, sinR float64
}

type network struct {
	feats []feature
	topo  *topology
}

var (
	netOnce sync.Once
	net     *network

	findersMu sync.Mutex
	finders   = map[string]*finderEntry{}
)

type finderEntry struct {
	once sync.Once
	g    *pathGraph
}

func loadNetwork() *network {
	netOnce.Do(func() {
		var fc struct {
			Features []struct {
				Properties struct {
					Pass string `json:"pass"`
				} `json:"properties"`
				Geometry struct {
					Type        string       `json:"type"`
					Coordinates [][2]float64 `json:"coordinates"`
				} `json:"geometry"`
			} `json:"features"`
		}
		if err := json.Unmarshal(marnetJSON, &fc); err != nil {
			panic("searoute: embedded network: " + err.Error())
		}
		n := &network{feats: make([]feature, 0, len(fc.Features))}
		for _, f := range fc.Features {
			if f.Geometry.Type != "LineString" {
				continue
			}
			ft := feature{coords: f.Geometry.Coordinates, pass: f.Properties.Pass}
			for i := 1; i < len(ft.coords); i++ {
				ft.reach += haversineRad(ft.coords[i-1], ft.coords[i])
			}
			ft.first = lngLatToVector(ft.coords[0])
			ft.cosR, ft.sinR = math.Cos(ft.reach), math.Sin(ft.reach)
			n.feats = append(n.feats, ft)
		}
		n.topo = buildTopology(n.feats)
		net = n
	})
	return net
}

// Warm parses the network and builds the graph for the default restrictions (arctic passages
// closed), so the first Route call does not pay for it.
func Warm() {
	_, _ = finderFor(resolveRestrictions(Options{}))
}

func resolveRestrictions(o Options) []string {
	all := slices.Clone(o.Restrictions)
	if !o.AllowArctic {
		all = append(all, "northwest", "northeast")
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range all {
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// finderFor is buildFinder: one cached graph per restriction set.
func finderFor(restrictions []string) (*pathGraph, error) {
	uniq := map[string]bool{}
	var keys []string
	for _, r := range restrictions {
		if !uniq[r] {
			uniq[r] = true
			keys = append(keys, r)
		}
	}
	sort.Strings(keys)
	native := map[string]bool{}
	var boxes []BBox
	for _, r := range restrictions {
		c := canonicalizePassage(r)
		if nativePassLabels[c] {
			native[c] = true
		} else if bb, ok := PassageBBoxes[r]; ok {
			boxes = append(boxes, bb...)
		} else {
			return nil, fmt.Errorf("searoute: unknown passage %q", r)
		}
	}
	key := strings.Join(keys, ",")

	findersMu.Lock()
	e, ok := finders[key]
	if !ok {
		e = &finderEntry{}
		finders[key] = e
	}
	findersMu.Unlock()

	e.once.Do(func() {
		n := loadNetwork()
		var weight weightFunc
		if key == "" {
			weight = func(a, b [2]float64, _ string) float64 { return distanceKm(a, b) }
		} else {
			weight = func(a, b [2]float64, pass string) float64 {
				if pass != "" && native[pass] {
					return 0
				}
				if len(boxes) > 0 && edgeIntersectsAny(a, b, boxes) {
					return 0
				}
				return distanceKm(a, b)
			}
		}
		e.g = buildPathGraph(n.topo, weight)
	})
	return e.g, nil
}

// snap is snapToNetwork: the nearest line by @turf/point-to-line-distance (first one wins ties),
// then that line's nearest vertex by @turf/distance.
//
// Evaluating the turf distance for all ~30k lines is the slow part, so lines that provably
// cannot be the nearest are skipped: an upper bound U on the answer comes from the line whose
// first vertex is closest, and a line is skipped when its first vertex is farther than
// reach + U (+ a margin far above rounding error) from the point, since then every point on it
// is farther than U. The remaining lines are evaluated in network order with the same strict <
// as the JS, so the chosen line (including ties) is unchanged.
func snap(n *network, p [2]float64, side string, maxKm float64) ([2]float64, float64, error) {
	bestIdx := -1
	best := math.Inf(1)
	if len(n.feats) > 0 {
		P := lngLatToVector(p)
		cand, candDot := 0, math.Inf(-1)
		for i := range n.feats {
			if d := dot3(P, n.feats[i].first); d > candDot {
				cand, candDot = i, d
			}
		}
		const margin = 1e-7 // radians (~0.6 m)
		u := pointToLineDistanceKm(p, n.feats[cand].coords)/kmFactor + margin
		cu, su := math.Cos(u), math.Sin(u)
		for i := range n.feats {
			f := &n.feats[i]
			// skip when angle(P, first) > reach + u, i.e. dot < cos(reach + u) (if < pi)
			if f.reach+u < math.Pi && dot3(P, f.first) < f.cosR*cu-f.sinR*su {
				continue
			}
			if d := pointToLineDistanceKm(p, f.coords); d < best {
				best = d
				bestIdx = i
			}
		}
	}
	if bestIdx < 0 {
		return [2]float64{}, 0, &SnapFailedError{Side: side, DistanceKm: math.Inf(1)}
	}
	if maxKm > 0 && best > maxKm {
		return [2]float64{}, 0, &SnapFailedError{Side: side, DistanceKm: best}
	}
	var nearest [2]float64
	found := false
	vbest := math.Inf(1)
	for _, c := range n.feats[bestIdx].coords {
		if d := distanceKm(p, c); d < vbest {
			vbest = d
			nearest = c
			found = true
		}
	}
	if !found {
		return [2]float64{}, 0, &SnapFailedError{Side: side, DistanceKm: best}
	}
	return nearest, vbest, nil
}

// unitToKm is searoute-ts' unitToKm (used for the great-circle length and detour ratio).
func unitToKm(u string) float64 {
	switch u {
	case "kilometers":
		return 1
	case "meters":
		return 0.001
	case "miles":
		return 1.609344
	case "nauticalmiles":
		return 1.852
	case "feet":
		return 0.0003048
	case "inches":
		return 0.0000254
	case "yards":
		return 0.0009144
	case "centimeters", "centimetres":
		return 0.00001
	case "millimeters", "millimetres":
		return 0.000001
	default:
		return 1
	}
}

// SeaRoute computes the shortest sea route from origin to destination ([lon, lat]), like
// searoute-ts seaRoute(origin, destination, { network: marnet-20km, ...opts }).
//
// Errors: *SnapFailedError (errors.Is ErrSnapFailed), *NoRouteError (errors.Is ErrNoRoute), or
// a plain error for an unknown unit / passage name.
func SeaRoute(origin, destination [2]float64, opts Options) (*Route, error) {
	units := opts.Units
	if units == "" {
		units = "nauticalmiles"
	}
	factor, ok := unitFactors[units]
	if !ok {
		return nil, fmt.Errorf("searoute: %s units is invalid", units)
	}
	g, err := finderFor(resolveRestrictions(opts))
	if err != nil {
		return nil, err
	}
	n := loadNetwork()

	o, oKm, err := snap(n, origin, "origin", opts.MaxSnapDistanceKm)
	if err != nil {
		return nil, err
	}
	d, dKm, err := snap(n, destination, "destination", opts.MaxSnapDistanceKm)
	if err != nil {
		return nil, err
	}
	if o == d {
		return nil, &NoRouteError{Msg: "Origin and destination snap to the same network vertex (" +
			geo.ToFixedString(oKm, 1) + " km and " + geo.ToFixedString(dKm, 1) + " km away); " +
			"they are closer together than the network resolution"}
	}
	path := g.findPath(o, d)
	if len(path) < 2 {
		return nil, newNoRoute()
	}

	lenKm := lineLength(path, kmFactor)
	gcKm := distanceKm(origin, destination)
	r := &Route{
		Coordinates:       path,
		Length:            lineLength(path, factor),
		Units:             units,
		BBox:              bboxOf(path),
		GreatCircleLength: gcKm / unitToKm(units),
		DetourRatio:       1,
		OriginSnapKm:      oKm,
		DestinationSnapKm: dKm,
	}
	if gcKm > 0 {
		r.DetourRatio = lenKm / gcKm
	}
	if opts.ReturnPassages {
		r.Passages = passagesAlong(path)
	}
	return r, nil
}

func bboxOf(coords [][2]float64) BBox {
	b := BBox{math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)}
	for _, c := range coords {
		b[0] = math.Min(b[0], c[0])
		b[1] = math.Min(b[1], c[1])
		b[2] = math.Max(b[2], c[0])
		b[3] = math.Max(b[3], c[1])
	}
	return b
}

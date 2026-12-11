// Package etalearn is the learned ETA (phase 4): the speed vessels actually made good on each route,
// by sea state, and the time they waited before berthing, both learned from past voyages
// (collection.voyage_points and port_calls, written by internal/voyage).
//
// The pure half lives here: sea-state bins, training windows, aggregation into the eta_speeds and
// port_waits tables, and Predict, which turns a distance to go into an ETA by the most specific
// level that has enough past voyages. Nothing here touches the database.
package etalearn

import (
	"math"
	"slices"
	"sort"
	"time"
)

// Model names in collection.eta_predictions.
const (
	ModelBaseline = "baseline"   // route distance ÷ (current SOG, else 6 h average, else 10 kn)
	ModelLearned  = "learned-v1" // learned speed + port wait
	ModelAIS      = "ais"        // the ETA the crew typed into AIS
)

// Any is the wildcard of eta_speeds / port_waits: every route, every vessel ("*") or any bin (-1).
const (
	AnyKey = "*"
	AnyBin = -1
)

const (
	// MinVoyages is how many past voyages a speed level needs before it is used.
	MinVoyages = 3
	// MinWaits is how many port calls a waiting time needs.
	MinWaits = 3
	// WindowSpan is the length of one training window.
	WindowSpan = 30 * time.Minute
	// MaxKn: faster than this along the route is a jump in the distance, not speed.
	MaxKn = 25.0
	// MaxWait: longer than this between zone entry and berth is not waiting (repairs, lay-up).
	MaxWait = 14 * 24 * time.Hour
)

// Wave height bins (m): calm < 0.5 ≤ slight < 1.25 ≤ moderate < 2.5 ≤ rough.
var waveEdges = []float64{0.5, 1.25, 2.5}

// Head-wind bins (kn, positive = from ahead): following ≤ -10 < beam < 10 ≤ head.
var headEdges = []float64{-10, 10}

// WaveBin is the bin of a wave height; AnyBin when unknown.
func WaveBin(m *float64) int { return bin(m, waveEdges) }

// HeadBin is the bin of a head-wind component; AnyBin when unknown.
func HeadBin(kn *float64) int { return bin(kn, headEdges) }

func bin(v *float64, edges []float64) int {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return AnyBin
	}
	return sort.Search(len(edges), func(i int) bool { return *v < edges[i] })
}

// RouteKey is the eta_speeds route of a port pair, as voyage_points.features.route has it.
func RouteKey(fromKey, toKey string) string {
	if fromKey == "" || toKey == "" {
		return ""
	}
	return fromKey + ">" + toKey
}

// --- Training -----------------------------------------------------------------------------------

// TrainPoint is one voyage_points row, as far as training needs it.
type TrainPoint struct {
	Time       time.Time
	DistToGo   *float64 // nm along the reference route; nil = off it
	WaveM      *float64
	WindHeadKn *float64
}

// Window is the speed made good along the route over about WindowSpan of one voyage.
type Window struct {
	VoyageID         int64
	AssetID, Route   string
	Kn               float64
	WaveBin, HeadBin int
}

// Windows cuts a voyage's points (in time order) into consecutive windows of WindowSpan, from the
// first point with a distance to go to the first one at least WindowSpan later. Windows with a
// growing distance or faster than MaxKn are dropped; slow ones are kept, since stops at sea are part
// of the trip.
func Windows(voyageID int64, assetID, route string, pts []TrainPoint) []Window {
	var out []Window
	start := -1
	for i, p := range pts {
		if p.DistToGo == nil {
			continue
		}
		if start < 0 {
			start = i
			continue
		}
		a := pts[start]
		span := p.Time.Sub(a.Time)
		if span < WindowSpan {
			continue
		}
		kn := (*a.DistToGo - *p.DistToGo) / span.Hours()
		if kn >= 0 && kn <= MaxKn {
			out = append(out, Window{voyageID, assetID, route, kn, WaveBin(a.WaveM), HeadBin(a.WindHeadKn)})
		}
		start = i
	}
	return out
}

// SpeedRow is one collection.eta_speeds row.
type SpeedRow struct {
	Route, AssetID         string // or AnyKey
	WaveBin, HeadBin       int    // or AnyBin
	MedianKn, P25Kn, P75Kn float64
	Samples, Voyages       int
}

type speedKey struct {
	route, asset     string
	waveBin, headBin int
}

// Aggregate turns windows into speed rows at every level Predict looks up: per route and vessel, per
// route, and per vessel on any route; each with and without the sea-state bins. Windows without a
// route count only for the vessel levels. Rows under MinVoyages are kept (Predict skips them), so
// the table shows what is still missing.
func Aggregate(ws []Window) []SpeedRow {
	groups := map[speedKey][]Window{}
	for _, w := range ws {
		routes := []string{AnyKey}
		if w.Route != "" {
			routes = append(routes, w.Route)
		}
		for _, r := range routes {
			for _, a := range []string{w.AssetID, AnyKey} {
				if r == AnyKey && a == AnyKey {
					continue
				}
				groups[speedKey{r, a, AnyBin, AnyBin}] = append(groups[speedKey{r, a, AnyBin, AnyBin}], w)
				if w.WaveBin != AnyBin && w.HeadBin != AnyBin {
					k := speedKey{r, a, w.WaveBin, w.HeadBin}
					groups[k] = append(groups[k], w)
				}
			}
		}
	}
	out := make([]SpeedRow, 0, len(groups))
	for k, g := range groups {
		kn := make([]float64, len(g))
		voyages := map[int64]bool{}
		for i, w := range g {
			kn[i] = w.Kn
			voyages[w.VoyageID] = true
		}
		slices.Sort(kn)
		out = append(out, SpeedRow{k.route, k.asset, k.waveBin, k.headBin,
			Quantile(kn, 0.5), Quantile(kn, 0.25), Quantile(kn, 0.75), len(g), len(voyages)})
	}
	slices.SortFunc(out, func(a, b SpeedRow) int {
		switch {
		case a.Route != b.Route:
			return compareStr(a.Route, b.Route)
		case a.AssetID != b.AssetID:
			return compareStr(a.AssetID, b.AssetID)
		case a.WaveBin != b.WaveBin:
			return a.WaveBin - b.WaveBin
		}
		return a.HeadBin - b.HeadBin
	})
	return out
}

func compareStr(a, b string) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// Quantile of sorted values, linear between neighbours (as percentile_cont); 0 for none.
func Quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	pos := q * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := min(lo+1, len(sorted)-1)
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}

// WaitSample is one port call's wait: zone entry (or first stop) to berth.
type WaitSample struct {
	PortKey, AssetID string
	Minutes          float64
}

// WaitRow is one collection.port_waits row.
type WaitRow struct {
	PortKey, AssetID string // AssetID may be AnyKey
	MedianMin        float64
	P75Min           float64
	Samples          int
}

// AggregateWaits is the waiting time per port and vessel and per port; negative and longer than
// MaxWait samples are dropped.
func AggregateWaits(samples []WaitSample) []WaitRow {
	type key struct{ port, asset string }
	groups := map[key][]float64{}
	for _, s := range samples {
		if s.PortKey == "" || s.Minutes < 0 || s.Minutes > MaxWait.Minutes() {
			continue
		}
		for _, a := range []string{s.AssetID, AnyKey} {
			groups[key{s.PortKey, a}] = append(groups[key{s.PortKey, a}], s.Minutes)
		}
	}
	out := make([]WaitRow, 0, len(groups))
	for k, m := range groups {
		slices.Sort(m)
		out = append(out, WaitRow{k.port, k.asset, Quantile(m, 0.5), Quantile(m, 0.75), len(m)})
	}
	slices.SortFunc(out, func(a, b WaitRow) int {
		if a.PortKey != b.PortKey {
			return compareStr(a.PortKey, b.PortKey)
		}
		return compareStr(a.AssetID, b.AssetID)
	})
	return out
}

// --- Prediction ---------------------------------------------------------------------------------

// Tables is the learned speeds and waits (all of them, or just those of one route, vessel and port).
type Tables struct {
	Speeds []SpeedRow
	Waits  []WaitRow
}

// Input is what is known about an underway vessel.
type Input struct {
	AssetID    string
	Route      string // RouteKey; "" = unknown origin or destination port
	ToPortKey  string // "" = destination is not a known port
	DistToGoNm float64
	At         time.Time // time of the position the distance is from
	WaveM      *float64
	WindHeadKn *float64
}

// Speed levels, most specific first.
const (
	LevelRouteVesselSea = "route-vessel-sea"
	LevelRouteSea       = "route-sea"
	LevelRouteVessel    = "route-vessel"
	LevelRoute          = "route"
	LevelVesselSea      = "vessel-sea"
	LevelVessel         = "vessel"
)

// Result is a learned ETA.
type Result struct {
	SpeedKn float64
	// SpeedLow/High are the 25th and 75th percentile speeds; LateETA / EarlyETA follow from them.
	SpeedLowKn, SpeedHighKn float64
	Level                   string // Level*
	Samples, Voyages        int
	WaveBin, HeadBin        int
	ETA                     time.Time // arrival at the destination zone
	EarlyETA, LateETA       time.Time
	// WaitMin is the learned time from arrival to berth; nil when the port has too few calls.
	WaitMin     *float64
	WaitLevel   string // "port-vessel" | "port"
	WaitSamples int
	BerthETA    *time.Time
}

// Predict is the learned ETA by the most specific level with at least MinVoyages voyages; nil when
// none has (the caller keeps today's speed chain).
func Predict(in Input, t Tables) *Result {
	wb, hb := WaveBin(in.WaveM), HeadBin(in.WindHeadKn)
	type level struct {
		name, route, asset string
		wave, head         int
	}
	var levels []level
	if in.Route != "" {
		if wb != AnyBin && hb != AnyBin {
			levels = append(levels, level{LevelRouteVesselSea, in.Route, in.AssetID, wb, hb},
				level{LevelRouteSea, in.Route, AnyKey, wb, hb})
		}
		levels = append(levels, level{LevelRouteVessel, in.Route, in.AssetID, AnyBin, AnyBin},
			level{LevelRoute, in.Route, AnyKey, AnyBin, AnyBin})
	}
	if wb != AnyBin && hb != AnyBin {
		levels = append(levels, level{LevelVesselSea, AnyKey, in.AssetID, wb, hb})
	}
	levels = append(levels, level{LevelVessel, AnyKey, in.AssetID, AnyBin, AnyBin})

	for _, l := range levels {
		i := slices.IndexFunc(t.Speeds, func(r SpeedRow) bool {
			return r.Route == l.route && r.AssetID == l.asset && r.WaveBin == l.wave && r.HeadBin == l.head
		})
		if i < 0 {
			continue
		}
		r := t.Speeds[i]
		if r.Voyages < MinVoyages || !(r.MedianKn > 0) {
			continue
		}
		res := &Result{SpeedKn: r.MedianKn, SpeedLowKn: r.P25Kn, SpeedHighKn: r.P75Kn, Level: l.name,
			Samples: r.Samples, Voyages: r.Voyages, WaveBin: wb, HeadBin: hb}
		dist := max(0, in.DistToGoNm)
		res.ETA = after(in.At, dist, r.MedianKn)
		res.EarlyETA = after(in.At, dist, max(r.P75Kn, r.MedianKn))
		res.LateETA = after(in.At, dist, r.P25Kn)
		if r.P25Kn <= 0 {
			res.LateETA = res.ETA
		}
		addWait(res, in, t.Waits)
		return res
	}
	return nil
}

func after(t time.Time, nm, kn float64) time.Time {
	if !(kn > 0) {
		return t
	}
	return t.Add(time.Duration(nm / kn * float64(time.Hour)))
}

func addWait(res *Result, in Input, waits []WaitRow) {
	if in.ToPortKey == "" {
		return
	}
	for _, l := range []struct{ name, asset string }{{"port-vessel", in.AssetID}, {"port", AnyKey}} {
		i := slices.IndexFunc(waits, func(w WaitRow) bool { return w.PortKey == in.ToPortKey && w.AssetID == l.asset })
		if i < 0 || waits[i].Samples < MinWaits {
			continue
		}
		m := waits[i].MedianMin
		berth := res.ETA.Add(time.Duration(m * float64(time.Minute)))
		res.WaitMin, res.WaitLevel, res.WaitSamples, res.BerthETA = &m, l.name, waits[i].Samples, &berth
		return
	}
}

// BaselineSpeed is today's speed chain without a typed speed: current SOG, else the 6 h average,
// else 10 kn (handlers/eta.go). minMoving is eta.MinMovingKn.
func BaselineSpeed(sog, avg6h *float64, minMoving, fallback float64) (kn float64, source string) {
	switch {
	case sog != nil && *sog >= minMoving:
		return *sog, "current"
	case avg6h != nil && *avg6h >= minMoving:
		return *avg6h, "average"
	}
	return fallback, "default"
}

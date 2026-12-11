package main

import (
	"math"
	"slices"
	"time"

	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/etalearn"
)

// Options select what Evaluate scores.
type Options struct {
	Asset string        `json:"asset,omitempty"` // "" = every vessel
	Route string        `json:"route,omitempty"` // "" = every route
	Every time.Duration `json:"every_ns"`        // minimum spacing between scored points of one voyage
}

// Stat is the error of both models over a set of scored points, in minutes.
type Stat struct {
	N              int     `json:"n"`
	MAEBaseline    float64 `json:"mae_baseline_min"`
	MAELearned     float64 `json:"mae_learned_min"` // falls back to the baseline where Predict has nothing
	BiasBaseline   float64 `json:"bias_baseline_min"`
	BiasLearned    float64 `json:"bias_learned_min"`
	ImprovementPct float64 `json:"improvement_pct"` // (baseline - learned) / baseline
	CoveragePct    float64 `json:"coverage_pct"`    // points where Predict answered
	Fallbacks      int     `json:"fallbacks"`

	sumAbsB, sumAbsL, sumB, sumL float64
	learned                      int
}

func (s *Stat) add(errB, errL float64, learned bool) {
	s.N++
	s.sumAbsB += math.Abs(errB)
	s.sumAbsL += math.Abs(errL)
	s.sumB += errB
	s.sumL += errL
	if learned {
		s.learned++
	} else {
		s.Fallbacks++
	}
}

func (s *Stat) finish() {
	if s.N == 0 {
		return
	}
	n := float64(s.N)
	s.MAEBaseline, s.MAELearned = s.sumAbsB/n, s.sumAbsL/n
	s.BiasBaseline, s.BiasLearned = s.sumB/n, s.sumL/n
	s.CoveragePct = float64(s.learned) / n * 100
	if s.MAEBaseline > 0 {
		s.ImprovementPct = (s.MAEBaseline - s.MAELearned) / s.MAEBaseline * 100
	}
}

// Group is a Stat for one horizon bucket, route or port.
type Group struct {
	Name string `json:"name"`
	Stat
}

// Report is the leave-one-voyage-out backtest of the arrival-at-zone ETA.
type Report struct {
	Voyages  int            `json:"voyages"` // voyages scored
	Overall  Stat           `json:"overall"`
	Horizons []Group        `json:"horizons"` // by time to go
	Routes   []Group        `json:"routes"`
	Levels   map[string]int `json:"levels"` // which Predict level answered
}

// Horizon buckets, by the real time to go.
var horizons = []struct {
	name string
	max  float64 // minutes, exclusive
}{{"0-6 h", 6 * 60}, {"6-24 h", 24 * 60}, {">24 h", math.Inf(1)}}

const noRoute = "(none)"

// Evaluate scores, for each voyage the options select, the baseline and the learned ETA at its points
// (at least opt.Every apart, with a distance to go) against the real time to go. The learned speeds
// come from every OTHER voyage, as the nightly job would have built them without this one. The
// wait at the port is left out: time_to_go_min ends at the zone (see EvaluateWaits).
func Evaluate(vs []etalearn.VoyageTraining, opt Options) Report {
	windows := make([][]etalearn.Window, len(vs))
	for i, v := range vs {
		windows[i] = etalearn.Windows(v.VoyageID, v.AssetID, v.Route, v.Points)
	}
	rep := Report{Horizons: make([]Group, len(horizons)), Levels: map[string]int{}}
	for i := range horizons {
		rep.Horizons[i].Name = horizons[i].name
	}
	routes := map[string]*Stat{}

	for i, v := range vs {
		if (opt.Asset != "" && v.AssetID != opt.Asset) || (opt.Route != "" && v.Route != opt.Route) {
			continue
		}
		idx := scoredPoints(v, opt.Every)
		if len(idx) == 0 {
			continue
		}
		var others []etalearn.Window
		for j, ws := range windows {
			if j != i {
				others = append(others, ws...)
			}
		}
		tables := etalearn.Tables{Speeds: etalearn.Aggregate(others)}
		rep.Voyages++
		rk := v.Route
		if rk == "" {
			rk = noRoute
		}
		rs := routes[rk]
		if rs == nil {
			rs = &Stat{}
			routes[rk] = rs
		}
		for _, k := range idx {
			p, actual := v.Points[k], v.TimeToGoMin[k]
			dist := max(0, *p.DistToGo)
			kn, _ := etalearn.BaselineSpeed(at(v.SOG, k), at(v.SOG60, k), eta.MinMovingKn, eta.FallbackKn)
			base := dist / kn * 60
			learnedMin, learned := base, false
			if r := etalearn.Predict(etalearn.Input{AssetID: v.AssetID, Route: v.Route, DistToGoNm: dist,
				At: p.Time, WaveM: p.WaveM, WindHeadKn: p.WindHeadKn}, tables); r != nil {
				learnedMin, learned = r.ETA.Sub(p.Time).Minutes(), true
				rep.Levels[r.Level]++
			} else {
				rep.Levels["fallback"]++
			}
			errB, errL := base-actual, learnedMin-actual
			rep.Overall.add(errB, errL, learned)
			rs.add(errB, errL, learned)
			for h := range horizons {
				if actual < horizons[h].max {
					rep.Horizons[h].add(errB, errL, learned)
					break
				}
			}
		}
	}

	rep.Overall.finish()
	for h := range rep.Horizons {
		rep.Horizons[h].finish()
	}
	for name, s := range routes {
		s.finish()
		rep.Routes = append(rep.Routes, Group{name, *s})
	}
	sortGroups(rep.Routes)
	return rep
}

// scoredPoints are the indexes of v's points to score: a distance to go and a label, each at least
// every after the previous one.
func scoredPoints(v etalearn.VoyageTraining, every time.Duration) []int {
	var out []int
	var last time.Time
	for k, p := range v.Points {
		if p.DistToGo == nil || k >= len(v.TimeToGoMin) {
			continue
		}
		if len(out) > 0 && p.Time.Sub(last) < every {
			continue
		}
		out = append(out, k)
		last = p.Time
	}
	return out
}

func at(xs []*float64, k int) *float64 {
	if k < len(xs) {
		return xs[k]
	}
	return nil
}

// WaitReport is the leave-one-out backtest of the learned port wait: each sample against the
// learned wait of the other samples (port and vessel, else port, MinWaits or more). Today's ETA has
// no wait, so the baseline error is the whole wait.
type WaitReport struct {
	Overall Stat    `json:"overall"`
	Ports   []Group `json:"ports"`
}

// EvaluateWaits scores the waits of the selected vessel (all when asset is "").
func EvaluateWaits(samples []etalearn.WaitSample, asset string) WaitReport {
	var rep WaitReport
	ports := map[string]*Stat{}
	for i, s := range samples {
		if (asset != "" && s.AssetID != asset) || s.PortKey == "" || s.Minutes < 0 || s.Minutes > etalearn.MaxWait.Minutes() {
			continue
		}
		others := make([]etalearn.WaitSample, 0, len(samples)-1)
		others = append(others, samples[:i]...)
		others = append(others, samples[i+1:]...)
		waits := etalearn.AggregateWaits(others)
		learnedMin, learned := 0.0, false
		for _, a := range []string{s.AssetID, etalearn.AnyKey} {
			j := slices.IndexFunc(waits, func(w etalearn.WaitRow) bool { return w.PortKey == s.PortKey && w.AssetID == a })
			if j >= 0 && waits[j].Samples >= etalearn.MinWaits {
				learnedMin, learned = waits[j].MedianMin, true
				break
			}
		}
		errB, errL := -s.Minutes, learnedMin-s.Minutes
		rep.Overall.add(errB, errL, learned)
		ps := ports[s.PortKey]
		if ps == nil {
			ps = &Stat{}
			ports[s.PortKey] = ps
		}
		ps.add(errB, errL, learned)
	}
	rep.Overall.finish()
	for name, s := range ports {
		s.finish()
		rep.Ports = append(rep.Ports, Group{name, *s})
	}
	sortGroups(rep.Ports)
	return rep
}

// sortGroups puts the most scored first, then by name.
func sortGroups(gs []Group) {
	slices.SortFunc(gs, func(a, b Group) int {
		if a.N != b.N {
			return b.N - a.N
		}
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
}

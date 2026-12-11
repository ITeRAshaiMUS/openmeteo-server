package main

import (
	"math"
	"testing"
	"time"

	"openmeteo-server/internal/etalearn"
)

var t0 = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

func f(v float64) *float64 { return &v }

// voyage is a synthetic trip of lengthNm at kn, a point every 10 minutes, whose AIS SOG reads sog.
func voyage(id int64, asset, route string, lengthNm, kn, sog float64) etalearn.VoyageTraining {
	dur := time.Duration(lengthNm / kn * float64(time.Hour))
	v := etalearn.VoyageTraining{VoyageID: id, AssetID: asset, Route: route, ToPortKey: "B",
		Depart: t0, Arrive: t0.Add(dur)}
	for t := time.Duration(0); t <= dur; t += 10 * time.Minute {
		v.Points = append(v.Points, etalearn.TrainPoint{Time: t0.Add(t), DistToGo: f(lengthNm - kn*t.Hours())})
		v.SOG = append(v.SOG, f(sog))
		v.SOG60 = append(v.SOG60, f(sog))
		v.TimeToGoMin = append(v.TimeToGoMin, (dur - t).Minutes())
	}
	return v
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

func TestEvaluateLearnedBeatsWrongSOG(t *testing.T) {
	// 10 kn made good, but the SOG reads 15 kn (current): the baseline is a third early.
	var vs []etalearn.VoyageTraining
	for i := range 4 {
		vs = append(vs, voyage(int64(i+1), "a1", "A>B", 100, 10, 15))
	}
	rep := Evaluate(vs, Options{Every: time.Hour})

	if rep.Voyages != 4 {
		t.Fatalf("voyages = %d, want 4", rep.Voyages)
	}
	o := rep.Overall
	if o.N != 4*11 { // 0, 1, ..., 10 h
		t.Fatalf("n = %d, want 44", o.N)
	}
	if !near(o.CoveragePct, 100) || o.Fallbacks != 0 {
		t.Fatalf("coverage = %.1f%%, fallbacks %d; want 100%%, 0", o.CoveragePct, o.Fallbacks)
	}
	if o.MAELearned > 0.5 {
		t.Fatalf("learned MAE = %.2f, want ~0", o.MAELearned)
	}
	// Mean time to go 300 min; baseline error is a third of it, early.
	if !near(o.MAEBaseline, 100) || !near(o.BiasBaseline, -100) {
		t.Fatalf("baseline MAE %.2f bias %.2f, want 100, -100", o.MAEBaseline, o.BiasBaseline)
	}
	if o.ImprovementPct < 99 {
		t.Fatalf("improvement = %.1f%%", o.ImprovementPct)
	}
	if rep.Levels[etalearn.LevelRouteVessel] != 44 {
		t.Fatalf("levels = %v", rep.Levels)
	}
	// 0-6 h: 0..5 h to go (6 points per voyage); 6-24 h: 6..10 h (5).
	if rep.Horizons[0].N != 24 || rep.Horizons[1].N != 20 || rep.Horizons[2].N != 0 {
		t.Fatalf("horizons = %+v", rep.Horizons)
	}
	if len(rep.Routes) != 1 || rep.Routes[0].Name != "A>B" || rep.Routes[0].N != 44 {
		t.Fatalf("routes = %+v", rep.Routes)
	}
}

func TestEvaluateLeavesTheVoyageOut(t *testing.T) {
	// Three voyages: each sees only two others, under MinVoyages, so all fall back to the baseline.
	var vs []etalearn.VoyageTraining
	for i := range 3 {
		vs = append(vs, voyage(int64(i+1), "a1", "A>B", 100, 10, 15))
	}
	o := Evaluate(vs, Options{Every: time.Hour}).Overall
	if o.CoveragePct != 0 || o.Fallbacks != o.N || o.MAELearned != o.MAEBaseline || o.ImprovementPct != 0 {
		t.Fatalf("got %+v, want every point on the baseline", o)
	}
}

func TestEvaluateFilters(t *testing.T) {
	vs := []etalearn.VoyageTraining{
		voyage(1, "a1", "A>B", 100, 10, 10), voyage(2, "a1", "A>B", 100, 10, 10),
		voyage(3, "a2", "A>B", 100, 10, 10), voyage(4, "a2", "C>D", 100, 10, 10),
		voyage(5, "a2", "", 100, 10, 10),
	}
	if r := Evaluate(vs, Options{Asset: "a2", Every: time.Hour}); r.Voyages != 3 || len(r.Routes) != 3 {
		t.Fatalf("asset filter: %d voyages, routes %+v", r.Voyages, r.Routes)
	}
	r := Evaluate(vs, Options{Route: "A>B", Every: time.Hour})
	if r.Voyages != 3 {
		t.Fatalf("route filter: %d voyages", r.Voyages)
	}
	// Voyages without a route are grouped as (none).
	r = Evaluate(vs, Options{Asset: "a2", Every: time.Hour})
	found := false
	for _, g := range r.Routes {
		found = found || g.Name == noRoute
	}
	if !found {
		t.Fatalf("routes = %+v, want %q", r.Routes, noRoute)
	}
}

func TestScoredPoints(t *testing.T) {
	v := voyage(1, "a1", "A>B", 50, 10, 10) // 5 h, 31 points
	v.Points[6].DistToGo = nil              // 1 h: skipped, next is 1 h 10
	got := scoredPoints(v, time.Hour)
	want := []int{0, 7, 13, 19, 25}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestBaselineFallsBackToDefaultSpeed(t *testing.T) {
	v := voyage(1, "a1", "A>B", 100, 10, 0) // SOG under MinMovingKn: 10 kn default, exact here
	v.SOG60 = nil
	o := Evaluate([]etalearn.VoyageTraining{v}, Options{Every: time.Hour}).Overall
	if o.N != 11 || o.MAEBaseline > 0.5 {
		t.Fatalf("got %+v", o)
	}
}

func TestEvaluateWaits(t *testing.T) {
	s := []etalearn.WaitSample{
		{PortKey: "P", AssetID: "a1", Minutes: 60}, {PortKey: "P", AssetID: "a1", Minutes: 60},
		{PortKey: "P", AssetID: "a2", Minutes: 60}, {PortKey: "P", AssetID: "a2", Minutes: 120},
		{PortKey: "Q", AssetID: "a1", Minutes: 30}, // alone: not learned
		{PortKey: "Q", AssetID: "a1", Minutes: -5}, // dropped
		{PortKey: "", AssetID: "a1", Minutes: 30},  // dropped
	}
	r := EvaluateWaits(s, "")
	if r.Overall.N != 5 || r.Overall.Fallbacks != 1 {
		t.Fatalf("overall %+v", r.Overall)
	}
	if len(r.Ports) != 2 || r.Ports[0].Name != "P" || r.Ports[0].N != 4 || !near(r.Ports[0].CoveragePct, 100) {
		t.Fatalf("ports %+v", r.Ports)
	}
	// P, each against the median of the other three: 60,60,60 → 60,60,60,60 learned; errors 0,0,0,-60.
	if !near(r.Ports[0].MAELearned, 15) || !near(r.Ports[0].MAEBaseline, 75) {
		t.Fatalf("P: %+v", r.Ports[0].Stat)
	}
	if got := EvaluateWaits(s, "a2").Overall.N; got != 2 {
		t.Fatalf("asset filter: n = %d", got)
	}
}

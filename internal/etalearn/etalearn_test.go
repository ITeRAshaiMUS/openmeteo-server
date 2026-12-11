package etalearn

import (
	"math"
	"testing"
	"time"
)

func f(v float64) *float64 { return &v }

var t0 = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

func TestBins(t *testing.T) {
	for _, c := range []struct {
		v    *float64
		want int
	}{
		{nil, AnyBin}, {f(math.NaN()), AnyBin}, {f(math.Inf(1)), AnyBin},
		{f(0), 0}, {f(0.49), 0}, {f(0.5), 1}, {f(1.25), 2}, {f(2.49), 2}, {f(2.5), 3}, {f(9), 3},
	} {
		if got := WaveBin(c.v); got != c.want {
			t.Errorf("WaveBin(%v) = %d, want %d", c.v, got, c.want)
		}
	}
	for _, c := range []struct {
		v    *float64
		want int
	}{
		{nil, AnyBin}, {f(math.NaN()), AnyBin}, {f(-20), 0}, {f(-10), 1}, {f(0), 1}, {f(9.9), 1}, {f(10), 2},
	} {
		if got := HeadBin(c.v); got != c.want {
			t.Errorf("HeadBin(%v) = %d, want %d", c.v, got, c.want)
		}
	}
}

func TestRouteKey(t *testing.T) {
	if got := RouteKey("a", "b"); got != "a>b" {
		t.Errorf("RouteKey = %q", got)
	}
	if RouteKey("", "b") != "" || RouteKey("a", "") != "" {
		t.Error("RouteKey with an unknown port must be empty")
	}
}

func pt(min int, dist *float64) TrainPoint {
	return TrainPoint{Time: t0.Add(time.Duration(min) * time.Minute), DistToGo: dist, WaveM: f(1), WindHeadKn: f(0)}
}

func TestWindows(t *testing.T) {
	pts := []TrainPoint{
		pt(0, nil),     // before the route: skipped
		pt(10, f(100)), // window start
		pt(20, f(98)),  // too soon
		pt(40, f(95)),  // 5 nm in 30 min: 10 kn
		pt(50, nil),    // off the route: skipped
		pt(70, f(97)),  // growing: dropped
		pt(100, f(80)), // 17 nm in 30 min: 34 kn, dropped
		pt(130, f(80)), // stopped at sea: 0 kn, kept
	}
	ws := Windows(7, "a", "x>y", pts)
	if len(ws) != 2 {
		t.Fatalf("windows = %+v, want 2", ws)
	}
	if ws[0].Kn != 10 || ws[0].VoyageID != 7 || ws[0].Route != "x>y" || ws[0].WaveBin != 1 || ws[0].HeadBin != 1 {
		t.Errorf("first = %+v", ws[0])
	}
	if ws[1].Kn != 0 {
		t.Errorf("second = %+v, want 0 kn", ws[1])
	}
	if Windows(1, "a", "", []TrainPoint{pt(0, nil), pt(60, nil)}) != nil {
		t.Error("no distances must give no windows")
	}
}

func find(rows []SpeedRow, route, asset string, wave, head int) *SpeedRow {
	for i, r := range rows {
		if r.Route == route && r.AssetID == asset && r.WaveBin == wave && r.HeadBin == head {
			return &rows[i]
		}
	}
	return nil
}

func TestAggregate(t *testing.T) {
	ws := []Window{
		{1, "a", "x>y", 10, 1, 1},
		{1, "a", "x>y", 12, 1, 1},
		{2, "a", "x>y", 8, AnyBin, 1}, // no wave: only the any-bin rows
		{3, "b", "", 6, 0, 0},         // no route: only the vessel rows
	}
	rows := Aggregate(ws)
	r := find(rows, "x>y", "a", AnyBin, AnyBin)
	if r == nil || r.Samples != 3 || r.Voyages != 2 || r.MedianKn != 10 || r.P25Kn != 9 || r.P75Kn != 11 {
		t.Errorf("route-vessel = %+v", r)
	}
	if r := find(rows, "x>y", "a", 1, 1); r == nil || r.Samples != 2 || r.Voyages != 1 || r.MedianKn != 11 {
		t.Errorf("route-vessel-sea = %+v", r)
	}
	if r := find(rows, "x>y", AnyKey, AnyBin, AnyBin); r == nil || r.Samples != 3 {
		t.Errorf("route = %+v", r)
	}
	if r := find(rows, AnyKey, "b", 0, 0); r == nil || r.Samples != 1 {
		t.Errorf("vessel-sea b = %+v", r)
	}
	if r := find(rows, AnyKey, "a", AnyBin, AnyBin); r == nil || r.Voyages != 2 {
		t.Errorf("vessel a = %+v", r)
	}
	for _, r := range rows {
		if r.Route == AnyKey && r.AssetID == AnyKey {
			t.Errorf("no row may be for every route and every vessel: %+v", r)
		}
		if r.Route == "" {
			t.Errorf("empty route: %+v", r)
		}
	}
	if find(rows, "x>y", "a", AnyBin, 1) != nil {
		t.Error("a window without a wave bin must not make a half-binned row")
	}
}

func TestQuantile(t *testing.T) {
	if Quantile(nil, 0.5) != 0 {
		t.Error("empty")
	}
	if Quantile([]float64{4}, 0.25) != 4 {
		t.Error("single")
	}
	s := []float64{1, 2, 3, 4}
	for q, want := range map[float64]float64{0: 1, 0.5: 2.5, 0.25: 1.75, 1: 4} {
		if got := Quantile(s, q); math.Abs(got-want) > 1e-9 {
			t.Errorf("Quantile(%v) = %v, want %v", q, got, want)
		}
	}
}

func TestAggregateWaits(t *testing.T) {
	rows := AggregateWaits([]WaitSample{
		{"p", "a", 60}, {"p", "a", 120}, {"p", "b", 30},
		{"p", "a", -5},                    // negative: dropped
		{"p", "a", MaxWait.Minutes() + 1}, // lay-up: dropped
		{"", "a", 10},                     // unknown port: dropped
	})
	if len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	want := []WaitRow{{"p", AnyKey, 60, 90, 3}, {"p", "a", 90, 105, 2}, {"p", "b", 30, 30, 1}}
	for i, w := range want {
		if rows[i] != w {
			t.Errorf("row %d = %+v, want %+v", i, rows[i], w)
		}
	}
}

func speed(route, asset string, wave, head int, kn float64, voyages int) SpeedRow {
	return SpeedRow{route, asset, wave, head, kn, kn - 1, kn + 1, voyages * 10, voyages}
}

func TestPredictLevels(t *testing.T) {
	all := []SpeedRow{
		speed("x>y", "a", 1, 1, 11, 3),
		speed("x>y", AnyKey, 1, 1, 12, 3),
		speed("x>y", "a", AnyBin, AnyBin, 13, 3),
		speed("x>y", AnyKey, AnyBin, AnyBin, 14, 3),
		speed(AnyKey, "a", 1, 1, 15, 3),
		speed(AnyKey, "a", AnyBin, AnyBin, 16, 3),
	}
	in := Input{AssetID: "a", Route: "x>y", DistToGoNm: 110, At: t0, WaveM: f(1), WindHeadKn: f(0)}
	levels := []string{LevelRouteVesselSea, LevelRouteSea, LevelRouteVessel, LevelRoute, LevelVesselSea, LevelVessel}
	for i, want := range levels {
		r := Predict(in, Tables{Speeds: all[i:]})
		if r == nil || r.Level != want || r.SpeedKn != all[i].MedianKn {
			t.Fatalf("with rows from %d: %+v, want %s", i, r, want)
		}
	}
	r := Predict(in, Tables{Speeds: all})
	if !r.ETA.Equal(t0.Add(10*time.Hour)) || !r.EarlyETA.Equal(after(t0, 110, 12)) ||
		!r.LateETA.Equal(t0.Add(11*time.Hour)) {
		t.Errorf("etas = %v %v %v", r.ETA, r.EarlyETA, r.LateETA)
	}

	// Without a sea state the binned levels are skipped; without a route, the route ones.
	r = Predict(Input{AssetID: "a", Route: "x>y", DistToGoNm: 10, At: t0}, Tables{Speeds: all})
	if r == nil || r.Level != LevelRouteVessel || r.WaveBin != AnyBin {
		t.Errorf("no sea state: %+v", r)
	}
	r = Predict(Input{AssetID: "a", DistToGoNm: 10, At: t0, WaveM: f(1), WindHeadKn: f(0)}, Tables{Speeds: all})
	if r == nil || r.Level != LevelVesselSea {
		t.Errorf("no route: %+v", r)
	}

	// Too few voyages or no speed: next level; none at all: nil.
	few := []SpeedRow{speed("x>y", "a", 1, 1, 11, MinVoyages-1), speed("x>y", AnyKey, 1, 1, 0, 5),
		speed("x>y", "a", AnyBin, AnyBin, 13, MinVoyages)}
	if r := Predict(in, Tables{Speeds: few}); r == nil || r.Level != LevelRouteVessel {
		t.Errorf("MinVoyages: %+v", r)
	}
	if r := Predict(in, Tables{Speeds: few[:2]}); r != nil {
		t.Errorf("want nil, got %+v", r)
	}
	if r := Predict(in, Tables{}); r != nil {
		t.Errorf("empty tables: %+v", r)
	}
}

func TestPredictWait(t *testing.T) {
	sp := []SpeedRow{speed("x>y", AnyKey, AnyBin, AnyBin, 10, 5)}
	in := Input{AssetID: "a", Route: "x>y", ToPortKey: "y", DistToGoNm: 10, At: t0}
	waits := []WaitRow{{"y", "a", 30, 40, MinWaits}, {"y", AnyKey, 60, 80, 10}}
	r := Predict(in, Tables{sp, waits})
	if r.WaitMin == nil || *r.WaitMin != 30 || r.WaitLevel != "port-vessel" || !r.BerthETA.Equal(t0.Add(90*time.Minute)) {
		t.Errorf("port-vessel: %+v", r)
	}
	waits[0].Samples = MinWaits - 1
	if r := Predict(in, Tables{sp, waits}); r.WaitMin == nil || *r.WaitMin != 60 || r.WaitLevel != "port" {
		t.Errorf("port: %+v", r)
	}
	waits[1].Samples = 1
	if r := Predict(in, Tables{sp, waits}); r.WaitMin != nil || r.BerthETA != nil {
		t.Errorf("too few: %+v", r)
	}
	in.ToPortKey = ""
	if r := Predict(in, Tables{sp, []WaitRow{{"", AnyKey, 60, 80, 10}}}); r.WaitMin != nil {
		t.Errorf("no port: %+v", r)
	}
}

func TestBaselineSpeed(t *testing.T) {
	for _, c := range []struct {
		sog, avg *float64
		kn       float64
		src      string
	}{
		{f(8), f(9), 8, "current"},
		{f(0.2), f(9), 9, "average"},
		{nil, f(0.5), 0.5, "average"},
		{nil, f(0.1), 10, "default"},
		{nil, nil, 10, "default"},
	} {
		if kn, src := BaselineSpeed(c.sog, c.avg, 0.5, 10); kn != c.kn || src != c.src {
			t.Errorf("BaselineSpeed(%v, %v) = %v %s, want %v %s", c.sog, c.avg, kn, src, c.kn, c.src)
		}
	}
}

func TestParseReportedETA(t *testing.T) {
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	for s, want := range map[string]time.Time{
		"01-02 03:04": time.Date(2027, 1, 2, 3, 4, 0, 0, time.UTC),
		"12-25 12:00": time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
		"08-01 00:00": time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
	} {
		if got, ok := ParseReportedETA(s, now); !ok || !got.Equal(want) {
			t.Errorf("%s: %v %v, want %v", s, got, ok, want)
		}
	}
	for _, s := range []string{"00-00 24:60", "01-02 24:00", "", "13-01 00:00"} {
		if _, ok := ParseReportedETA(s, now); ok {
			t.Errorf("%q must not parse", s)
		}
	}
	if got, ok := ParseReportedETA("02-29 00:00", time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)); !ok || got.Year() != 2028 {
		t.Errorf("29 Feb: %v %v", got, ok)
	}
}

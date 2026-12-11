package voyage

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

func fp(v float64) *float64 { return &v }

func wantP(t *testing.T, what string, got *float64, want float64) {
	t.Helper()
	if got == nil || math.Abs(*got-want) > 0.01 {
		t.Errorf("%s = %v, want %v", what, show(got), want)
	}
}

func wantNil(t *testing.T, what string, got *float64) {
	t.Helper()
	if got != nil {
		t.Errorf("%s = %v, want unknown", what, *got)
	}
}

func show(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func TestAhead(t *testing.T) {
	wantP(t, "head wind", ahead(fp(10), fp(90), fp(90)), 10)
	wantP(t, "tail wind", ahead(fp(10), fp(270), fp(90)), -10)
	wantP(t, "side wind", ahead(fp(10), fp(0), fp(90)), 0)
	wantP(t, "across north", ahead(fp(10), fp(350), fp(50)), 5)
	wantNil(t, "no course", ahead(fp(10), fp(0), nil))
	wantNil(t, "no direction", ahead(fp(10), nil, fp(0)))
}

func TestPointFeatures(t *testing.T) {
	pts := sailAll(0, 0, 20, 0) // east at 10 kn, two hours
	for i := range pts {
		pts[i].SOG = fp(float64(i))
	}
	f := pointFeatures(pts, 100, weather{windKn: fp(12), windDir: fp(90), waveM: fp(1.5), waveDir: fp(270)})
	wantP(t, "sog", f.SOG, 100)
	wantP(t, "sog_15", f.SOG15, 93)   // 86..100
	wantP(t, "sog_60", f.SOG60, 70.5) // 41..100
	wantP(t, "course", f.Course, 90)
	wantP(t, "wind", f.WindHeadKn, 12)
	wantP(t, "wave", f.WaveHeadM, -1.5)
	wantNil(t, "gust", f.GustKn)
	wantNil(t, "rpm", f.RPM)
	if f.HourLocal != 9 { // 01:40 UTC at 120 E
		t.Errorf("hour_local = %d", f.HourLocal)
	}
	wantNil(t, "course at the first point", pointFeatures(pts, 0, weather{}).Course)

	// The mean skips unknown speeds, and the span is time, not points.
	gap := []Point{{Time: routeT0, SOG: fp(2)}, {Time: routeT0.Add(50 * time.Minute)}, {Time: routeT0.Add(55 * time.Minute), SOG: fp(6)}}
	wantP(t, "sog_15 with gap", meanSOG(gap, 2, 15*time.Minute), 6)
	wantP(t, "sog_60 with gap", meanSOG(gap, 2, time.Hour), 4)
	wantNil(t, "no sog", meanSOG(gap[1:2], 0, time.Hour))
}

func TestFeaturesJSON(t *testing.T) {
	pts := []Point{{Time: routeT0, Lat: 0, Lon: 130, SOG: fp(math.NaN()), RPM: fp(math.Inf(1))}}
	data, err := json.Marshal(pointFeatures(pts, 0, weather{windKn: fp(math.NaN())}))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"sog":null,"sog_15":null,"sog_60":null,"rpm":null,"course":null,"wind_kn":null,"wind_head_kn":null,` +
		`"gust_kn":null,"wave_m":null,"wave_head_m":null,"hour_local":9,"asset_id":"","route":null}`
	if string(data) != want {
		t.Errorf("%s", data)
	}
}

func TestBlend(t *testing.T) {
	cs := corners(-1.125, 120.25) // a quarter up, half way east
	if cs[0].lat != -1.5 || cs[0].lon != 120 || cs[3].lat != -1 || cs[3].lon != 120.5 {
		t.Fatalf("%+v", cs)
	}
	grid := map[cell]weather{
		{-1.5, 120, 1}:   {windKn: fp(10), windDir: fp(350), waveM: fp(2)},
		{-1.5, 120.5, 1}: {windKn: fp(10), windDir: fp(10)},
		{-1, 120, 1}:     {windKn: fp(20), windDir: fp(350)},
		{-1, 120.5, 1}:   {windKn: fp(20), windDir: fp(10)},
	}
	w := blend(cs, 1, grid)
	wantP(t, "wind", w.windKn, 17.5)
	if d := *w.windDir; math.Min(d, 360-d) > 0.01 {
		t.Errorf("direction %v, want 0", d)
	}
	wantP(t, "wave from the one corner that has it", w.waveM, 2)
	wantNil(t, "gust", w.gustKn)
	wantNil(t, "other hour", blend(cs, 2, grid).windKn)
	wantP(t, "km/h to kn", toKn(fp(18.52)), 10)
	wantNil(t, "toKn(nil)", toKn(nil))
}

package zone

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/field"
	"openmeteo-server/internal/geo"
)

// testdata/ts_gold.json was produced by running zoneGridPoints from the original zoneConditions.ts
// under node (scratchpad script notifgold/gold.mts).
func TestGridPointsGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/ts_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var gold []struct {
		Fence struct {
			Kind     string       `json:"kind"`
			Points   []geo.LatLon `json:"points"`
			RadiusKm *float64     `json:"radius_km"`
		} `json:"fence"`
		Points []geo.LatLon `json:"points"`
	}
	if err := json.Unmarshal(raw, &gold); err != nil {
		t.Fatal(err)
	}
	for i, g := range gold {
		got := GridPoints(geo.Shape{Kind: g.Fence.Kind, Points: g.Fence.Points, RadiusKm: g.Fence.RadiusKm})
		if len(got) != len(g.Points) {
			t.Errorf("fence %d: %d points, want %d", i, len(got), len(g.Points))
			continue
		}
		for k := range got {
			if got[k] != g.Points[k] {
				t.Errorf("fence %d point %d: %v, want %v", i, k, got[k], g.Points[k])
				break
			}
		}
	}
}

func fp(v float64) *float64 { return &v }

func TestHitFromSeries(t *testing.T) {
	start := float64(1_700_000_000 - 1_700_000_000%3600)
	series := []field.PointSeries{
		{Lat: 1, Lon: 2, Start: start, Values: []*float64{fp(10), fp(30), nil, fp(45), fp(20)}},
		{Lat: 3, Lon: 4, Start: start - 3600, Values: []*float64{fp(99), fp(5), fp(41), fp(50), fp(50)}},
	}
	h := HitFromSeries(series, ">=", 40, start, start+4*3600)
	if h == nil {
		t.Fatal("no hit")
	}
	if h.First.Unix() != int64(start+3600) || h.Peak != 50 || h.PeakTime.Unix() != int64(start+2*3600) || h.PeakAt != (geo.LatLon{3, 4}) {
		t.Fatalf("hit %+v", h)
	}
	h = HitFromSeries(series, "<=", 10, start, start+4*3600)
	if h == nil || h.First.Unix() != int64(start) || h.Peak != 5 || h.PeakAt != (geo.LatLon{3, 4}) {
		t.Fatalf("low hit %+v", h)
	}
	if HitFromSeries(series, ">=", 100, start, start+4*3600) != nil {
		t.Fatal("unexpected hit")
	}
	// The hour before `from` (99) does not count.
	if h := HitFromSeries(series, ">=", 60, start, start+10*3600); h != nil {
		t.Fatalf("hit outside window %+v", h)
	}
}

func TestRuleHitNoDataAndThunderstorm(t *testing.T) {
	defer func(n func() time.Time) { now = n }(now)
	fixed := time.Unix(1_700_000_000, 0)
	now = func() time.Time { return fixed }
	hour := math.Floor(1_700_000_000/3600) * 3600
	var asked field.SeriesType
	loadSeries = func(_ context.Context, _ *pgxpool.Pool, t field.SeriesType, pts []field.Point) ([]field.PointSeries, error) {
		asked = t
		if t == field.Waves {
			return []field.PointSeries{}, nil
		}
		return []field.PointSeries{{Lat: pts[0].Lat, Lon: pts[0].Lon, Start: hour, Values: []*float64{fp(3), fp(96), fp(80)}}}, nil
	}
	defer func() { loadSeries = field.LoadFieldSeries }()
	r := 5.0
	f := geo.Shape{Kind: "circle", Points: []geo.LatLon{{-6.1, 106.8}}, RadiusKm: &r}
	if _, noData, err := RuleHit(context.Background(), nil, f, "wave_height", ">=", 1, 24); err != nil || !noData {
		t.Fatalf("waves: noData=%v err=%v", noData, err)
	}
	h, noData, err := RuleHit(context.Background(), nil, f, "thunderstorm", "<=", 0, 24)
	if err != nil || noData || h == nil || h.Peak != 96 || asked != field.WeatherCode {
		t.Fatalf("storm: %+v %v %v %s", h, noData, err, asked)
	}
	if h, _, _ := RuleHit(context.Background(), nil, f, "bogus", ">=", 0, 24); h != nil {
		t.Fatal("unknown metric hit")
	}
}

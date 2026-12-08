package geo

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

// testdata/ts_gold.json was produced by running the original TS functions under node.
type gold struct {
	Dest       [2]float64   `json:"dest"`
	CircleRing [][2]float64 `json:"circleRing"`
	CircleArea float64      `json:"circleArea"`
	PolyRing   [][2]float64 `json:"polyRing"`
	PolyArea   float64      `json:"polyArea"`
	Outline    [][2]float64 `json:"outline"`
	CapCircle  [][2]float64 `json:"capCircle"`
	Bearing    float64      `json:"bearing"`
	Km         float64      `json:"km"`
}

func loadGold(t *testing.T) gold {
	t.Helper()
	b, err := os.ReadFile("testdata/ts_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g gold
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func near(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol*math.Max(1, math.Abs(want)) {
		t.Errorf("%s: got %.15g want %.15g", name, got, want)
	}
}

func ringsEqual(t *testing.T, name string, got, want [][2]float64, tol float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d points, want %d", name, len(got), len(want))
	}
	for i := range want {
		near(t, name, got[i][0], want[i][0], tol)
		near(t, name, got[i][1], want[i][1], tol)
	}
}

func f64(v float64) *float64 { return &v }

func TestAgainstTS(t *testing.T) {
	g := loadGold(t)
	d := Destination(LatLon{-6.1, 106.8}, 37, 250)
	near(t, "dest lat", d[0], g.Dest[0], 1e-12)
	near(t, "dest lon", d[1], g.Dest[1], 1e-12)

	circle := Shape{Kind: "circle", Points: []LatLon{{10, 179.5}}, RadiusKm: f64(120)}
	ringsEqual(t, "circle ring", FenceRing(circle), g.CircleRing, 1e-12)
	near(t, "circle area", RingAreaKm2(FenceRing(circle)), g.CircleArea, 1e-9)

	poly := Shape{Kind: "polygon", Points: []LatLon{{-10, 170}, {-10, -170}, {10, -170}, {10, 170}}}
	ringsEqual(t, "poly ring", FenceRing(poly), g.PolyRing, 0)
	near(t, "poly area", RingAreaKm2(FenceRing(poly)), g.PolyArea, 1e-9)

	ringsEqual(t, "outline", Outline([]LatLon{{-6.1, 106.8}, {-6.12, 106.83}, {-6.09, 106.85}}, 0.6), g.Outline, 1e-12)
	ringsEqual(t, "cap circle", CircleRing(-6.2, 106.8, 25, 48), g.CapCircle, 1e-12)
	near(t, "bearing", InitialBearing(-6.1, 106.8, 1.3, 103.8), g.Bearing, 1e-12)
	near(t, "km", KmLatLon(LatLon{-6.1, 106.8}, LatLon{1.3, 103.8}), g.Km, 1e-12)
}

func TestCircleRingShape(t *testing.T) {
	r := FenceRing(Shape{Kind: "circle", Points: []LatLon{{0, 0}}, RadiusKm: f64(10)})
	if len(r) != 72 {
		t.Fatalf("len %d", len(r))
	}
	// Antimeridian: longitudes stay continuous around the centre.
	r = FenceRing(Shape{Kind: "circle", Points: []LatLon{{0, 180}}, RadiusKm: f64(100)})
	for _, p := range r {
		if math.Abs(p[0]-180) > 2 {
			t.Fatalf("lon %v not near 180", p[0])
		}
	}
	// Poles clamp to 89.9.
	r = FenceRing(Shape{Kind: "circle", Points: []LatLon{{89.5, 0}}, RadiusKm: f64(200)})
	for _, p := range r {
		if p[1] > 89.9 {
			t.Fatalf("lat %v", p[1])
		}
	}
	if len(FenceRing(Shape{Kind: "circle"})) != 0 {
		t.Fatal("empty circle")
	}
}

func TestPolygonUnwrap(t *testing.T) {
	r := FenceRing(Shape{Kind: "polygon", Points: []LatLon{{0, 179}, {0, -179}, {1, -179}}})
	if r[1][0] != 181 || r[2][0] != 181 {
		t.Fatalf("unwrap %v", r)
	}
}

func TestFenceContainsPoint(t *testing.T) {
	poly := Shape{Kind: "polygon", Points: []LatLon{{-10, 170}, {-10, -170}, {10, -170}, {10, 170}}}
	cases := []struct {
		lat, lon float64
		want     bool
	}{
		{0, 175, true}, {0, -175, true}, {0, 180, true}, {0, -180, true},
		{0, 160, false}, {0, -160, false}, {20, 175, false},
	}
	for _, c := range cases {
		if got := FenceContainsPoint(poly, c.lat, c.lon); got != c.want {
			t.Errorf("(%v,%v) = %v", c.lat, c.lon, got)
		}
	}
	circle := Shape{Kind: "circle", Points: []LatLon{{0, 179.9}}, RadiusKm: f64(50)}
	if !FenceContainsPoint(circle, 0, -179.9) || FenceContainsPoint(circle, 0, -179) {
		t.Error("circle across antimeridian")
	}
}

func TestOverlaps(t *testing.T) {
	fence := FenceRing(Shape{Kind: "polygon", Points: []LatLon{{-10, 170}, {-10, 190}, {10, 190}, {10, 170}}})
	fb := BBox(fence)
	alert := []XY{{-179, -1}, {-178, -1}, {-178, 1}, {-179, 1}}
	if !OverlapsWrapped(fence, fb, alert) {
		t.Error("alert across antimeridian should overlap")
	}
	far := []XY{{0, 0}, {1, 0}, {1, 1}}
	if OverlapsWrapped(fence, fb, far) {
		t.Error("far alert overlaps")
	}
	// Crossing edges with no vertex inside either ring.
	a := []XY{{0, 1}, {3, 1}, {3, 2}, {0, 2}}
	b := []XY{{1, 0}, {2, 0}, {2, 3}, {1, 3}}
	if !RingsOverlap(a, BBox(a), b, BBox(b)) {
		t.Error("cross shape")
	}
	// Touching edge counts.
	c := []XY{{3, 1}, {4, 1}, {4, 2}, {3, 2}}
	if !RingsOverlap(a, BBox(a), c, BBox(c)) {
		t.Error("touching")
	}
	if !FenceOverlapsAnyRing(Shape{Kind: "polygon", Points: []LatLon{{1, 0}, {1, 3}, {2, 3}, {2, 0}}}, [][]XY{far, b}) {
		t.Error("FenceOverlapsAnyRing")
	}
	if !RingsCoverPoint([][]XY{far, b}, 1.5, 1.5) || RingsCoverPoint([][]XY{b}, 5, 5) {
		t.Error("RingsCoverPoint")
	}
}

func TestSegments(t *testing.T) {
	if !SegmentsCross(XY{0, 0}, XY{2, 2}, XY{0, 2}, XY{2, 0}) {
		t.Error("X")
	}
	if SegmentsCross(XY{0, 0}, XY{1, 1}, XY{2, 2}, XY{3, 3}) {
		t.Error("collinear disjoint")
	}
	if !SegmentsCross(XY{0, 0}, XY{2, 2}, XY{1, 1}, XY{3, 3}) {
		t.Error("collinear overlap")
	}
}

func TestSeverityRank(t *testing.T) {
	s := "Severe"
	if SeverityRank(nil) != 4 || SeverityRank(&s) != 1 || SeverityRankString("Extreme") != 0 || SeverityRankString("Unknown") != 4 {
		t.Error("rank")
	}
}

func TestDistances(t *testing.T) {
	near(t, "1 deg lat", HaversineKm(0, 0, 1, 0), (math.Pi / 180 * EarthRadiusKm), 1e-12)
	near(t, "tides", HaversineKmTides(0, 0, 1, 0), (math.Pi / 180 * 6371), 1e-12)
	near(t, "nm", NmXY(XY{0, 0}, XY{0, 1}), (math.Pi/180*EarthRadiusKm)/1.852, 1e-12)
	near(t, "line", LineNmXY([]XY{{0, 0}, {0, 1}, {0, 2}}), 2*(math.Pi/180*EarthRadiusKm)/1.852, 1e-9)
	near(t, "bearing east", InitialBearing(0, 0, 0, 1), 90, 1e-12)
	near(t, "bearing west", InitialBearing(0, 0, 0, -1), 270, 1e-12)
	p, nm := ProjectOnSegment(XY{1, 1}, XY{0, 0}, XY{2, 0})
	near(t, "proj x", p[0], 1, 1e-12)
	near(t, "proj y", p[1], 0, 1e-12)
	near(t, "proj nm", nm, (math.Pi/180*EarthRadiusKm)/1.852, 1e-9)
	p, _ = ProjectOnSegment(XY{1, 1}, XY{0, 0}, XY{0, 0})
	if p != (XY{0, 0}) {
		t.Error("degenerate segment")
	}
}

func TestHull(t *testing.T) {
	h := ConvexHull([][2]float64{{0, 0}, {1, 1}, {2, 2}, {2, 0}, {0, 2}, {1, 0.5}})
	want := [][2]float64{{0, 0}, {2, 0}, {2, 2}, {0, 2}}
	ringsEqual(t, "hull", h, want, 0)
	if len(ConvexHull(nil)) != 0 || len(ConvexHull([][2]float64{{1, 1}})) != 0 {
		t.Error("tiny hulls")
	}
	if len(Outline(nil, 1)) != 0 {
		t.Error("empty outline")
	}
}

func TestBoundsCentre(t *testing.T) {
	b := FenceBounds(Shape{Kind: "polygon", Points: []LatLon{{0, 179}, {2, -179}, {1, -178}}})
	if b.West != 179 || b.East != 182 || b.South != 0 || b.North != 2 {
		t.Errorf("bounds %+v", b)
	}
	c := FenceCentre(Shape{Kind: "polygon", Points: []LatLon{{0, 0}, {2, 4}}})
	if c != (LatLon{1, 2}) {
		t.Error("centre")
	}
	cb := FenceBounds(Shape{Kind: "circle", Points: []LatLon{{0, 0}}, RadiusKm: f64((math.Pi / 180 * EarthRadiusKm))})
	near(t, "circle north", cb.North, 1, 1e-9)
	near(t, "circle east", cb.East, 1, 1e-9)
}

func TestMercator(t *testing.T) {
	if math.Floor(MercatorX(106.8, 256)) != 203 {
		t.Error("x")
	}
	y := MercatorY(-6.2, 1<<10, 85.0511)
	near(t, "roundtrip", MercatorLat(y, 1<<10), -6.2, 1e-9)
	near(t, "lon", MercatorLon(MercatorX(-73.5, 4096), 4096), -73.5, 1e-12)
	near(t, "clamp", MercatorY(89, 1, 85), MercatorY(85, 1, 85), 0)
}

func TestJSNumbers(t *testing.T) {
	cases := []struct {
		x    float64
		d    int
		want string
	}{
		{0.015625, 5, "0.01563"}, {-1.000005, 5, "-1.00001"}, {1.005, 2, "1.00"}, {-0.000001, 2, "-0.00"},
		{9.999999, 5, "10.00000"}, {0, 5, "0.00000"}, {math.Copysign(0, -1), 2, "0.00"}, {123.456, 0, "123"}, {0.5, 0, "1"}, {-0.5, 0, "-1"},
	}
	for _, c := range cases {
		if got := ToFixedString(c.x, c.d); got != c.want {
			t.Errorf("toFixed(%v,%d) = %q want %q", c.x, c.d, got, c.want)
		}
	}
	if ToFixed(106.123456, 5) != 106.12346 {
		t.Error("ToFixed")
	}
	for x, want := range map[float64]float64{0.5: 1, -0.5: -0, -1.5: -1, 2.5: 3, 0.49999999999999994: 0, -2.6: -3} {
		if got := JSRound(x); got != want {
			t.Errorf("JSRound(%v)=%v want %v", x, got, want)
		}
	}
	if WrapLon(190) != -170 || WrapLon(-190) != 170 || WrapLon(180) != -180 {
		t.Error("WrapLon")
	}
	u := UnwrapLons([]float64{179, -179, -170})
	if u[1] != 181 || u[2] != 190 {
		t.Errorf("unwrap %v", u)
	}
}

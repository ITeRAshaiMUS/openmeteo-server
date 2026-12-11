package voyage

import (
	"math"
	"reflect"
	"testing"
	"time"

	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/geo"
)

var routeT0 = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

// routeXY is a point x nm east and y nm north of (0, 120).
func routeXY(x, y float64) geo.XY { return geo.XY{120 + x/60.04, y / 60.04} }

func routeOf(xy ...float64) *refRoute {
	var pts []geo.XY
	for i := 0; i < len(xy); i += 2 {
		pts = append(pts, routeXY(xy[i], xy[i+1]))
	}
	return newRefRoute(pts)
}

// sail moves in a straight line at 10 kn, a point a minute, from the last of pts.
func sail(pts []Point, x, y float64) []Point {
	to := routeXY(x, y)
	if len(pts) == 0 {
		return []Point{{Time: routeT0, Lat: to[1], Lon: to[0]}}
	}
	a := pts[len(pts)-1]
	n := int(math.Ceil(geo.NmXY(geo.XY{a.Lon, a.Lat}, to) * 6))
	for i := 1; i <= n; i++ {
		f := float64(i) / float64(n)
		pts = append(pts, Point{Time: a.Time.Add(time.Duration(i) * time.Minute),
			Lat: a.Lat + (to[1]-a.Lat)*f, Lon: a.Lon + (to[0]-a.Lon)*f})
	}
	return pts
}

func sailAll(xy ...float64) (pts []Point) {
	for i := 0; i < len(xy); i += 2 {
		pts = sail(pts, xy[i], xy[i+1])
	}
	return pts
}

// follow returns the distance to go at every point (-1 = unknown), and checks that it never grows.
func follow(t *testing.T, r *refRoute, pts []Point) []float64 {
	t.Helper()
	g := &progress{route: r}
	out := make([]float64, len(pts))
	last := math.Inf(1)
	for i, p := range pts {
		d := g.toGo(p)
		if d == nil {
			out[i] = -1
			continue
		}
		if *d > last {
			t.Fatalf("point %d: distance to go grew from %.2f to %.2f", i, last, *d)
		}
		last, out[i] = *d, *d
	}
	return out
}

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %.3f, want %.3f", what, got, want)
	}
}

func TestToGoStraightAndBent(t *testing.T) {
	pts := sailAll(0, 1, 30, 1) // a mile off the line
	d := follow(t, routeOf(0, 0, 30, 0), pts)
	near(t, "start", d[0], 30, 0.05)
	near(t, "middle", d[len(d)/2], 15, 0.2)
	near(t, "end", d[len(d)-1], 0, 0.05)

	pts = sailAll(0, 0, 10, 0, 10, 10)
	d = follow(t, routeOf(0, 0, 10, 0, 10, 10), pts)
	near(t, "bent start", d[0], 20, 0.05)
	near(t, "bend", d[60], 10, 0.2)
	near(t, "bent end", d[len(d)-1], 0, 0.05)
}

func TestToGoDoublingBack(t *testing.T) {
	r := routeOf(0, 0, 20, 0, 20, 1, 0, 1) // up a river and down again; 41 nm
	// All the way in, the ship is nearer to the way out.
	d := follow(t, r, sailAll(0, 0.7, 19, 0.7, 20, 0.5, 19, 0.8, 0, 0.8))
	near(t, "start", d[0], 41, 0.1)
	near(t, "going in", d[60], 31, 0.5)
	near(t, "still going in", d[105], 23.5, 0.5)
	near(t, "coming out", d[len(d)-60], 10, 1)
	near(t, "end", d[len(d)-1], 0, 0.1)
}

func TestToGoDetour(t *testing.T) {
	// Leaves the route, 20 nm north, and rejoins it 20 nm further.
	pts := sailAll(0, 0, 20, 0, 20, 20, 40, 20, 40, 0, 60, 0)
	d := follow(t, routeOf(0, 0, 60, 0), pts)
	near(t, "before", d[60], 50, 0.5)
	for i, p := range pts {
		if y := p.Lat * 60.04; y > 5.1 && d[i] != -1 || y < 4.9 && d[i] == -1 {
			t.Fatalf("%.2f nm off the route: %v", y, d[i])
		}
	}
	near(t, "after", d[len(d)-60], 10, 0.5)
	near(t, "end", d[len(d)-1], 0, 0.1)
}

func TestToGoDiversionBackwards(t *testing.T) {
	// Turns back 10 nm, then sails on: unknown while far behind where it already was.
	d := follow(t, routeOf(0, 0, 60, 0), sailAll(0, 0, 20, 0, 10, 0, 60, 0))
	near(t, "back", d[180], -1, 0)
	near(t, "a little back", d[135], 40, 0.2)
	near(t, "end", d[len(d)-1], 0, 0.1)
}

func TestToGoShortcut(t *testing.T) {
	// The route goes round a cape; the ship finds a passage 4 nm wide.
	r := routeOf(0, 0, 10, 0, 10, 40, 14, 40, 14, 0, 40, 0)
	d := follow(t, r, sailAll(0, 0, 40, 0))
	near(t, "start", d[0], 120, 0.5)
	near(t, "after the passage", d[len(d)-60], 10, 0.5)
	near(t, "end", d[len(d)-1], 0, 0.1)
}

func TestToGoGap(t *testing.T) {
	pts := sailAll(0, 0, 60, 0)
	pts = append(pts[:60:60], pts[240:]...)
	d := follow(t, routeOf(0, 0, 60, 0), pts)
	near(t, "after the gap", d[60], 20, 0.5)
}

func TestToGoStartsOffRoute(t *testing.T) {
	d := follow(t, routeOf(0, 0, 30, 0), sailAll(0, 20, 30, 20))
	for i, v := range d {
		if v != -1 {
			t.Fatalf("point %d = %v, want unknown", i, v)
		}
	}
	if newRefRoute([]geo.XY{{1, 1}}) != nil || newRefRoute(nil) != nil {
		t.Error("a route needs two points")
	}
	// Repeated points have no length to divide by.
	near(t, "repeated points", follow(t, routeOf(0, 0, 0, 0, 10, 0, 10, 0), sailAll(1, 0))[0], 9, 0.05)
}

func TestRouteLine(t *testing.T) {
	a, p, q, b := geo.XY{1, 0}, geo.XY{2, 0}, geo.XY{3, 0}, geo.XY{4, 0}
	for name, c := range map[string]struct {
		path []geo.XY
		legs [][]geo.XY
	}{
		"both":       {[]geo.XY{p, q}, [][]geo.XY{{a, p}, {q, b}}},
		"only start": {[]geo.XY{p, q, b}, [][]geo.XY{{a, p}}},
		"only end":   {[]geo.XY{a, p, q}, [][]geo.XY{{q, b}}},
		"none":       {[]geo.XY{a, p, q, b}, nil},
		"joint":      {[]geo.XY{a, p, q, b}, [][]geo.XY{{p, {2.5, 0}}, {q, b}}},
	} {
		plan := &eta.Plan{Path: c.path, Approach: c.legs}
		if got := routeLine(a, plan, b); !reflect.DeepEqual(got, []geo.XY{a, p, q, b}) {
			t.Errorf("%s: %v", name, got)
		}
		if len(plan.Path) != len(c.path) {
			t.Errorf("%s: the plan changed", name)
		}
	}
}

func TestSimplify(t *testing.T) {
	in := []geo.XY{routeXY(0, 0), routeXY(5, 0.05), routeXY(10, 0), routeXY(10, 5), routeXY(10, 10)}
	if got, want := simplify(in, 0.1), []geo.XY{in[0], in[2], in[4]}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if got := simplify(in[:2], 0.1); len(got) != 2 {
		t.Errorf("%v", got)
	}
	// Back to where it started: the far end stays.
	loop := []geo.XY{routeXY(0, 0), routeXY(5, 0), routeXY(0, 0)}
	if got := simplify(loop, 0.1); len(got) != 3 {
		t.Errorf("loop: %v", got)
	}
	var zigzag []Point
	for i := range 800 {
		p := routeXY(float64(i)/10, float64(i%2))
		zigzag = append(zigzag, Point{Lat: p[1], Lon: p[0]})
	}
	if got := trackLine(zigzag); len(got) > trackMaxPoints {
		t.Errorf("%d points", len(got))
	}
}

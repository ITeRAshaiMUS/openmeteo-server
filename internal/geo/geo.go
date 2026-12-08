// Package geo holds the pure geometry shared by the ported server: geofence rings and overlap tests
// (geofences.ts), great-circle distance and bearing (tides.ts, ramus/eta.ts, ramus/routes.ts),
// the port outline hull (ports/import.ts), the CAP circle ring (cap/parse.ts) and Web Mercator
// helpers (tiles-seed.ts, ramus/waterRouter.ts).
//
// Coordinate order matters and follows the TS:
//
//	LatLon = [2]float64{lat, lon}  (geofence points, destination(), port outlines)
//	XY     = [2]float64{lon, lat}  (rings, GeoJSON, CAP areas, eta/waterRouter "LonLat")
//
// Earth radius differs per call site in the TS and is kept that way: EarthRadiusKm (6371.0088,
// mean radius) almost everywhere, EarthRadiusKmTides (6371) in tides.ts.
package geo

import (
	"math"
	"sort"
)

// LatLon is a point as [lat, lon] in degrees.
type LatLon = [2]float64

// XY is a point as [lon, lat] in degrees; longitudes may run past ±180 so rings crossing the
// antimeridian stay continuous.
type XY = [2]float64

// Box is [west, south, east, north].
type Box = [4]float64

const (
	// EarthRadiusKm is the mean Earth radius used by geofences.ts, ports/import.ts and ramus/eta.ts.
	EarthRadiusKm = 6371.0088
	// EarthRadiusKmTides is the radius tides.ts uses for its haversine.
	EarthRadiusKmTides = 6371.0
	// KmPerNm converts kilometres to nautical miles (km / KmPerNm).
	KmPerNm = 1.852
)

func toRad(d float64) float64 { return d * math.Pi / 180 }
func toDeg(r float64) float64 { return r * 180 / math.Pi }

// --- Distance / bearing -----------------------------------------------------------------------

// HaversineKmR is the haversine great-circle distance with an explicit Earth radius (km).
func HaversineKmR(lat1, lon1, lat2, lon2, radiusKm float64) float64 {
	dLat := toRad(lat2 - lat1)
	dLon := toRad(lon2 - lon1)
	a := math.Pow(math.Sin(dLat/2), 2) + math.Cos(toRad(lat1))*math.Cos(toRad(lat2))*math.Pow(math.Sin(dLon/2), 2)
	return 2 * radiusKm * math.Asin(math.Sqrt(a))
}

// HaversineKm is the great-circle distance in km with R = 6371.0088 (ports/import.ts km()).
func HaversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	return HaversineKmR(lat1, lon1, lat2, lon2, EarthRadiusKm)
}

// HaversineKmTides is tides.ts haversineKm (R = 6371).
func HaversineKmTides(lat1, lon1, lat2, lon2 float64) float64 {
	return HaversineKmR(lat1, lon1, lat2, lon2, EarthRadiusKmTides)
}

// KmLatLon is ports/import.ts km(a, b) for [lat, lon] points.
func KmLatLon(a, b LatLon) float64 { return HaversineKm(a[0], a[1], b[0], b[1]) }

// NmXY is ramus/eta.ts nm(): great-circle distance in nautical miles between [lon, lat] points.
func NmXY(a, b XY) float64 { return HaversineKm(a[1], a[0], b[1], b[0]) / KmPerNm }

// LineNmXY is ramus/eta.ts lineNm(): length of a [lon, lat] polyline in nautical miles.
func LineNmXY(pts []XY) float64 {
	s := 0.0
	for i := 1; i < len(pts); i++ {
		s += NmXY(pts[i-1], pts[i])
	}
	return s
}

// InitialBearing is the initial great-circle bearing from 1 to 2 in degrees [0, 360) (ramus/routes.ts bearing()).
func InitialBearing(lat1, lon1, lat2, lon2 float64) float64 {
	y := math.Sin(toRad(lon2-lon1)) * math.Cos(toRad(lat2))
	x := math.Cos(toRad(lat1))*math.Sin(toRad(lat2)) - math.Sin(toRad(lat1))*math.Cos(toRad(lat2))*math.Cos(toRad(lon2-lon1))
	return math.Mod(math.Atan2(y, x)*180/math.Pi+360, 360)
}

// Destination is the point km away from `from` on compass bearing brg (geofences.ts destination, R = 6371.0088).
func Destination(from LatLon, brg, km float64) LatLon {
	d := km / EarthRadiusKm
	th := toRad(brg)
	p1 := toRad(from[0])
	l1 := toRad(from[1])
	p2 := math.Asin(math.Sin(p1)*math.Cos(d) + math.Cos(p1)*math.Sin(d)*math.Cos(th))
	l2 := l1 + math.Atan2(math.Sin(th)*math.Sin(d)*math.Cos(p1), math.Cos(d)-math.Sin(p1)*math.Sin(p2))
	return LatLon{toDeg(p2), toDeg(l2)}
}

// ProjectOnSegment is ramus/eta.ts project(): the closest point to p on segment a–b (flat projection
// scaled by cos(p.lat)), and its distance from p in nautical miles. All points are [lon, lat].
func ProjectOnSegment(p, a, b XY) (XY, float64) {
	k := math.Cos(p[1] * math.Pi / 180)
	ax, ay, bx, by, px, py := a[0]*k, a[1], b[0]*k, b[1], p[0]*k, p[1]
	dx, dy := bx-ax, by-ay
	t := 0.0
	if dx != 0 || dy != 0 {
		t = math.Max(0, math.Min(1, ((px-ax)*dx+(py-ay)*dy)/(dx*dx+dy*dy)))
	}
	point := XY{a[0] + (b[0]-a[0])*t, a[1] + (b[1]-a[1])*t}
	return point, NmXY(p, point)
}

// --- Longitude helpers ------------------------------------------------------------------------

// Near brings lon within 180° of ref (geofences.ts near()).
func Near(lon, ref float64) float64 {
	l := lon
	for l-ref > 180 {
		l -= 360
	}
	for l-ref < -180 {
		l += 360
	}
	return l
}

// WrapLon maps any longitude into [-180, 180) like ((((lon + 180) % 360) + 360) % 360) - 180.
func WrapLon(lon float64) float64 {
	return math.Mod(math.Mod(lon+180, 360)+360, 360) - 180
}

// UnwrapLons makes a sequence of longitudes continuous (each within 180° of the previous one).
func UnwrapLons(lons []float64) []float64 {
	out := make([]float64, 0, len(lons))
	for i, l := range lons {
		if i > 0 {
			l = Near(l, out[i-1])
		}
		out = append(out, l)
	}
	return out
}

// --- Fences -----------------------------------------------------------------------------------

// Shape is the geometry of a geofence (GeofenceRow kind/points/radius_km).
type Shape struct {
	Kind     string   // "polygon" | "circle"
	Points   []LatLon // [lat, lon]; a circle has exactly one (its centre)
	RadiusKm *float64 // circles only
}

func (s Shape) radius() float64 {
	if s.RadiusKm == nil {
		return 0
	}
	return *s.RadiusKm
}

// FenceRing is the fence outline as a continuous [lon, lat] ring (straight edges, as Leaflet
// draws them). A circle becomes 72 points, every 5°, with latitudes clamped to ±89.9.
func FenceRing(f Shape) []XY {
	if f.Kind == "circle" {
		if len(f.Points) == 0 {
			return []XY{}
		}
		c := f.Points[0]
		ring := make([]XY, 0, 72)
		for i := 0; i < 72; i++ {
			p := Destination(c, float64(i*5), f.radius())
			ring = append(ring, XY{Near(p[1], c[1]), math.Max(-89.9, math.Min(89.9, p[0]))})
		}
		return ring
	}
	ring := make([]XY, 0, len(f.Points))
	for _, p := range f.Points {
		lon := p[1]
		if len(ring) > 0 {
			lon = Near(lon, ring[len(ring)-1][0])
		}
		ring = append(ring, XY{lon, p[0]})
	}
	return ring
}

// RingAreaKm2 is the area of a [lon, lat] ring on the sphere in km² (R = 6371.0088).
func RingAreaKm2(ring []XY) float64 {
	sum := 0.0
	for i := range ring {
		x1, y1 := ring[i][0], ring[i][1]
		x2, y2 := ring[(i+1)%len(ring)][0], ring[(i+1)%len(ring)][1]
		sum += toRad(x2-x1) * (2 + math.Sin(toRad(y1)) + math.Sin(toRad(y2)))
	}
	return math.Abs(sum * EarthRadiusKm * EarthRadiusKm / 2)
}

// BBox is the [west, south, east, north] box of a ring (±Inf for an empty ring).
func BBox(ring []XY) Box {
	w, s, e, n := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, p := range ring {
		x, y := p[0], p[1]
		if x < w {
			w = x
		}
		if x > e {
			e = x
		}
		if y < s {
			s = y
		}
		if y > n {
			n = y
		}
	}
	return Box{w, s, e, n}
}

// BoxesOverlap reports whether two boxes touch or overlap.
func BoxesOverlap(a, b Box) bool {
	return a[0] <= b[2] && b[0] <= a[2] && a[1] <= b[3] && b[1] <= a[3]
}

// PointInRing is the even-odd ray casting test (p and ring in the same [x, y] order).
func PointInRing(p XY, ring []XY) bool {
	x, y := p[0], p[1]
	inside := false
	for i, j := 0, len(ring)-1; i < len(ring); j, i = i, i+1 {
		xi, yi := ring[i][0], ring[i][1]
		xj, yj := ring[j][0], ring[j][1]
		if (yi > y) != (yj > y) && x < (xj-xi)*(y-yi)/(yj-yi)+xi {
			inside = !inside
		}
	}
	return inside
}

// Orient is the sign of the turn a→b→c (1 left, -1 right, 0 collinear within 1e-12).
func Orient(a, b, c XY) int {
	v := (b[0]-a[0])*(c[1]-a[1]) - (b[1]-a[1])*(c[0]-a[0])
	if v > 1e-12 {
		return 1
	}
	if v < -1e-12 {
		return -1
	}
	return 0
}

func onSeg(a, b, p XY) bool {
	return math.Min(a[0], b[0]) <= p[0] && p[0] <= math.Max(a[0], b[0]) && math.Min(a[1], b[1]) <= p[1] && p[1] <= math.Max(a[1], b[1])
}

// SegmentsCross reports whether segments p1–p2 and p3–p4 intersect (touching counts).
func SegmentsCross(p1, p2, p3, p4 XY) bool {
	d1, d2, d3, d4 := Orient(p3, p4, p1), Orient(p3, p4, p2), Orient(p1, p2, p3), Orient(p1, p2, p4)
	if d1 != d2 && d3 != d4 {
		return true
	}
	return (d1 == 0 && onSeg(p3, p4, p1)) || (d2 == 0 && onSeg(p3, p4, p2)) || (d3 == 0 && onSeg(p1, p2, p3)) || (d4 == 0 && onSeg(p1, p2, p4))
}

// RingsOverlap reports whether two rings overlap (touching counts), given their boxes.
func RingsOverlap(a []XY, ab Box, b []XY, bb Box) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if !BoxesOverlap(ab, bb) {
		return false
	}
	if PointInRing(a[0], b) || PointInRing(b[0], a) {
		return true
	}
	for i := range a {
		a1, a2 := a[i], a[(i+1)%len(a)]
		sb := Box{math.Min(a1[0], a2[0]), math.Min(a1[1], a2[1]), math.Max(a1[0], a2[0]), math.Max(a1[1], a2[1])}
		if !BoxesOverlap(sb, bb) {
			continue
		}
		for j := range b {
			if SegmentsCross(a1, a2, b[j], b[(j+1)%len(b)]) {
				return true
			}
		}
	}
	return false
}

// ShiftRing moves a ring dx degrees in longitude (the same slice when dx is 0).
func ShiftRing(ring []XY, dx float64) []XY {
	if dx == 0 {
		return ring
	}
	out := make([]XY, len(ring))
	for i, p := range ring {
		out[i] = XY{p[0] + dx, p[1]}
	}
	return out
}

// worldShifts are the neighbouring world copies tried for antimeridian handling.
var worldShifts = [3]float64{0, -360, 360}

// OverlapsWrapped tests a fence ring (with box fb) against another ring, trying the other ring on
// the neighbouring world copies too (±360°, antimeridian).
func OverlapsWrapped(fence []XY, fb Box, other []XY) bool {
	ob := BBox(other)
	for _, dx := range worldShifts {
		box := Box{ob[0] + dx, ob[1], ob[2] + dx, ob[3]}
		if BoxesOverlap(fb, box) && RingsOverlap(fence, fb, ShiftRing(other, dx), box) {
			return true
		}
	}
	return false
}

// ContainsWrapped tests whether a ring (with box fb) contains a [lon, lat] point, also trying the
// point shifted ±360°.
func ContainsWrapped(fence []XY, fb Box, p XY) bool {
	x, y := p[0], p[1]
	for _, dx := range worldShifts {
		q := XY{x + dx, y}
		if q[0] >= fb[0] && q[0] <= fb[2] && y >= fb[1] && y <= fb[3] && PointInRing(q, fence) {
			return true
		}
	}
	return false
}

// FenceContainsPoint is geofences.ts fenceContainsPoint: is (lat, lon) inside the fence?
func FenceContainsPoint(f Shape, lat, lon float64) bool {
	ring := FenceRing(f)
	return ContainsWrapped(ring, BBox(ring), XY{lon, lat})
}

// FenceOverlapsAnyRing is the per-alert test of geofences.ts alertsInFence: does the fence overlap
// any of the [lon, lat] rings? Callers checking many alerts should compute FenceRing/BBox once and
// call OverlapsWrapped directly.
func FenceOverlapsAnyRing(f Shape, rings [][]XY) bool {
	ring := FenceRing(f)
	box := BBox(ring)
	for _, r := range rings {
		if OverlapsWrapped(ring, box, r) {
			return true
		}
	}
	return false
}

// RingsCoverPoint is geofences.ts alertCovers: does any of the [lon, lat] rings contain (lat, lon)?
func RingsCoverPoint(rings [][]XY, lat, lon float64) bool {
	for _, r := range rings {
		if ContainsWrapped(r, BBox(r), XY{lon, lat}) {
			return true
		}
	}
	return false
}

// SeverityRank orders CAP severities: Extreme 0, Severe 1, Moderate 2, Minor 3, anything else 4.
// A nil severity ranks 4.
func SeverityRank(s *string) int {
	if s == nil {
		return 4
	}
	return SeverityRankString(*s)
}

// SeverityRankString is SeverityRank for a plain string.
func SeverityRankString(s string) int {
	switch s {
	case "Extreme":
		return 0
	case "Severe":
		return 1
	case "Moderate":
		return 2
	case "Minor":
		return 3
	}
	return 4
}

// Bounds is a lat/lon box; west/east may run past ±180.
type Bounds struct{ South, North, West, East float64 }

// FenceBounds is zoneConditions.ts fenceBounds: a circle uses the points 0/90/180/270° on its
// edge, a polygon its corners; longitudes are unwrapped so a zone across ±180° has a sensible box.
func FenceBounds(f Shape) Bounds {
	pts := f.Points
	if f.Kind == "circle" && len(f.Points) > 0 {
		pts = make([]LatLon, 0, 4)
		for _, b := range []float64{0, 90, 180, 270} {
			pts = append(pts, Destination(f.Points[0], b, f.radius()))
		}
	}
	b := Bounds{South: math.Inf(1), North: math.Inf(-1), West: math.Inf(1), East: math.Inf(-1)}
	lons := make([]float64, 0, len(pts))
	for _, p := range pts {
		lons = append(lons, p[1])
		b.South = math.Min(b.South, p[0])
		b.North = math.Max(b.North, p[0])
	}
	for _, l := range UnwrapLons(lons) {
		b.West = math.Min(b.West, l)
		b.East = math.Max(b.East, l)
	}
	return b
}

// FenceCentre is zoneConditions.ts centre(): a circle's centre or the mean of a polygon's points.
func FenceCentre(f Shape) LatLon {
	if f.Kind == "circle" && len(f.Points) > 0 {
		return f.Points[0]
	}
	var la, lo float64
	for _, p := range f.Points {
		la += p[0]
		lo += p[1]
	}
	n := float64(len(f.Points))
	return LatLon{la / n, lo / n}
}

// --- Hull / port outline ------------------------------------------------------------------------

// Cross is the z component of (a-o)×(b-o).
func Cross(o, a, b [2]float64) float64 {
	return (a[0]-o[0])*(b[1]-o[1]) - (a[1]-o[1])*(b[0]-o[0])
}

// ConvexHull is Andrew's monotone chain on [x, y] points (collinear points dropped), counter-
// clockwise starting from the lowest x. Like the TS it returns an empty hull for fewer than 2 points.
// The input is not modified.
func ConvexHull(points [][2]float64) [][2]float64 {
	pts := append([][2]float64(nil), points...)
	sort.SliceStable(pts, func(i, j int) bool {
		if pts[i][0] != pts[j][0] {
			return pts[i][0] < pts[j][0]
		}
		return pts[i][1] < pts[j][1]
	})
	lower := [][2]float64{}
	for _, p := range pts {
		for len(lower) >= 2 && Cross(lower[len(lower)-2], lower[len(lower)-1], p) <= 0 {
			lower = lower[:len(lower)-1]
		}
		lower = append(lower, p)
	}
	upper := [][2]float64{}
	for i := len(pts) - 1; i >= 0; i-- {
		p := pts[i]
		for len(upper) >= 2 && Cross(upper[len(upper)-2], upper[len(upper)-1], p) <= 0 {
			upper = upper[:len(upper)-1]
		}
		upper = append(upper, p)
	}
	hull := [][2]float64{}
	if len(lower) > 0 {
		hull = append(hull, lower[:len(lower)-1]...)
	}
	if len(upper) > 0 {
		hull = append(hull, upper[:len(upper)-1]...)
	}
	return hull
}

// LocalKmScale is the flat km projection ports/import.ts uses around latitude lat0:
// x = lon * kx, y = lat * ky with kx = 111.32·cos(lat0), ky = 110.57.
func LocalKmScale(lat0 float64) (kx, ky float64) {
	return 111.32 * math.Cos(toRad(lat0)), 110.57
}

// Outline is ports/import.ts outline(): the convex hull of a 12-point circle of marginKm around
// each [lat, lon] point, in a local km projection, returned as [lat, lon] rounded to 1e-5°.
func Outline(points []LatLon, marginKm float64) []LatLon {
	if len(points) == 0 {
		return []LatLon{}
	}
	lat0 := 0.0
	for _, p := range points {
		lat0 += p[0]
	}
	lat0 /= float64(len(points))
	kx, ky := LocalKmScale(lat0)
	pts := make([][2]float64, 0, len(points)*12)
	for _, p := range points {
		lat, lon := p[0], p[1]
		for i := 0; i < 12; i++ {
			a := float64(i) / 12 * 2 * math.Pi
			pts = append(pts, [2]float64{lon*kx + marginKm*math.Cos(a), lat*ky + marginKm*math.Sin(a)})
		}
	}
	hull := ConvexHull(pts)
	out := make([]LatLon, len(hull))
	for i, h := range hull {
		out[i] = LatLon{JSRound(h[1]/ky*1e5) / 1e5, JSRound(h[0]/kx*1e5) / 1e5}
	}
	return out
}

// --- CAP circle ---------------------------------------------------------------------------------

// CircleRing is the cap/parse.ts parseCircle ring: n+1 [lon, lat] points (closed, first == last)
// on a flat-earth ellipse of radiusKm around (lat, lon), each coordinate rounded like
// +x.toFixed(5). cap/parse.ts uses n = 48 and clamps the radius to at least 0.5 km itself.
func CircleRing(lat, lon, radiusKm float64, n int) []XY {
	dLat := radiusKm / 111.32
	dLon := radiusKm / (111.32 * math.Max(0.05, math.Cos(lat*math.Pi/180)))
	ring := make([]XY, 0, n+1)
	for i := 0; i <= n; i++ {
		a := float64(i) / float64(n) * 2 * math.Pi
		ring = append(ring, XY{ToFixed(lon+dLon*math.Cos(a), 5), ToFixed(lat+dLat*math.Sin(a), 5)})
	}
	return ring
}

// --- Web Mercator -------------------------------------------------------------------------------

// MercatorX is the global x (0..world) of a longitude; world = 2^z for tile numbers or 256·2^z for pixels.
func MercatorX(lon, world float64) float64 { return (lon + 180) / 360 * world }

// MercatorY is the global y (0..world) of a latitude clamped to ±maxLat (tiles-seed.ts uses
// 85.0511, waterRouter.ts 85).
func MercatorY(lat, world, maxLat float64) float64 {
	r := math.Max(-maxLat, math.Min(maxLat, lat)) * math.Pi / 180
	return (1 - math.Log(math.Tan(r)+1/math.Cos(r))/math.Pi) / 2 * world
}

// MercatorLon is the inverse of MercatorX.
func MercatorLon(x, world float64) float64 { return x/world*360 - 180 }

// MercatorLat is the inverse of MercatorY.
func MercatorLat(y, world float64) float64 {
	return math.Atan(math.Sinh(math.Pi*(1-2*y/world))) * 180 / math.Pi
}

// --- JS number helpers ----------------------------------------------------------------------------

// JSRound is JavaScript Math.round: nearest integer, halves toward +Infinity.
func JSRound(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	r := math.Floor(x)
	if x-r >= 0.5 {
		r++
	}
	return r
}

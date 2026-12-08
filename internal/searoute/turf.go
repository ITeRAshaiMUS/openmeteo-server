package searoute

import "math"

// Faithful ports of the @turf 7.4.0 helpers searoute-ts relies on. The arithmetic is written in
// the same order as the JavaScript, and every product that feeds a sum is wrapped in float64(...)
// so the Go compiler never fuses it into an FMA (which would change the last bits on arm64 /
// GOAMD64=v3 and could flip a near-tie in Dijkstra or snapping).

// earthRadius is @turf/helpers' earthRadius in metres. It (and pi2 below) are variables, not
// constants, so the factors are computed with float64 rounding at each step like JavaScript does
// (Go constant arithmetic is exact and could differ in the last bit).
var earthRadius = 6371008.8

var pi2 = 2 * float64(math.Pi)

// unitFactors mirrors @turf/helpers `factors` (radians → unit).
var unitFactors = map[string]float64{
	"centimeters":   earthRadius * 100,
	"centimetres":   earthRadius * 100,
	"cm":            earthRadius * 100,
	"degrees":       360 / pi2,
	"deg":           360 / pi2,
	"feet":          earthRadius * 3.28084,
	"ft":            earthRadius * 3.28084,
	"inches":        earthRadius * 39.37,
	"in":            earthRadius * 39.37,
	"kilometers":    earthRadius / 1e3,
	"kilometres":    earthRadius / 1e3,
	"km":            earthRadius / 1e3,
	"meters":        earthRadius,
	"metres":        earthRadius,
	"m":             earthRadius,
	"miles":         earthRadius / 1609.344,
	"mi":            earthRadius / 1609.344,
	"millimeters":   earthRadius * 1e3,
	"millimetres":   earthRadius * 1e3,
	"mm":            earthRadius * 1e3,
	"nauticalmiles": earthRadius / 1852,
	"nmi":           earthRadius / 1852,
	"radians":       1,
	"rad":           1,
	"yards":         earthRadius * 1.0936,
	"yd":            earthRadius * 1.0936,
}

var (
	kmFactor      = earthRadius / 1e3
	degreesFactor = 360 / pi2
)

// degreesToRadians is @turf/helpers degreesToRadians: (deg % 360) * PI / 180.
func degreesToRadians(d float64) float64 {
	return math.Mod(d, 360) * math.Pi / 180
}

// radiansToDegrees is @turf/helpers radiansToDegrees: (rad % 2PI) * 180 / PI.
func radiansToDegrees(r float64) float64 {
	return math.Mod(r, 2*math.Pi) * 180 / math.Pi
}

// haversineRad is @turf/distance before the radians → units conversion.
func haversineRad(from, to [2]float64) float64 {
	dLat := degreesToRadians(to[1] - from[1])
	dLon := degreesToRadians(to[0] - from[0])
	lat1 := degreesToRadians(from[1])
	lat2 := degreesToRadians(to[1])
	s1 := math.Sin(dLat / 2)
	s2 := math.Sin(dLon / 2)
	a := float64(s1*s1) + float64(float64(float64(s2*s2)*math.Cos(lat1))*math.Cos(lat2))
	return 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// distanceKm is @turf/distance with units "kilometers".
func distanceKm(from, to [2]float64) float64 { return haversineRad(from, to) * kmFactor }

// distanceDeg is @turf/distance with units "degrees".
func distanceDeg(from, to [2]float64) float64 { return haversineRad(from, to) * degreesFactor }

// lineLength is @turf/length of a LineString: the segment distances summed in order.
func lineLength(coords [][2]float64, factor float64) float64 {
	total := 0.0
	for i := 1; i < len(coords); i++ {
		total += haversineRad(coords[i-1], coords[i]) * factor
	}
	return total
}

type vec3 [3]float64

func dot3(a, b vec3) float64 {
	return float64(float64(a[0]*b[0])+float64(a[1]*b[1])) + float64(a[2]*b[2])
}

func cross3(a, b vec3) vec3 {
	return vec3{
		float64(a[1]*b[2]) - float64(a[2]*b[1]),
		float64(a[2]*b[0]) - float64(a[0]*b[2]),
		float64(a[0]*b[1]) - float64(a[1]*b[0]),
	}
}

func normalize3(v vec3) vec3 {
	m := math.Sqrt(float64(float64(v[0]*v[0])+float64(v[1]*v[1])) + float64(v[2]*v[2]))
	return vec3{v[0] / m, v[1] / m, v[2] / m}
}

func lngLatToVector(a [2]float64) vec3 {
	lat := degreesToRadians(a[1])
	lng := degreesToRadians(a[0])
	return vec3{math.Cos(lat) * math.Cos(lng), math.Cos(lat) * math.Sin(lng), math.Sin(lat)}
}

func vectorToLngLat(v vec3) [2]float64 {
	z := math.Min(math.Max(v[2], -1), 1)
	lat := radiansToDegrees(math.Asin(z))
	lng := radiansToDegrees(math.Atan2(v[1], v[0]))
	return [2]float64{lng, lat}
}

// nearestPointOnSegment is @turf/nearest-point-on-line's nearestPointOnSegment.
func nearestPointOnSegment(posA, posB, posC [2]float64) [2]float64 {
	A := lngLatToVector(posA)
	B := lngLatToVector(posB)
	C := lngLatToVector(posC)
	axis := cross3(A, B)
	if axis[0] == 0 && axis[1] == 0 && axis[2] == 0 {
		if dot3(A, B) > 0 {
			return posB
		}
		return posC
	}
	target := cross3(axis, C)
	if target[0] == 0 && target[1] == 0 && target[2] == 0 {
		return posB
	}
	I1 := normalize3(cross3(target, axis))
	I2 := vec3{-I1[0], -I1[1], -I1[2]}
	I := I2
	if dot3(C, I1) > dot3(C, I2) {
		I = I1
	}
	axisNorm := normalize3(axis)
	cmpAI := dot3(cross3(A, I), axisNorm)
	cmpIB := dot3(cross3(I, B), axisNorm)
	if cmpAI >= 0 && cmpIB >= 0 {
		return vectorToLngLat(I)
	}
	if dot3(A, C) > dot3(B, C) {
		return posA
	}
	return posB
}

// pointToLineDistanceKm is @turf/point-to-line-distance (method "geodesic", units "kilometers")
// for a LineString: per segment, nearestPointOnLine in degrees, the minimum converted to km.
func pointToLineDistanceKm(p [2]float64, line [][2]float64) float64 {
	best := math.Inf(1)
	for i := 1; i < len(line); i++ {
		a, b := line[i-1], line[i]
		var ip [2]float64
		switch {
		case b == p:
			ip = b
		case a == p:
			ip = a
		default:
			ip = nearestPointOnSegment(a, b, p)
		}
		if d := distanceDeg(p, ip); d < best {
			best = d
		}
	}
	// convertLength(best, "degrees", "kilometers")
	return best / degreesFactor * kmFactor
}

// Package positions builds collection.positions, the clean one-row-per-minute vessel track, from the
// raw telemetry in ramus_readings. Bad points are flagged, never dropped.
package positions

import (
	"math"
	"time"
)

// Quality flags (bits of qc_flags).
const (
	FlagInvalid int16 = 1 << iota // lat/lon 0,0 or out of range
	FlagJump                      // unreachable from the last good point (> maxKn)
	FlagClock                     // device time ahead of the time RAMUS received it
	FlagFrozen                    // moving according to SOG, but the position stays the same
)

const (
	maxKn        = 25.0
	clockAhead   = 5 * time.Minute
	frozenKn     = 2.0
	frozenPoints = 5
	// settle: this many consecutive points that agree with each other win over the track they
	// jumped away from, so one wrong fix cannot get everything after it flagged.
	settle = 3
)

// Point is one row of collection.positions.
type Point struct {
	Time     time.Time
	Received time.Time
	Lat, Lon float64
	SOG      *float64
	Heading  *float64
	RPM      *float64
	FuelRate *float64
	Flags    int16
}

func validPosition(lat, lon float64) bool {
	return math.Abs(lat) <= 90 && math.Abs(lon) <= 180 && !(lat == 0 && lon == 0)
}

// distanceNM is the great-circle distance in nautical miles.
func distanceNM(aLat, aLon, bLat, bLon float64) float64 {
	const rad = math.Pi / 180
	sLat := math.Sin((bLat - aLat) * rad / 2)
	sLon := math.Sin((bLon - aLon) * rad / 2)
	h := sLat*sLat + math.Cos(aLat*rad)*math.Cos(bLat*rad)*sLon*sLon
	return 2 * 3440.065 * math.Asin(math.Min(1, math.Sqrt(h)))
}

// reachable reports whether b can be reached at maxKn from a's position, held at time at.
func reachable(a *Point, at time.Time, b *Point) bool {
	return distanceNM(a.Lat, a.Lon, b.Lat, b.Lon) <= maxKn*b.Time.Sub(at).Hours()
}

// Check sets the flags of one vessel's points, which must be in time order.
func Check(pts []Point) {
	var good []*Point    // the latest accepted points (at most settle)
	var pending []*Point // consecutive jumped points that agree with each other
	var still []*Point   // consecutive points at the same position with SOG > frozenKn
	for i := range pts {
		p := &pts[i]
		p.Flags = 0
		if !validPosition(p.Lat, p.Lon) {
			p.Flags |= FlagInvalid
		}
		if p.Time.After(p.Received.Add(clockAhead)) {
			p.Flags |= FlagClock
		}
		if p.Flags != 0 {
			continue
		}

		// A GPS that hangs repeats an old fix: the last good position is as old as its first report.
		var lastAt time.Time
		if len(good) > 0 {
			last := good[len(good)-1]
			lastAt = last.Time
			if len(still) > 0 && still[0].Lat == last.Lat && still[0].Lon == last.Lon {
				lastAt = still[0].Time
			}
		}
		if len(still) > 0 && (still[0].Lat != p.Lat || still[0].Lon != p.Lon) {
			still = nil
		}
		if p.SOG != nil && *p.SOG > frozenKn {
			still = append(still, p)
		} else {
			still = nil
		}

		switch {
		case len(good) == 0 || reachable(good[len(good)-1], lastAt, p):
			good = append(good, p)
			if len(good) > settle {
				good = good[1:]
			}
			pending = nil
		default:
			p.Flags |= FlagJump
			if len(pending) > 0 && !reachable(pending[len(pending)-1], pending[len(pending)-1].Time, p) {
				pending = nil
			}
			pending = append(pending, p)
			if len(pending) == settle {
				if len(good) < settle { // the points jumped away from were the odd ones out
					for _, g := range good {
						g.Flags |= FlagJump
					}
				}
				for _, q := range pending {
					q.Flags &^= FlagJump
				}
				good, pending = pending, nil
			}
		}

		if len(still) == frozenPoints {
			for _, q := range still[1:] { // the first one is where the vessel really was
				q.Flags |= FlagFrozen
			}
		} else if len(still) > frozenPoints {
			p.Flags |= FlagFrozen
		}
	}
}

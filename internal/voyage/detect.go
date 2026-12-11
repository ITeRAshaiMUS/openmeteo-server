package voyage

import (
	"cmp"
	"slices"
	"time"

	"openmeteo-server/internal/geo"
)

const (
	StopKn        = 1.0              // slower than this is stopped
	StopMin       = 15 * time.Minute // stopped this long in a zone = arrived
	UnknownMin    = 2 * time.Hour    // stopped this long outside every zone = an unknown stop
	MinStopPoints = 3                // fewer points prove nothing
	MaxSilence    = 30 * time.Minute // a longer silence between two points breaks a stop
	BreakPoints   = 2                // this many fast points in a row break a stop (SOG noise does not)
	StopRadiusKm  = 0.5              // GPS jitter and swinging at anchor stay within this

	LeaveKn      = 3.0            // faster than this outside the zone is leaving...
	LeavePoints  = 3              // ...once it lasts this many points (a GPS jump does not)
	UnknownKm    = 1.0            // an unknown stop has no outline: a circle this big stands in
	MovedKm      = 2.0            // a new stop this far from the call ends it, however slowly it got there
	MergeKm      = 25.0           // an anchorage and a port this close in distance...
	MergeWithin  = 12 * time.Hour // ...and time are one call
	SameMergeGap = time.Hour      // back at the same port this soon = never left

	speedSpan = 5 * time.Minute // a missing SOG is derived over this long: GPS jitter is not speed
)

// noZone is the zone index of a point outside every zone.
const noZone = -1

// Detect turns one vessel's good points (in time order) into its port calls. A silence says
// nothing: it is neither a stop nor a departure.
func Detect(pts []Point, zones []Zone) []Call {
	zones = byPriority(zones)
	d := detector{pts: pts, zones: zones, zoneAt: make([]int, len(pts)), callZone: noZone}
	for i := range pts {
		d.zoneAt[i] = findZone(zones, pts[i].Lat, pts[i].Lon)
		d.step(i)
	}
	return merge(d.calls)
}

// byPriority sorts the zones so that the first one containing a point is the point's zone: ports
// before anchorages, then small before large.
func byPriority(zones []Zone) []Zone {
	zones = slices.Clone(zones)
	slices.SortFunc(zones, func(a, b Zone) int {
		rank := func(z Zone) int {
			if z.Kind == KindPort {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.AreaKm2, b.AreaKm2), cmp.Compare(a.Key, b.Key))
	})
	return zones
}

func findZone(zones []Zone, lat, lon float64) int {
	for i := range zones {
		z := &zones[i]
		if lat >= z.Box[1] && lat <= z.Box[3] && geo.ContainsWrapped(z.Ring, z.Box, geo.XY{lon, lat}) {
			return i
		}
	}
	return noZone
}

type detector struct {
	pts    []Point
	zones  []Zone
	zoneAt []int // zone index per point

	calls    []Call
	open     bool // the last call has not ended
	callZone int  // its zone (noZone = unknown stop)

	// The stop in progress: points runStart..i, empty when runCount is nil.
	runStart int
	runCount map[int]int // points per zone
	fast     int         // fast points in a row at its end

	// While a call is open: the uninterrupted points outside its zone up to now.
	outStart int // the first one; -1 = the last point was inside
	leaving  int // how many points in a row were outside and fast
}

// step feeds point i.
func (d *detector) step(i int) {
	p := d.pts[i]
	kn, known := d.speed(i)

	if d.open {
		if d.outside(i) {
			if d.outStart < 0 {
				d.outStart = i
			}
			if known && kn > LeaveKn {
				d.leaving++
			} else {
				d.leaving = 0
			}
			if d.leaving == LeavePoints {
				d.end(d.outStart)
			}
		} else {
			d.outStart, d.leaving = -1, 0
		}
	}

	if !known {
		return
	}
	if kn >= StopKn {
		d.fast++
		if d.runCount != nil && (d.fast >= BreakPoints || !d.continuesRun(i)) {
			d.runCount = nil
		}
		return
	}
	d.fast = 0
	if d.runCount != nil && !d.continuesRun(i) {
		d.runCount = nil
	}
	if d.runCount == nil {
		d.runStart, d.runCount = i, map[int]int{}
	}
	d.runCount[d.zoneAt[i]]++
	if i-d.runStart+1 < MinStopPoints || p.Time.Sub(d.pts[d.runStart].Time) < StopMin {
		return
	}
	zone := d.runZone()
	if d.open && !d.elsewhere(zone) { // still lying at the call, maybe a little outside its outline
		if d.outStart >= 0 {
			d.outStart = i
		}
		return
	}
	if zone == noZone && p.Time.Sub(d.pts[d.runStart].Time) < UnknownMin {
		return
	}
	if d.open {
		leave := d.runStart
		if d.outStart >= 0 && d.outStart < leave {
			leave = d.outStart
		}
		d.end(leave)
	}
	d.begin(zone)
}

// speed is the speed at point i in knots, and whether it is known.
func (d *detector) speed(i int) (float64, bool) {
	if s := d.pts[i].SOG; s != nil {
		return *s, true
	}
	return derivedSpeed(d.pts, i)
}

// derivedSpeed is the speed made good up to point i, over the last speedSpan or a little more.
func derivedSpeed(pts []Point, i int) (float64, bool) {
	j := i
	for j > 0 && pts[i].Time.Sub(pts[j].Time) < speedSpan {
		j--
	}
	h := pts[i].Time.Sub(pts[j].Time).Hours()
	if h <= 0 {
		return 0, false
	}
	return pointNM(pts[j], pts[i]) / h, true
}

// continuesRun reports whether stopped point i belongs to the stop in progress.
func (d *detector) continuesRun(i int) bool {
	if d.pts[i].Time.Sub(d.pts[i-1].Time) > MaxSilence {
		return false
	}
	// A vessel at anchor in a large zone may drift further than the radius.
	return d.zoneAt[i] != noZone && d.zoneAt[i] == d.zoneAt[i-1] ||
		pointKm(d.pts[d.runStart], d.pts[i]) <= StopRadiusKm
}

// runZone is where most points of the stop are; a low zone index has priority on a tie.
func (d *detector) runZone() int {
	best, most := noZone, d.runCount[noZone]
	for z, n := range d.runCount {
		if z != noZone && (n > most || n == most && (best == noZone || z < best)) {
			best, most = z, n
		}
	}
	return best
}

// outside reports whether point i is outside the open call's zone.
func (d *detector) outside(i int) bool {
	if d.callZone != noZone {
		return d.zoneAt[i] != d.callZone
	}
	c := d.calls[len(d.calls)-1]
	return geo.HaversineKm(c.Lat, c.Lon, d.pts[i].Lat, d.pts[i].Lon) > UnknownKm
}

// elsewhere reports whether the stop in progress, in zone, is another place than the open call:
// this catches a vessel that never got up to speed in between, or did so during a silence.
func (d *detector) elsewhere(zone int) bool {
	if zone != noZone && zone == d.callZone {
		return false
	}
	c, p := d.calls[len(d.calls)-1], d.pts[d.runStart]
	km := geo.HaversineKm(c.Lat, c.Lon, p.Lat, p.Lon)
	return km > MovedKm || zone != noZone && km > StopRadiusKm
}

// end closes the open call; the vessel left at point i.
func (d *detector) end(i int) {
	t := d.pts[i].Time
	d.calls[len(d.calls)-1].Departed = &t
	d.open, d.outStart, d.leaving = false, -1, 0
}

// begin opens a call for the stop in progress.
func (d *detector) begin(zone int) {
	first := d.pts[d.runStart]
	c := Call{Kind: KindUnknown, Lat: first.Lat, Lon: first.Lon, Entered: first.Time, Arrived: first.Time}
	if zone != noZone {
		z := d.zones[zone]
		c.Kind, c.PortKey, c.PortName = z.Kind, z.Key, z.Name
		for i := d.runStart; i >= 0 && d.zoneAt[i] == zone; i-- {
			if n := len(d.calls); n > 0 && d.pts[i].Time.Before(*d.calls[n-1].Departed) {
				break
			}
			c.Entered = d.pts[i].Time
		}
	}
	at := first.Time
	switch c.Kind {
	case KindPort:
		c.Berthed = &at
	case KindAnchorage:
		c.Anchored = &at
	}
	d.calls = append(d.calls, c)
	d.open, d.callZone, d.outStart, d.leaving = true, zone, -1, 0
}

// merge joins calls that are one visit: waiting at an anchorage and then berthing next to it, or
// leaving a port and turning back. Not a port and then an anchorage: that may be a loaded barge.
func merge(calls []Call) []Call {
	var out []Call
	for _, c := range calls {
		if n := len(out); n > 0 && sameVisit(out[n-1], c) {
			out[n-1] = join(out[n-1], c)
		} else {
			out = append(out, c)
		}
	}
	return out
}

func sameVisit(a, b Call) bool {
	away := b.Arrived.Sub(*a.Departed)
	if a.PortKey != "" && a.PortKey == b.PortKey {
		return away < SameMergeGap
	}
	waited := a.Kind == KindAnchorage && b.Kind == KindPort
	return waited && away <= MergeWithin && geo.HaversineKm(a.Lat, a.Lon, b.Lat, b.Lon) <= MergeKm
}

func join(a, b Call) Call {
	c := a
	if a.Kind == KindAnchorage && b.Kind == KindPort {
		c = b
	}
	c.Entered, c.Arrived, c.Departed = a.Entered, a.Arrived, b.Departed
	c.Anchored, c.Berthed = cmp.Or(a.Anchored, b.Anchored), cmp.Or(a.Berthed, b.Berthed)
	return c
}

func pointKm(a, b Point) float64 { return geo.HaversineKm(a.Lat, a.Lon, b.Lat, b.Lon) }
func pointNM(a, b Point) float64 { return pointKm(a, b) / geo.KmPerNm }

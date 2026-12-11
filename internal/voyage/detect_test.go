package voyage

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"openmeteo-server/internal/geo"
)

var day0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// testTrack builds a track, one point a minute.
type testTrack struct {
	now      time.Time
	lat, lon float64
	noSOG    bool
	pts      []Point
}

func track(lat, lon float64) *testTrack { return &testTrack{now: day0, lat: lat, lon: lon} }

func (r *testTrack) add(lat, lon, sog float64) *testTrack {
	p := Point{Time: r.now, Lat: lat, Lon: lon, SOG: &sog}
	if r.noSOG {
		p.SOG = nil
	}
	r.pts = append(r.pts, p)
	r.now = r.now.Add(time.Minute)
	return r
}

// stay adds n stopped points where the vessel is.
func (r *testTrack) stay(n int) *testTrack {
	for range n {
		r.add(r.lat, r.lon, 0.2)
	}
	return r
}

// sail goes straight to a place at kn knots.
func (r *testTrack) sail(lat, lon, kn float64) *testTrack {
	nm := geo.NmXY(geo.XY{r.lon, r.lat}, geo.XY{lon, lat})
	steps := max(int(nm/kn*60), 1)
	fromLat, fromLon := r.lat, r.lon
	for i := 1; i <= steps; i++ {
		f := float64(i) / float64(steps)
		r.add(fromLat+(lat-fromLat)*f, fromLon+(lon-fromLon)*f, kn)
	}
	r.lat, r.lon = lat, lon
	return r
}

func (r *testTrack) silence(d time.Duration) *testTrack { r.now = r.now.Add(d); return r }

func circle(kind, key string, lat, lon, km float64) Zone {
	ring := geo.FenceRing(geo.Shape{Kind: "circle", Points: []geo.LatLon{{lat, lon}}, RadiusKm: &km})
	return Zone{Key: key, Name: strings.ToUpper(key), Kind: kind, Lat: lat, Lon: lon, AreaKm2: geo.RingAreaKm2(ring), Ring: ring, Box: geo.BBox(ring)}
}

// 0.1° is about 11 km.
var (
	portA     = circle(KindPort, "a", 0, 110, 0.6)
	portB     = circle(KindPort, "b", 0, 110.5, 0.6)
	portC     = circle(KindPort, "c", 0.5, 110, 0.6)
	ancB      = circle(KindAnchorage, "ancb", 0, 110.4, 2)
	testZones = []Zone{ancB, portA, portB, portC}
)

func minuteOf(t time.Time) int { return int(t.Sub(day0).Minutes()) }

// show is "a[entered arrived-departed]", in minutes since day0.
func showCalls(calls []Call) string {
	var out []string
	for _, c := range calls {
		key, left := c.PortKey, ""
		if c.Kind == KindUnknown {
			key = "?" + c.PortKey
		}
		if c.Departed != nil {
			left = fmt.Sprint(minuteOf(*c.Departed))
		}
		out = append(out, fmt.Sprintf("%s[%d %d-%s]", key, minuteOf(c.Entered), minuteOf(c.Arrived), left))
	}
	return strings.Join(out, " ")
}

func TestDetect(t *testing.T) {
	// 0.03° off a port is 3.3 km: outside its zone.
	for _, c := range []struct {
		name  string
		track *testTrack
		want  string
	}{
		{"nothing", track(0, 110), ""},
		{"already berthed", track(0, 110).stay(20), "a[0 0-]"},
		{"14 minutes", track(0, 110).stay(15).sail(0, 110.1, 12), ""},
		{"15 minutes", track(0, 110).stay(16).sail(0, 110.1, 12), "a[0 0-17]"},
		{"two points", track(0, 110).stay(1).silence(19*time.Minute).stay(1).sail(0, 110.1, 12), ""},
		{"arrive, berth, leave", track(0, 109.9).sail(0, 110, 12).stay(60).sail(0, 110.1, 12), "a[28 30-91]"},
		{"through the zone at speed", track(0, 109.9).sail(0, 110.1, 12), ""},
		{"through the zone slowly", track(0, 109.97).sail(0, 110.03, 1.5), ""},
		{"one jump", track(0, 110).stay(30).add(0, 110.03, 20).stay(30), "a[0 0-]"},
		{"three jumps, stopped", track(0, 110).stay(30).add(0, 110.03, 0).add(0, 110.03, 0).add(0, 110.03, 0).stay(30), "a[0 0-]"},
		{"two fast jumps", track(0, 110).stay(30).add(0, 110.03, 20).add(0, 110.03, 20).stay(30), "a[0 0-]"},
		// Three fast points is leaving; being back this soon is the same call.
		{"three fast jumps", track(0, 110).stay(30).add(0, 110.03, 20).add(0, 110.03, 20).add(0, 110.03, 20).stay(30), "a[0 0-]"},
		{"fast inside the zone", track(0, 110).stay(30).sail(0, 110.004, 4).stay(30), "a[0 0-]"},
		{"silence, same place", track(0, 110).stay(30).silence(30 * time.Hour).stay(30), "a[0 0-]"},
		{"silence is not a stop", track(0, 110).stay(2).silence(30 * time.Hour).stay(2), ""},
		{"silence, berthed elsewhere", track(0, 110).stay(30).silence(10*time.Hour).sail(0, 110.5, 1e5).stay(30), "a[0 0-630] b[630 631-]"},
		{"silence, then sailing far away", track(0, 110).stay(30).silence(10*time.Hour).sail(0.25, 110.2, 1e5).sail(0.3, 110.2, 10), "a[0 0-630]"},
		{"anchorage, then the port", track(0, 110.4).stay(120).sail(0, 110.5, 6).stay(60), "b[0 0-]"},
		{"port, then its anchorage", track(0, 110.5).stay(120).sail(0, 110.4, 6).stay(60).sail(0.2, 110.4, 10), "b[0 0-123] ancb[169 180-246]"},
		{"anchorage, then the port 13 h later", track(0, 110.4).stay(60).sail(0.1, 110.4, 6).silence(13*time.Hour).sail(0, 110.5, 6).stay(60), "ancb[0 0-70] b[980 984-]"},
		{"anchorage, far port", track(0, 110.4).stay(60).sail(0, 110, 10).stay(60), "ancb[0 0-66] a[202 204-]"},
		{"anchorage, port, same port", track(0, 110.4).stay(60).sail(0, 110.5, 6).stay(60).sail(0, 110.55, 10).sail(0, 110.5, 10).stay(60), "b[0 0-]"},
		{"unknown stop", track(0.2, 110.2).stay(121).sail(0.2, 110.3, 10), "?[0 0-124]"},
		{"unknown stop, too short", track(0.2, 110.2).stay(120).sail(0.2, 110.3, 10), ""},
		{"quickly back", track(0, 110).stay(30).sail(0, 110.05, 10).sail(0, 110, 10).stay(30), "a[0 0-]"},
		{"slowly back", track(0, 110).stay(30).sail(0, 110.1, 10).sail(0, 110, 10).stay(30), "a[0 0-31] a[100 102-]"},
		{"drifts to the next port", track(0, 110).stay(60).sail(0, 110.5, 2.5).stay(60), "a[0 0-67] b[772 780-]"},
		// Departure is when it sails, not when it first drifted out of the outline.
		{"drifts just outside, sails days later", track(0, 110).stay(60).sail(0, 110.01, 2).stay(5000).sail(0, 110.2, 10), "a[0 0-5077]"},
		{"drifts just outside", track(0, 110).stay(60).sail(0, 110.01, 1.5).stay(200), "a[0 0-]"},
	} {
		got := showCalls(Detect(c.track.pts, testZones))
		if got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestDetectTimes(t *testing.T) {
	// Waits at the anchorage, then berths.
	calls := Detect(track(0, 110.4).stay(120).sail(0, 110.5, 6).stay(60).sail(0, 110.6, 10).pts, testZones)
	if len(calls) != 1 {
		t.Fatal(showCalls(calls))
	}
	c := calls[0]
	if c.Kind != KindPort || c.PortKey != "b" || c.PortName != "B" || c.Lon != 110.5 ||
		!c.Arrived.Equal(*c.Anchored) || minuteOf(*c.Berthed) != 180 || c.Departed == nil {
		t.Errorf("%+v", c)
	}
	// On its own, only the stop's own kind is set.
	for _, x := range []struct {
		lat, lon         float64
		kind             string
		anchored, berths bool
	}{{0, 110.4, KindAnchorage, true, false}, {0, 110, KindPort, false, true}, {0.2, 110.2, KindUnknown, false, false}} {
		c := Detect(track(x.lat, x.lon).stay(130).pts, testZones)[0]
		if c.Kind != x.kind || (c.Anchored != nil) != x.anchored || (c.Berthed != nil) != x.berths {
			t.Errorf("%+v", c)
		}
	}
}

func TestDetectTwoAnchorages(t *testing.T) {
	other := circle(KindAnchorage, "anc2", 0, 110.45, 1)
	if got := showCalls(Detect(track(0, 110.4).stay(60).sail(0, 110.45, 10).stay(60).pts, []Zone{ancB, other})); !strings.HasPrefix(got, "ancb[0 0-") || !strings.Contains(got, " anc2[") {
		t.Error(got)
	}
}

func TestDetectOverlap(t *testing.T) {
	big := circle(KindPort, "big", 0, 110, 5)
	small := circle(KindPort, "small", 0, 110, 1)
	anc := circle(KindAnchorage, "anc", 0, 110, 0.5)
	twin := circle(KindPort, "twin", 0, 110, 1)
	for _, c := range []struct {
		zones []Zone
		want  string
	}{
		{[]Zone{anc, big, small}, "small"}, // port before anchorage, then the smallest
		{[]Zone{anc, big}, "big"},
		{[]Zone{twin, small}, "small"}, // then by key
	} {
		if got := Detect(track(0, 110).stay(20).pts, c.zones); len(got) != 1 || got[0].PortKey != c.want {
			t.Errorf("%s, want %s", showCalls(got), c.want)
		}
	}
}

func TestDetectJitterAtTheEdge(t *testing.T) {
	// 0.6 km is 0.0054°: every third point resolves to outside.
	r := track(0, 110)
	for i := range 300 {
		lon := 110.0053
		if i%3 == 2 {
			lon = 110.0056
		}
		r.add(0, lon, 0.3)
	}
	if got := showCalls(Detect(r.pts, testZones)); got != "a[0 0-]" {
		t.Error(got)
	}
	// Mostly outside it is not a call there.
	r = track(0, 110)
	for i := range 60 {
		lon := 110.0056
		if i%3 == 2 {
			lon = 110.0053
		}
		r.add(0, lon, 0.3)
	}
	if got := showCalls(Detect(r.pts, testZones)); got != "" {
		t.Error(got)
	}
}

func TestDetectWithoutSOG(t *testing.T) {
	r := track(0, 109.9)
	r.noSOG = true
	if got := showCalls(Detect(r.sail(0, 110, 12).stay(60).sail(0, 110.1, 12).pts, testZones)); got != "a[28 34-91]" { // derived over 5 minutes, so it stops a little late
		t.Error(got)
	}
}

// Noise in a berthed vessel's speed must not put off its arrival.
func TestDetectNoise(t *testing.T) {
	r := track(0, 110)
	for i := range 60 {
		kn := 0.2
		if i%5 == 4 {
			kn = 1.1
		}
		r.add(0, 110, kn)
	}
	if got := showCalls(Detect(r.pts, testZones)); got != "a[0 0-]" {
		t.Errorf("sog: %s", got)
	}
	r = track(0, 110)
	r.noSOG = true
	for i := range 60 {
		r.add(0, 110+float64(i%2)*0.0005, 0) // 56 m to and fro
	}
	if got := showCalls(Detect(r.pts, testZones)); got != "a[0 1-]" && got != "a[0 2-]" {
		t.Errorf("no sog: %s", got)
	}
}

func TestDetectSwingingAtAnchor(t *testing.T) {
	// Drifts 1.5 km through the 2 km anchorage at 0.5 kn: one stop.
	calls := Detect(track(0, 110.395).sail(0, 110.409, 0.5).pts, testZones)
	if got := showCalls(calls); got != "ancb[0 0-]" {
		t.Error(got)
	}
}

// What was detected must not depend on where detection starts, as long as that is a call.
func TestDetectFromACall(t *testing.T) {
	for _, noSOG := range []bool{false, true} {
		r := track(0, 109.9)
		r.noSOG = noSOG
		r.sail(0, 110, 12).stay(60).sail(0.2, 110.2, 10).stay(200).sail(0, 110.4, 11).stay(90).
			sail(0, 110.5, 5).stay(600).sail(0, 110, 12).stay(30).sail(0.5, 110, 12).stay(100)
		all := Detect(r.pts, testZones)
		if len(all) != 5 {
			t.Fatal(showCalls(all))
		}
		for i, c := range all {
			if got, want := showCalls(detectFrom(r.pts, c.Entered, testZones)), showCalls(all[i:]); got != want {
				t.Errorf("from call %d: %s, want %s", i, got, want)
			}
		}
	}
}

func TestMatch(t *testing.T) {
	h := func(n int) time.Time { return day0.Add(time.Duration(n) * time.Hour) }
	call := func(id int64, from, to int) Call {
		c := Call{ID: id, Entered: h(from), Arrived: h(from)}
		if to > 0 {
			d := h(to)
			c.Departed = &d
		}
		return c
	}
	calls := []Call{call(0, 1, 6), call(0, 10, 20), call(0, 30, 0)}
	gone := match([]Call{call(1, 0, 5), call(2, 10, 12), call(3, 12, 20), call(4, 31, 0)}, calls)
	if fmt.Sprint(calls[0].ID, calls[1].ID, calls[2].ID, gone) != "1 3 4 [2]" {
		t.Error(calls[0].ID, calls[1].ID, calls[2].ID, gone)
	}
}

func BenchmarkDetect(b *testing.B) {
	var many []Zone
	for i := range 171 {
		many = append(many, circle(KindPort, fmt.Sprint(i), float64(i%10)-5, 95+float64(i)/5, 2))
	}
	r := track(0, 110)
	for len(r.pts) < 1_000_000 {
		r.sail(0, 111, 10).stay(2000).sail(0, 110, 10).stay(2000)
	}
	for b.Loop() {
		Detect(r.pts, many)
	}
}

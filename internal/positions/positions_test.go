package positions

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func f(v float64) *float64 { return &v }

// track is n points one minute apart, sailing east at 10 kn near the equator.
func track(n int) []Point {
	pts := make([]Point, n)
	for i := range pts {
		at := t0.Add(time.Duration(i) * time.Minute)
		pts[i] = Point{Time: at, Received: at.Add(5 * time.Second), Lat: -1, Lon: 120 + float64(i)*10/3600, SOG: f(10)}
	}
	return pts
}

func flags(pts []Point) []int16 {
	Check(pts)
	out := make([]int16, len(pts))
	for i, p := range pts {
		out[i] = p.Flags
	}
	return out
}

// want checks that exactly the points in flagged carry flag and the others carry none.
func want(t *testing.T, got []int16, flag int16, flagged ...int) {
	t.Helper()
	exp := make([]int16, len(got))
	for _, i := range flagged {
		exp[i] = flag
	}
	for i := range got {
		if got[i] != exp[i] {
			t.Fatalf("flags = %v, want %v", got, exp)
		}
	}
}

func TestCheckGoodTrack(t *testing.T) {
	want(t, flags(track(20)), 0)
	want(t, flags(nil), 0)
}

func TestCheckInvalid(t *testing.T) {
	pts := track(6)
	pts[1].Lat, pts[1].Lon = 0, 0
	pts[3].Lat = 91
	pts[4].Lon = -181
	want(t, flags(pts), FlagInvalid, 1, 3, 4)
}

func TestCheckClock(t *testing.T) {
	pts := track(5)
	pts[2].Received = pts[2].Time.Add(-6 * time.Minute)
	pts[3].Received = pts[3].Time.Add(4 * time.Hour) // late data is not an error
	want(t, flags(pts), FlagClock, 2)
}

func TestCheckJump(t *testing.T) {
	// One or two wrong fixes: only they are flagged.
	pts := track(10)
	pts[5].Lat = -3
	want(t, flags(pts), FlagJump, 5)
	pts = track(10)
	pts[5].Lat, pts[6].Lat = -3, -3
	want(t, flags(pts), FlagJump, 5, 6)

	// A wrong first fix does not condemn the track after it.
	pts = track(10)
	pts[0].Lat = -3
	want(t, flags(pts), FlagJump, 0)

	// Three agreeing points elsewhere: the new position is accepted.
	pts = track(10)
	for i := 5; i < 10; i++ {
		pts[i].Lat = -3
	}
	want(t, flags(pts), 0)

	// Far away after a long gap is reachable.
	pts = track(2)
	pts[1].Time = t0.Add(24 * time.Hour)
	pts[1].Received = pts[1].Time
	pts[1].Lat = -3
	want(t, flags(pts), 0)
}

func TestCheckFrozen(t *testing.T) {
	stuck := func(n int, sog float64) []Point {
		pts := track(n)
		for i := range pts {
			pts[i].Lon, pts[i].SOG = 120, f(sog)
		}
		return pts
	}
	want(t, flags(stuck(4, 8)), 0)
	want(t, flags(stuck(7, 8)), FlagFrozen, 1, 2, 3, 4, 5, 6)
	want(t, flags(stuck(10, 0.1)), 0) // berthed
	pts := stuck(10, 8)
	pts[4].SOG = nil
	want(t, flags(pts), FlagFrozen, 6, 7, 8, 9)

	// The GPS hangs for 10 minutes, then shows where the vessel got to meanwhile: not a jump.
	pts = track(15)
	for i := 1; i < 10; i++ {
		pts[i].Lon = pts[0].Lon
	}
	want(t, flags(pts), FlagFrozen, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	// Faster than that is still one.
	pts = track(15)
	for i := 1; i < 10; i++ {
		pts[i].Lon = pts[0].Lon
	}
	pts[10].Lat = -3
	Check(pts)
	if pts[10].Flags != FlagJump || pts[11].Flags != 0 {
		t.Fatalf("flags after the hang: %d %d", pts[10].Flags, pts[11].Flags)
	}
}

func TestCheckClearsOldFlags(t *testing.T) {
	pts := track(3)
	pts[1].Flags = FlagJump
	want(t, flags(pts), 0)
}

func TestParse(t *testing.T) {
	p, err := parseGPS(t0, []byte(`{"speed":7.5,"longitude":121.5,"altitude":null,"latitude":-1.9,"heading":142.9,"createdAt":"2026-12-01T00:00:04.595Z"}`), t0.Add(time.Hour))
	if err != nil || p.Lat != -1.9 || p.Lon != 121.5 || *p.SOG != 7.5 || *p.Heading != 142.9 || !p.Received.Equal(t0.Add(4595*time.Millisecond)) {
		t.Fatalf("%+v %v", p, err)
	}
	p, err = parseGPS(t0, []byte(`{"latitude":1,"longitude":2,"speed":null}`), t0.Add(time.Hour))
	if err != nil || p.SOG != nil || p.Heading != nil || !p.Received.Equal(t0.Add(time.Hour)) {
		t.Fatalf("%+v %v", p, err)
	}
	for _, bad := range []string{`{"speed":0}`, `{"latitude":"1","longitude":2}`, `{"latitude":null,"longitude":2}`, `[1]`, `5`} {
		if _, err := parseGPS(t0, []byte(bad), t0); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if v := parseRPM([]byte(`{"port":{"rpm":900},"starboard":{"rpm":950},"center":{"rpm":null},"totalRpm":1850}`)); v == nil || *v != 950 {
		t.Errorf("rpm = %v", v)
	}
	if v := parseRPM([]byte(`{"rpm":900}`)); v != nil {
		t.Errorf("rpm = %v", *v)
	}
	if v := parseFuelRate([]byte(`{"portIn":{"volumeFlowrate":50},"starboardIn":{"volumeFlowrate":40},"portOut":{"volumeFlowrate":10},"totalFuelCons":1}`)); v == nil || *v != 80 {
		t.Errorf("fuel = %v", v)
	}
	if v := parseFuelRate([]byte(`{"portIn":{"volumeFlowrate":null}}`)); v != nil {
		t.Errorf("fuel = %v", *v)
	}
}

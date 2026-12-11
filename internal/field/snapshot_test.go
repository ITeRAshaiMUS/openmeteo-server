package field

import (
	"testing"
	"time"
)

func TestSnapshotOf(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 30, 0, 0, time.UTC)
	start := now.Truncate(24 * time.Hour)
	s := &Series{Start: float64(start.Unix())}
	for h := range 48 {
		mag, dir := float64(h), float64(h*10%360)
		s.Mag, s.Dir = append(s.Mag, &mag), append(s.Dir, &dir)
	}
	s.Mag[10] = nil
	o := newOutMap()
	o.set(Point{-2, 121.5}, s)
	o.set(Point{-2, 122}, nil) // outside coverage
	o.set(Point{51, 0}, s)     // outside the area
	r := snapshotOf(o, now)
	// 07:00 to 15:00 without 10:00.
	if len(r.ts) != 8 || !r.ts[0].Equal(start.Add(7*time.Hour)) || !r.ts[7].Equal(start.Add(15*time.Hour)) {
		t.Fatalf("hours %v", r.ts)
	}
	if r.lat[0] != -2 || r.lon[0] != 121.5 || r.mag[0] != 7 || *r.dir[0] != 70 {
		t.Fatalf("%+v", r)
	}
}

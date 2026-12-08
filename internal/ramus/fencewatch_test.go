package ramus

import (
	"testing"
	"time"
)

// Expected strings from the fenceWatch.ts expressions under node.
func TestFenceWatchText(t *testing.T) {
	for _, c := range []struct {
		ms   int64
		tz   int
		want string
	}{
		{1733200500123, 7, "2024-12-03 11:35 (UTC+7)"},
		{1733200500123, 0, "2024-12-03 04:35 (UTC+0)"},
		{1704067199000, 9, "2024-01-01 08:59 (UTC+9)"},
	} {
		if got := fwLocalTime(time.UnixMilli(c.ms), c.tz); got != c.want {
			t.Errorf("fwLocalTime(%d, %d) = %q, want %q", c.ms, c.tz, got, c.want)
		}
	}
	f := func(v float64) *float64 { return &v }
	tm := time.UnixMilli(1733200500123)
	prefix := "Crossed the zone boundary at 2024-12-03 11:35 (UTC+7)"
	for _, c := range []struct {
		speed, heading *float64
		want           string
	}{
		{f(12.345), f(359.5), " · 12.3 kn, heading 360°"},
		{nil, f(-0.5), " · heading 0°"},
		{f(0.04), nil, " · 0 kn"},
		{nil, nil, ""},
	} {
		if got := fwCrossingBody(fwFix{time: tm, speed: c.speed, heading: c.heading}, 7); got != prefix+c.want {
			t.Errorf("body = %q, want %q", got, prefix+c.want)
		}
	}
}

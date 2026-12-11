package sched

import (
	"testing"
	"time"
)

func TestNextDaily(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for now, want := range map[string]string{
		"2026-12-10T19:59:00Z": "2026-12-10T20:00:00Z", // 02:59 in UTC+7
		"2026-12-10T20:00:00Z": "2026-12-11T20:00:00Z", // exactly 03:00: the next day
		"2026-12-31T21:00:00Z": "2027-01-01T20:00:00Z",
	} {
		if got := NextDaily(at(now), 3, 7); !got.Equal(at(want)) {
			t.Errorf("NextDaily(%s) = %s, want %s", now, got.UTC(), want)
		}
	}
}

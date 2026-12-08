package handlers

import (
	"math"
	"testing"
)

func TestLocJSNumber(t *testing.T) {
	cases := map[string]float64{"": 0, "  ": 0, "12.5": 12.5, " -7 ": -7, "+3": 3, "1e2": 100, "0x10": 16, ".5": 0.5, "Infinity": math.Inf(1)}
	for in, want := range cases {
		if got := locJSNumber(in); got != want {
			t.Errorf("%q: got %v want %v", in, got, want)
		}
	}
	for _, in := range []string{"abc", "1_0", "inf", "NaN", "0x", "-0x10", "1,5"} {
		if got := locJSNumber(in); !math.IsNaN(got) {
			t.Errorf("%q: got %v want NaN", in, got)
		}
	}
}

func TestLocNumberAny(t *testing.T) {
	if !math.IsNaN(locNumberAny(nil, false)) || locNumberAny(nil, true) != 0 || locNumberAny(true, true) != 1 || locNumberAny("4", true) != 4 {
		t.Fatal("locNumberAny")
	}
	if locCheckLatLon(91, 0, "a", "b") == nil || locCheckLatLon(0, 0, "a", "b") != nil || locCheckLatLon(0, math.NaN(), "a", "b") == nil {
		t.Fatal("locCheckLatLon")
	}
}

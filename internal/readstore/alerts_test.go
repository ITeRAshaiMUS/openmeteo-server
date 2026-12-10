package readstore

import (
	"strings"
	"testing"
)

func TestPeakSQL(t *testing.T) {
	s := peakSQL("wind_speed_10m", "<=")
	for _, want := range []string{"MIN(w.wind_speed_10m) AS peak", "ORDER BY w.wind_speed_10m ASC", "AND w.wind_speed_10m <= $4", "ORDER BY l.ord"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
	s = peakSQL("precipitation", ">=")
	for _, want := range []string{"MAX(w.precipitation) AS peak", "ORDER BY w.precipitation DESC", "AND w.precipitation >= $4"} {
		if !strings.Contains(s, want) {
			t.Errorf(">= missing %q", want)
		}
	}
	s = peakSQL("thunderstorm", "<=")
	for _, want := range []string{"MAX(w.weather_code) AS peak", "ORDER BY w.weather_code ASC", "AND w.weather_code >= 95"} {
		if !strings.Contains(s, want) {
			t.Errorf("storm missing %q", want)
		}
	}
	if strings.Contains(s, "$4") {
		t.Errorf("storm uses the threshold")
	}
}

func TestCheckPeakQuery(t *testing.T) {
	for _, q := range []PeakQuery{{Metric: "thunderstorm", Op: "<="}, {Metric: "temperature_2m", Op: ">="}} {
		if err := CheckPeakQuery(q); err != nil {
			t.Errorf("%+v: %v", q, err)
		}
	}
	for _, q := range []PeakQuery{{Metric: "weather_code", Op: ">="}, {Metric: "x; DROP TABLE y", Op: ">="},
		{Metric: "temperature_2m", Op: "<"}, {Metric: "temperature_2m", Op: ""}} {
		if err := CheckPeakQuery(q); err == nil {
			t.Errorf("%+v accepted", q)
		}
	}
}

func TestArNumber(t *testing.T) {
	if arNumber(nil) != nil || arNumber("x") != nil {
		t.Fatal("nil / unknown")
	}
	if v := arNumber(float32(0.1)); v == nil || *v != 0.1 {
		t.Fatalf("float32 %v", v)
	}
	if v := arNumber(int32(7)); v == nil || *v != 7 {
		t.Fatalf("int32 %v", v)
	}
}

package notify

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/readstore"
)

// testdata/ts_gold.json was produced under node from the original notifications.ts (describeRule) and
// the same expressions it uses for times (toLocaleString en-GB) and numbers (scratchpad notifgold/gold.mts).
type goldFile struct {
	When []struct {
		T  int64  `json:"t"`
		TZ string `json:"tz"`
		S  string `json:"s"`
	} `json:"when"`
	Values []struct {
		V    float64 `json:"v"`
		U    string  `json:"u"`
		S    string  `json:"s"`
		Str  string  `json:"str"`
		Fix1 string  `json:"fix1"`
	} `json:"values"`
	Rules []struct {
		Scope     string  `json:"scope"`
		Metric    string  `json:"metric"`
		Op        string  `json:"op"`
		Threshold float64 `json:"threshold"`
		S         string  `json:"s"`
	} `json:"rules"`
}

func loadGold(t *testing.T) goldFile {
	raw, err := os.ReadFile("testdata/ts_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g goldFile
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestWeekdayTimeGolden(t *testing.T) {
	g := loadGold(t)
	for _, w := range g.When {
		loc, err := loadZone(w.TZ)
		if err != nil {
			t.Fatalf("%s: %v", w.TZ, err)
		}
		if got := WeekdayTime(time.UnixMilli(w.T), loc); got != w.S {
			t.Errorf("%d %s: %q, want %q", w.T, w.TZ, got, w.S)
		}
	}
	if _, err := loadZone("Not/AZone"); err == nil || !strings.Contains(err.Error(), "Invalid time zone") {
		t.Errorf("bad zone: %v", err)
	}
}

func TestValuesGolden(t *testing.T) {
	g := loadGold(t)
	for _, v := range g.Values {
		if got := fmtValue(v.V, v.U); got != v.S {
			t.Errorf("fmtValue(%v, %q) = %q, want %q", v.V, v.U, got, v.S)
		}
		if got := jsNum(round1(v.V)); got != v.Str {
			t.Errorf("round1(%v) = %q, want %q", v.V, got, v.Str)
		}
		if got := geo.ToFixedString(v.V, 1); got != v.Fix1 {
			t.Errorf("toFixed(%v, 1) = %q, want %q", v.V, got, v.Fix1)
		}
	}
}

func TestDescribeRuleGolden(t *testing.T) {
	g := loadGold(t)
	for _, r := range g.Rules {
		if got := DescribeRule(r.Scope, r.Metric, r.Op, r.Threshold); got != r.S {
			t.Errorf("DescribeRule(%s, %s, %s, %v) = %q, want %q", r.Scope, r.Metric, r.Op, r.Threshold, got, r.S)
		}
	}
}

// The Read API only scans the columns of readstore.PeakMetrics: it must stay the city METRICS.
func TestMetricsMatchPeakMetrics(t *testing.T) {
	for m := range Metrics {
		if err := readstore.CheckPeakQuery(readstore.PeakQuery{Metric: m, Op: ">="}); err != nil {
			t.Errorf("city metric %s: %v", m, err)
		}
	}
	for m := range readstore.PeakMetrics {
		if _, ok := Metrics[m]; !ok {
			t.Errorf("readstore.PeakMetrics has %s, notify.Metrics does not", m)
		}
	}
}

func TestCityPeakQuery(t *testing.T) {
	now := time.Date(2026, 12, 10, 7, 42, 13, 500, time.UTC)
	q := cityPeakQuery(Rule{Metric: "wind_speed_10m", Op: ">=", Threshold: 40, HoursAhead: 24}, []int{3, 1}, now)
	if q.Metric != "wind_speed_10m" || q.Op != ">=" || q.Threshold != 40 || len(q.LocationIDs) != 2 ||
		!q.From.Equal(time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC)) || !q.To.Equal(now.Add(24*time.Hour)) {
		t.Fatalf("query %+v", q)
	}
	// An India-style zone (+05:30) still truncates to the UTC hour, as date_trunc does in a UTC session.
	ist := time.FixedZone("IST", 5*3600+1800)
	if q := cityPeakQuery(Rule{Op: "<="}, nil, now.In(ist)); !q.From.Equal(time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC)) || q.Op != "<=" {
		t.Fatalf("from %v op %s", q.From, q.Op)
	}
}

func TestCityRuleBody(t *testing.T) {
	first := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	peakAt := first.Add(3 * time.Hour)
	peak := 47.26
	when := func(d time.Time) string { return WeekdayTime(d, time.UTC) }
	r := Rule{Scope: "cities", Metric: "wind_speed_10m", Op: ">=", Threshold: 40}
	got := cityRuleBody(r, readstore.WeatherPeak{First: &first, Peak: &peak, PeakTime: &peakAt}, time.UTC)
	if want := "Wind ≥ 40 km/h from " + when(first) + " · peak 47.3 km/h at " + when(peakAt); got != want {
		t.Errorf("body %q, want %q", got, want)
	}
	r = Rule{Scope: "cities", Metric: "temperature_2m", Op: "<=", Threshold: 5}
	if got, want := cityRuleBody(r, readstore.WeatherPeak{First: &first}, time.UTC),
		"Temperature ≤ 5 °C from "+when(first)+" · lowest ? °C"; got != want {
		t.Errorf("body %q, want %q", got, want)
	}
	r = Rule{Scope: "cities", Metric: "thunderstorm", Op: ">="}
	if got := cityRuleBody(r, readstore.WeatherPeak{First: &first, Peak: &peak}, time.UTC); got != "Thunderstorm forecast from "+when(first) {
		t.Errorf("storm body %q", got)
	}
}

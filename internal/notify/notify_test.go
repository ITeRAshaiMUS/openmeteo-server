package notify

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"openmeteo-server/internal/geo"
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

func TestCitySQL(t *testing.T) {
	s := citySQL("wind_speed_10m", "<=")
	for _, want := range []string{"MIN(w.wind_speed_10m) AS peak", "ORDER BY w.wind_speed_10m ASC", "AND w.wind_speed_10m <= $3"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
	s = citySQL("thunderstorm", "<=")
	for _, want := range []string{"MAX(w.weather_code) AS peak", "ORDER BY w.weather_code ASC", "AND w.weather_code >= 95"} {
		if !strings.Contains(s, want) {
			t.Errorf("storm missing %q", want)
		}
	}
}

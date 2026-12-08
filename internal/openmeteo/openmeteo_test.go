package openmeteo

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestBudget(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cur := base
	now = func() time.Time { return cur }
	defer func() { now = time.Now }()
	budget.usage, budget.blockedUntil = nil, time.Time{}

	NoteCalls(100)
	cur = base.Add(30 * time.Second)
	NoteCalls(50)
	if got := CallsLastMinute(); got != 150 {
		t.Fatalf("calls = %d", got)
	}
	if !HasBudget(450, 600) || HasBudget(451, 600) {
		t.Fatal("budget limit wrong")
	}
	cur = base.Add(61 * time.Second)
	if got := CallsLastMinute(); got != 50 {
		t.Fatalf("calls after window = %d", got)
	}
	MarkRateLimited()
	cur = cur.Add(64 * time.Second)
	if HasBudget(1, 600) {
		t.Fatal("should be blocked during cool-down")
	}
	cur = cur.Add(time.Second)
	if !HasBudget(1, 600) {
		t.Fatal("cool-down should be over")
	}
}

func TestRateLimitError(t *testing.T) {
	err := fmt.Errorf("wrap: %w", NewRateLimitError(""))
	if !IsRateLimit(err) || IsRateLimit(errors.New("x")) {
		t.Fatal("IsRateLimit")
	}
	var rl *RateLimitError
	if !errors.As(err, &rl) || rl.Error() != RateLimitMessage {
		t.Fatal("message")
	}
}

func TestFailureReason(t *testing.T) {
	if got := failureReason([]byte(`{"error":true,"reason":"Latitude must be in range"}`)); got != "Latitude must be in range" {
		t.Fatal(got)
	}
	if got := failureReason([]byte(`oops`)); got != "oops" {
		t.Fatal(got)
	}
	if got := failureReason([]byte(`{"x":1}`)); got != `{"x":1}` {
		t.Fatal(got)
	}
	if got := sliceUTF16("ab😀c", 3); got != "ab" {
		t.Fatal(got)
	}
	if got := sliceUTF16("abc", 300); got != "abc" {
		t.Fatal(got)
	}
}

func TestPlaceFrom(t *testing.T) {
	var a map[string]any
	_ = json.Unmarshal([]byte(`{"town":"Bogor","county":"X","country":"Indonesia","region":"Java"}`), &a)
	p := placeFrom("ignored", a)
	if p == nil || p.Name != "Bogor" || *p.Country != "Indonesia" || *p.Admin1 != "Java" {
		t.Fatalf("%+v", p)
	}
	if p := placeFrom("Sea", map[string]any{}); p == nil || p.Name != "Sea" || p.Country != nil {
		t.Fatalf("%+v", p)
	}
	b, _ := json.Marshal(placeFrom("Sea", nil))
	if string(b) != `{"name":"Sea"}` {
		t.Fatal(string(b))
	}
	if placeFrom(nil, nil) != nil || placeFrom("", nil) != nil {
		t.Fatal("expected nil")
	}
}

func TestHourlySeriesDecode(t *testing.T) {
	var h HourlySeries
	_ = json.Unmarshal([]byte(`{"time":[1700000000],"temperature_2m":[null],"weather_code":[3]}`), &h)
	if len(h.Time) != 1 || h.Var("temperature_2m")[0] != nil || *h.Var("weather_code")[0] != 3 || h.Var("precipitation") != nil {
		t.Fatalf("%+v", h)
	}
	if ISOString(time.Unix(1700000000, 0)) != "2023-11-14T22:13:20.000Z" {
		t.Fatal(ISOString(time.Unix(1700000000, 0)))
	}
}

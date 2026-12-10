package datalog

import (
	"encoding/json"
	"testing"
	"time"
)

// Rows travel through the Read API: the decoded page must re-encode byte for byte, keys in order.
func TestRowPageRoundTrip(t *testing.T) {
	v := NewValues()
	v.Set("gps.speed", 12.5)
	v.Set("10", "ten") // not reordered like a JS array index: Values keep insertion order
	v.Set("2", nil)
	v.Set("a.b", true)
	v.Set("weather.weather_code", "Clear")
	v.Set("big", 1e21)
	in := RowPage{
		Columns: []Column{{Key: "gps.speed", Label: "Speed", Unit: "kn", Group: "GPS"}, {Key: "2", Label: "Two"}},
		Rows:    []Row{{Time: "2026-11-20T00:00:00.000Z", EntityID: "a1", Values: v}, {Time: "x", EntityID: "a2", Values: NewValues()}},
		Total:   7,
	}
	want, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out RowPage
	if err := json.Unmarshal(want, &out); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(out)
	if string(got) != string(want) {
		t.Fatalf("round trip:\n got %s\nwant %s", got, want)
	}
	if k := out.Rows[0].Values.Keys(); len(k) != 6 || k[1] != "10" || k[2] != "2" {
		t.Fatalf("keys %v", k)
	}
	if x, ok := out.Rows[0].Values.Get("2"); !ok || x != nil {
		t.Fatalf("null value %v %v", x, ok)
	}
	if err := json.Unmarshal([]byte(`{"a":{"b":1}}`), &out.Rows[0].Values); err == nil {
		t.Fatal("nested object accepted")
	}
}

func TestEntityRoundTrip(t *testing.T) {
	last := JSTime(time.Date(2026, 11, 20, 3, 4, 5, 678e6, time.UTC))
	lat := -6.1
	in := []Entity{{ID: "a1", Name: "KM <Satu>", LastTime: &last, Lat: &lat}, {ID: "a2", Name: "x"}}
	want, _ := json.Marshal(in)
	var out []Entity
	if err := json.Unmarshal(want, &out); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(out)
	if string(got) != string(want) {
		t.Fatalf("round trip:\n got %s\nwant %s", got, want)
	}
}

func TestCityIDs(t *testing.T) {
	ids, err := CityIDs([]string{"1", " 2 ", "x", "1.5", "0x10"})
	if err != nil || len(ids) != 3 || ids[0] != 1 || ids[1] != 2 || ids[2] != 16 {
		t.Fatalf("ids %v %v", ids, err)
	}
	if _, err := CityIDs([]string{"99999999999"}); err == nil || err.Error() != `value "99999999999" is out of range for type integer` {
		t.Fatalf("out of range: %v", err)
	}
}

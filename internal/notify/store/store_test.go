package store

import (
	"encoding/json"
	"testing"
)

func TestSliceUTF16(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 3, "hel"},
		{"hello", 10, "hello"},
		{"héllo", 2, "hé"},
		{"a😀b", 2, "a�"}, // half a surrogate pair
		{"a😀b", 3, "a😀"},
		{"", 5, ""},
	}
	for _, c := range cases {
		if got := SliceUTF16(c.in, c.n); got != c.want {
			t.Errorf("SliceUTF16(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
	if LenUTF16("a😀") != 3 {
		t.Error("LenUTF16")
	}
}

func TestSettingsDefaultsJSON(t *testing.T) {
	b, err := json.Marshal(DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"capCities":true,"capMinSeverity":"Severe","shipAlertMinLevel":"WARNING","shipAlertShips":"all","shipAlertMutedKeys":[]}`
	if string(b) != want {
		t.Fatalf("got %s", b)
	}
}

func TestMergeSettings(t *testing.T) {
	s := mergeSettings([]byte(`{"capCities":false,"shipAlertShips":["citra55"],"shipAlertMutedKeys":["ONAC_OFF"],"legacy":1}`))
	if s.CapCities || s.CapMinSeverity != "Severe" || s.ShipAlertShips.Mode != "list" || !s.ShipAlertShips.Includes("citra55") ||
		len(s.ShipAlertMutedKeys) != 1 {
		t.Fatalf("%+v", s)
	}
	b, _ := json.Marshal(s)
	want := `{"capCities":false,"capMinSeverity":"Severe","shipAlertMinLevel":"WARNING","shipAlertShips":["citra55"],"shipAlertMutedKeys":["ONAC_OFF"],"legacy":1}`
	if string(b) != want {
		t.Fatalf("got %s", b)
	}
	if m := mergeSettings([]byte(`{"shipAlertShips":"mine"}`)); m.ShipAlertShips.Mode != "mine" {
		t.Fatal("mine")
	}
	if m := mergeSettings(nil); m.ShipAlertMinLevel != "WARNING" {
		t.Fatal("nil")
	}
}

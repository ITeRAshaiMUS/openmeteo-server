package handlers

import (
	"errors"
	"testing"
)

func fenceErrMsg(err error) string {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Message
	}
	if err == nil {
		return ""
	}
	return "!" + err.Error()
}

func TestFenceParseShape(t *testing.T) {
	pts := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = []any{float64(i % 80), 1.0}
		}
		return out
	}
	cases := []struct {
		body map[string]any
		want string
	}{
		{map[string]any{}, "kind must be polygon or circle"},
		{map[string]any{"kind": "circle"}, "points must be an array of [lat, lon]"},
		{map[string]any{"kind": "circle", "points": pts(2)}, "A circle needs exactly 1 point (its centre)"},
		{map[string]any{"kind": "circle", "points": pts(1)}, "radius_km must be 0.05–3000"},
		{map[string]any{"kind": "circle", "points": pts(1), "radius_km": 3001.0}, "radius_km must be 0.05–3000"},
		{map[string]any{"kind": "circle", "points": []any{[]any{1.0}}, "radius_km": "2"}, "Centre must be [lat, lon]"},
		{map[string]any{"kind": "circle", "points": []any{[]any{86.0, 0.0}}, "radius_km": 2.0}, "Centre: invalid latitude"},
		{map[string]any{"kind": "polygon", "points": pts(2)}, "A polygon needs at least 3 points"},
		{map[string]any{"kind": "polygon", "points": pts(501)}, "At most 500 points"},
		{map[string]any{"kind": "polygon", "points": []any{[]any{0.0, 0.0}, []any{1.0, 1.0}, []any{1.0, 181.0}}}, "Point 3: invalid longitude"},
		{map[string]any{"kind": "polygon", "points": []any{[]any{0.0, 0.0}, []any{1.0, 1.0}, []any{"x", 1.0}}}, "Point 3: invalid latitude"},
		{map[string]any{"kind": "polygon", "points": pts(3)}, ""},
	}
	for _, c := range cases {
		_, err := fenceParseShape(c.body)
		if got := fenceErrMsg(err); got != c.want {
			t.Errorf("%v: got %q want %q", c.body, got, c.want)
		}
	}
	s, err := fenceParseShape(map[string]any{"kind": "circle", "points": []any{[]any{"-6.12345678", 106.0000005}}, "radius_km": "2.00051"})
	if err != nil || s.Points[0][0] != -6.123457 || s.Points[0][1] != 106.000001 || *s.RadiusKm != 2.001 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestFenceParseNameColor(t *testing.T) {
	if _, err := fenceParseName("   "); fenceErrMsg(err) != "name is required" {
		t.Fatal("blank name")
	}
	if _, err := fenceParseName(nil); fenceErrMsg(err) != "name is required" {
		t.Fatal("nil name")
	}
	if n, _ := fenceParseName("\xef\xbb\xbf  Zone 1  "); n != "Zone 1" {
		t.Fatalf("trim %q", n)
	}
	if c, err := fenceParseColor("#22C55E"); err != nil || c != "#22c55e" {
		t.Fatal("color")
	}
	for _, bad := range []any{"#22c55", "22c55e00", nil, 5.0, "#22c55e\n"} {
		if _, err := fenceParseColor(bad); fenceErrMsg(err) != "color must be like #22c55e" {
			t.Fatalf("color %v", bad)
		}
	}
	if _, err := fenceParseID("abc"); fenceErrMsg(err) != "Invalid id" {
		t.Fatal("id")
	}
	if id, _ := fenceParseID("12x"); id != 12 {
		t.Fatal("id prefix")
	}
	if fenceTruthy(0.0) || fenceTruthy("") || fenceTruthy(nil) || !fenceTruthy([]any{}) || !fenceTruthy("false") {
		t.Fatal("truthy")
	}
}

package geofence

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"openmeteo-server/internal/geo"
)

func sp(s string) *string { return &s }

func TestOuterRings(t *testing.T) {
	g := []byte(`{"type":"MultiPolygon","coordinates":[[[[0,0],[1,0],[1,1],[0,0]],[[0.2,0.2],[0.3,0.2],[0.3,0.3]]],[[[5,5],[6,6]]],[]]}`)
	r := OuterRings(g)
	if len(r) != 1 || len(r[0]) != 4 || r[0][1] != (geo.XY{1, 0}) {
		t.Fatalf("%v", r)
	}
	if got := OuterRings(nil); got == nil || len(got) != 0 {
		t.Fatal("nil geometry")
	}
}

func TestAlertsInFenceOrderAndCover(t *testing.T) {
	sq := func(x0, y0 float64) [][]geo.XY {
		return [][]geo.XY{{{x0, y0}, {x0 + 1, y0}, {x0 + 1, y0 + 1}, {x0, y0 + 1}}}
	}
	alerts := []ActiveAlert{
		{ID: 1, Severity: sp("Minor"), Rings: sq(0, 0)},
		{ID: 2, Severity: nil, Rings: sq(0, 0)},
		{ID: 3, Severity: sp("Extreme"), Rings: sq(10, 10)}, // outside
		{ID: 4, Severity: sp("Severe"), Rings: sq(0.5, 0.5)},
		{ID: 5, Severity: sp("Minor"), Rings: sq(0.2, 0.2)},
		// Across the antimeridian copy: ring at 359..360 overlaps a fence at -1..0.
		{ID: 6, Severity: sp("Moderate"), Rings: [][]geo.XY{{{359.2, 0.2}, {359.8, 0.2}, {359.8, 0.8}}}},
	}
	fence := geo.Shape{Kind: "polygon", Points: []geo.LatLon{{0, -1}, {0, 1.2}, {1.2, 1.2}, {1.2, -1}}}
	got := AlertsInFence(fence, alerts)
	ids := []int{}
	for _, a := range got {
		ids = append(ids, a.ID)
	}
	want := []int{4, 6, 1, 5, 2}
	if len(ids) != len(want) {
		t.Fatalf("ids %v", ids)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids %v want %v", ids, want)
		}
	}
	if !AlertCovers(alerts[0], 0.5, 0.5) || AlertCovers(alerts[0], 5, 5) {
		t.Fatal("AlertCovers")
	}
	if got := AlertsInFence(fence, nil); got == nil {
		t.Fatal("nil slice")
	}
}

func TestFenceJSON(t *testing.T) {
	r := 2.5
	ts := time.Date(2026, 1, 2, 3, 4, 5, 678_900_000, time.FixedZone("x", 7*3600))
	f := Fence{ID: 1, Name: "Z", Kind: "circle", Points: []geo.LatLon{{-6.1, 106.8}}, RadiusKm: &r, Color: "#38bdf8",
		Visible: true, Notify: true, AreaKm2: 19.63, CreatedAt: JSTime(ts), UpdatedAt: JSTime(ts), Listed: true}
	b, _ := json.Marshal(f)
	want := `{"id":1,"name":"Z","kind":"circle","points":[[-6.1,106.8]],"radius_km":2.5,"color":"#38bdf8","visible":true,"notify":true,"area_km2":19.63,"created_at":"2026-01-01T20:04:05.678Z","updated_at":"2026-01-01T20:04:05.678Z","watch_assets":false,"watch_asset_ids":null,"port_id":null,"listed":true}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
	a, _ := json.Marshal(ActiveAlert{ID: 3, FeedID: "f", Rings: [][]geo.XY{{{0, 0}}}})
	if strings.Contains(string(a), "rings") || !strings.HasPrefix(string(a), `{"id":3,"event":null`) {
		t.Fatalf("alert json %s", a)
	}
}

func TestAssetsInsideOrder(t *testing.T) {
	names := map[string]string{"a1": "KM Satu", "a2": "TB Dua Baru", "a4": "km satu"}
	in := []AssetInside{{ID: "zz"}, {ID: "a2"}, {ID: "a4"}, {ID: "a1"}, {ID: "b0"}}
	for i := range in {
		in[i] = in[i].named(names)
	}
	slices.SortStableFunc(in, compareInside)
	var got []string
	for _, a := range in {
		got = append(got, a.ID+"="+a.Name)
	}
	// Case-insensitive first (lower case before upper on a tie); a missing name shows the id.
	want := "b0=b0,a4=km satu,a1=KM Satu,a2=TB Dua Baru,zz=zz"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %s\nwant %s", strings.Join(got, ","), want)
	}
	if CompareNames("tiga03", "TB Dua Baru") <= 0 || CompareNames("a", "a") != 0 {
		t.Fatal("CompareNames")
	}
}
